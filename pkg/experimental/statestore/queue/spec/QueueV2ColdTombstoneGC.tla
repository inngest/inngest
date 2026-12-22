----------------------- MODULE QueueV2ColdTombstoneGC -----------------------
(*
 * Queue V2 cold tombstone GC, exact 0x78 run cancel, time-windowed BulkCancel
 * disk reclamation, off-stripe-lock cold reader vs checkpoint pruning, same-ID
 * re-enqueue + double-cancel before SST ingest, and 3-family cut identity
 * (ckpt.bin + Pebble + ColdLog).
 *
 * Ports QueueColdTombstoneGC.tla + QueueCutIdentity.tla to Queue V2 and models
 * WHAT WE EXPECT:
 *   - Point-in-time cancels (CancelBlocksEnqueue = FALSE): canceling an item,
 *     pointer, run, or bulk time window never blocks a subsequent re-enqueue
 *     of the same ItemKey with enqSeq > cancelSeq.
 *   - Exact Run Cancel (0x78, A11): full 16-byte run ID exact deletion on
 *     CancelGroup with ZERO 64-bit hash collision and ZERO retained per-run
 *     cancel tombstones. Two runs r1, r2 share Hash64(r1) = Hash64(r2);
 *     canceling r1 NEVER hides or deletes r2's job.
 *   - Time-windowed BulkCancel(StartMS, EndMS) (C6): lazy tombstone swept by
 *     GC to reclaim both Pebble SST rows and ColdLog payloads.
 *   - CancelItem (with shadowOnly persistence across double-cancel) and
 *     CancelPointer pruning at Checkpoint only when no unswept cold row remains,
 *     paired with a coldMutateGen bump before pruning so concurrent off-lock
 *     ClaimBatch cold readers (ReaderTake / ReaderConfirmClaim) never claim a
 *     canceled item whose tombstone was pruned after GC sweep.
 *   - 3-family cut identity validation across ckpt.bin, Pebble StoreMeta, and
 *     ColdLog manifest on Checkpoint and Restore.
 *
 * Run model checks with everystate:
 *   everystate -workers 2 -deadlock -config QueueV2ColdTombstoneGC.cfg QueueV2ColdTombstoneGC.tla
 *   everystate -workers 2 -deadlock -config QueueV2ColdTombstoneGC_Bug<Name>.cfg QueueV2ColdTombstoneGC.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Items,
    Pointers,
    Runs,
    MaxSeq,
    MaxCheckpoints,
    \* Negative-control bug switches (all FALSE in clean/conformance configs)
    BugPruneCancelWhileColdRowUnSwept,
    BugReaderRacesPrune,
    BugSecondCancelClearsHiddenMark,
    BugGroupHashCollisionHidesSiblingRun,
    BugMismatchedCutIDRestore,
    BugBulkCancelLeaksColdLog

ASSUME Items # {}
ASSUME Pointers # {}
ASSUME Runs # {}
ASSUME MaxSeq >= 4
ASSUME MaxCheckpoints >= 1

Seqs == 0..MaxSeq
PosSeqs == 1..MaxSeq
CutIDs == {"none", "cutA", "cutB"}
ValidCutIDs == {"cutA", "cutB"}
Timestamps == {1, 2}

Max2(a, b) == IF a >= b THEN a ELSE b

\* Deliberate 64-bit hash collision between r1 and r2 to test exact 0x78 vs
\* legacy 64-bit hash tombstones (A11).
Hash64(r) == 1

\* Distinct run creation timestamps for time-windowed BulkCancel(StartMS, EndMS).
RunTS(r) == IF r = "r1" THEN 1 ELSE 2

NoItemCancel == [seq |-> 0, shadowOnly |-> FALSE]
NoReader == [active |-> FALSE, item |-> "none", ptr |-> "none",
             run |-> "none", enqSeq |-> 0, genBumped |-> FALSE]
NoRestore == [valid |-> FALSE, ckpt |-> "none", pebble |-> "none", coldLog |-> "none"]

VARIABLES
    seq,                 \* Monotonic partition sequence counter (0..MaxSeq)
    ckpts,               \* Number of completed checkpoints (0..MaxCheckpoints)
    enqLog,              \* Set of historical enqueue records: [item, ptr, run, enqSeq, canceled]
    hotRows,             \* Live hot rows: set of [item, ptr, run, enqSeq]
    pendingDelta,        \* Unflushed cold rows in memory awaiting SST ingest
    sstRows,             \* Cold rows persisted in Pebble SSTs (0x79 + 0x7B + 0x78)
    coldLogRows,         \* Payloads retained in ColdLog segments: set of [item, enqSeq]
    itemCancels,         \* [Items -> [seq, shadowOnly]]
    pointerCancels,      \* [Pointers -> 0..MaxSeq]
    bulkCancels,         \* Set of [startTS, endTS, maxSeq]
    groupHashCancels,    \* Legacy 64-bit hash tombstones (only populated under BugGroupHashCollisionHidesSiblingRun)
    reader,              \* Active off-stripe-lock ClaimBatch cold scan
    readerClaimedCanceled, \* Ghost: TRUE iff reader completed a claim for a canceled item
    ckptCutID,           \* Current durable cutID in ckpt.bin
    pebbleCutID,         \* Current durable cutID in Pebble StoreMeta
    coldLogCutID,        \* Current durable cutID in ColdLog manifest
    restoredCut          \* Result of 3-family cut identity restore attempt

vars == <<seq, ckpts, enqLog, hotRows, pendingDelta, sstRows, coldLogRows,
          itemCancels, pointerCancels, bulkCancels, groupHashCancels,
          reader, readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
          restoredCut>>

-----------------------------------------------------------------------------
(* Helpers *)

AllColdRows == pendingDelta \cup sstRows

\* Whether item k is currently live (not canceled) in ground-truth oracle.
ItemLiveInOracle(k) ==
    \E e \in enqLog : e.item = k /\ ~e.canceled

\* Whether a specific (item, enqSeq) is marked canceled in ground-truth oracle.
IsCanceledInOracle(k, eSeq) ==
    \E e \in enqLog : e.item = k /\ e.enqSeq = eSeq /\ e.canceled

\* Whether a specific (item, enqSeq) is live (not canceled) in ground-truth oracle.
IsLiveInOracle(k, eSeq) ==
    \E e \in enqLog : e.item = k /\ e.enqSeq = eSeq /\ ~e.canceled

\* Whether a cold row r is covered by a bulk cancel rule bc.
MatchesBulkCancel(r, bc) ==
    /\ RunTS(r.run) >= bc.startTS
    /\ RunTS(r.run) <= bc.endTS
    /\ r.enqSeq <= bc.maxSeq

\* Whether a cold row r is currently hidden by any active cancel tombstone.
IsRowHiddenByCancel(r) ==
    \/ (itemCancels[r.item].seq > 0 /\ r.enqSeq <= itemCancels[r.item].seq)
    \/ (pointerCancels[r.ptr] > 0 /\ r.enqSeq <= pointerCancels[r.ptr])
    \/ (\E bc \in bulkCancels : MatchesBulkCancel(r, bc))
    \/ (groupHashCancels[Hash64(r.run)] > 0 /\ r.enqSeq <= groupHashCancels[Hash64(r.run)])

BumpColdMutateGen ==
    IF reader.active
    THEN reader' = [reader EXCEPT !.genBumped = TRUE]
    ELSE UNCHANGED reader

-----------------------------------------------------------------------------
(* Initial State *)

Init ==
    /\ seq = 0
    /\ ckpts = 0
    /\ enqLog = {}
    /\ hotRows = {}
    /\ pendingDelta = {}
    /\ sstRows = {}
    /\ coldLogRows = {}
    /\ itemCancels = [k \in Items |-> NoItemCancel]
    /\ pointerCancels = [p \in Pointers |-> 0]
    /\ bulkCancels = {}
    /\ groupHashCancels = [h \in {1} |-> 0]
    /\ reader = NoReader
    /\ readerClaimedCanceled = FALSE
    /\ ckptCutID = "none"
    /\ pebbleCutID = "none"
    /\ coldLogCutID = "none"
    /\ restoredCut = NoRestore

-----------------------------------------------------------------------------
(* Enqueue (Hot or Direct-Cold into pendingDelta) *)

\* Point-in-time cancels (CancelBlocksEnqueue = FALSE): enqueue is always allowed
\* whenever k is not currently live in oracle, even if prior cancels exist for k,
\* p, or r!
EnqueueHot(k, p, r) ==
    /\ seq < MaxSeq
    /\ ~ItemLiveInOracle(k)
    /\ LET s == seq + 1
           row == [item |-> k, ptr |-> p, run |-> r, enqSeq |-> s]
       IN /\ seq' = s
          /\ enqLog' = enqLog \cup {[item |-> k, ptr |-> p, run |-> r,
                                     enqSeq |-> s, canceled |-> FALSE]}
          /\ hotRows' = hotRows \cup {row}
    /\ UNCHANGED <<ckpts, pendingDelta, sstRows, coldLogRows, itemCancels,
                   pointerCancels, bulkCancels, groupHashCancels, reader,
                   readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

EnqueueDirectCold(k, p, r) ==
    /\ seq < MaxSeq
    /\ ~ItemLiveInOracle(k)
    /\ LET s == seq + 1
           row == [item |-> k, ptr |-> p, run |-> r, enqSeq |-> s]
       IN /\ seq' = s
          /\ enqLog' = enqLog \cup {[item |-> k, ptr |-> p, run |-> r,
                                     enqSeq |-> s, canceled |-> FALSE]}
          /\ pendingDelta' = pendingDelta \cup {row}
          /\ coldLogRows' = coldLogRows \cup {[item |-> k, enqSeq |-> s]}
    /\ UNCHANGED <<ckpts, hotRows, sstRows, itemCancels, pointerCancels,
                   bulkCancels, groupHashCancels, reader, readerClaimedCanceled,
                   ckptCutID, pebbleCutID, coldLogCutID, restoredCut>>

\* FlushPendingSST: bulk-ingest pendingDelta into Pebble SSTs.
FlushPendingSST ==
    /\ pendingDelta # {}
    /\ sstRows' = sstRows \cup pendingDelta
    /\ pendingDelta' = {}
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, coldLogRows, itemCancels,
                   pointerCancels, bulkCancels, groupHashCancels, reader,
                   readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

-----------------------------------------------------------------------------
(* Point-in-Time Cancels: Item, Pointer, Exact 0x78 Group, Time-Window Bulk *)

\* CancelItem(k):
\*   - If k is in hotRows: removes hot copy immediately (shadow = FALSE).
\*   - If k has a cold row in pendingDelta \cup sstRows: records shadowOnly = TRUE
\*     (lazy cold cancel, leaving the cold row in storage until GCSweep!).
\*   - Clean: merges shadowOnly' = shadow \/ cur.shadowOnly so a later hot cancel
\*     of a re-enqueued copy of k NEVER clears the hidden mark for an older
\*     unswept cold row!
\*   - BugSecondCancelClearsHiddenMark: overwrites shadowOnly with just `shadow`.
CancelItem(k) ==
    /\ seq < MaxSeq
    /\ ItemLiveInOracle(k)
    /\ LET s == seq + 1
           hasHot == \E r \in hotRows : r.item = k
           hasCold == \E r \in AllColdRows : r.item = k /\ IsLiveInOracle(k, r.enqSeq)
           shadow == hasCold /\ ~hasHot
           cur == itemCancels[k]
           newShadow == IF BugSecondCancelClearsHiddenMark
                        THEN shadow
                        ELSE (shadow \/ cur.shadowOnly)
       IN /\ seq' = s
          /\ enqLog' = {IF e.item = k /\ e.enqSeq <= s
                        THEN [e EXCEPT !.canceled = TRUE]
                        ELSE e : e \in enqLog}
          /\ hotRows' = {r \in hotRows : r.item # k}
          /\ itemCancels' = [itemCancels EXCEPT ![k] =
                               [seq |-> s, shadowOnly |-> newShadow]]
    /\ UNCHANGED <<ckpts, pendingDelta, sstRows, coldLogRows, pointerCancels,
                   bulkCancels, groupHashCancels, reader, readerClaimedCanceled,
                   ckptCutID, pebbleCutID, coldLogCutID, restoredCut>>

\* CancelPointer(p): lazy pointer cancel (cold rows remain until GCSweep).
CancelPointer(p) ==
    /\ seq < MaxSeq
    /\ \E e \in enqLog : e.ptr = p /\ ~e.canceled
    /\ LET s == seq + 1
       IN /\ seq' = s
          /\ enqLog' = {IF e.ptr = p /\ e.enqSeq <= s
                        THEN [e EXCEPT !.canceled = TRUE]
                        ELSE e : e \in enqLog}
          /\ hotRows' = {r \in hotRows : r.ptr # p}
          /\ pointerCancels' = [pointerCancels EXCEPT ![p] = s]
    /\ UNCHANGED <<ckpts, pendingDelta, sstRows, coldLogRows, itemCancels,
                   bulkCancels, groupHashCancels, reader, readerClaimedCanceled,
                   ckptCutID, pebbleCutID, coldLogCutID, restoredCut>>

\* Exact Run Cancel (0x78, A11):
\*   - Clean: uses full 16-byte run ID exact index (0x78) to directly delete all
\*     cold rows of run r from pendingDelta and sstRows and reclaim coldLogRows,
\*     retaining ZERO per-run cancel tombstone and causing ZERO hash collision!
\*   - BugGroupHashCollisionHidesSiblingRun: falls back to legacy 64-bit hash
\*     tombstone (0x7C|0x02|Hash64(r)), colliding with sibling run sharing Hash64!
CancelGroup(r) ==
    /\ seq < MaxSeq
    /\ \E e \in enqLog : e.run = r /\ ~e.canceled
    /\ LET s == seq + 1
       IN /\ seq' = s
          /\ enqLog' = {IF e.run = r /\ e.enqSeq <= s
                        THEN [e EXCEPT !.canceled = TRUE]
                        ELSE e : e \in enqLog}
          /\ hotRows' = {row \in hotRows : row.run # r}
          /\ IF BugGroupHashCollisionHidesSiblingRun
             THEN /\ groupHashCancels' = [groupHashCancels EXCEPT ![Hash64(r)] = s]
                  /\ UNCHANGED <<pendingDelta, sstRows, coldLogRows, reader>>
             ELSE LET delRows == {row \in AllColdRows : row.run = r /\ row.enqSeq <= s}
                      delPairs == {[item |-> row.item, enqSeq |-> row.enqSeq] : row \in delRows}
                  IN /\ pendingDelta' = pendingDelta \ delRows
                     /\ sstRows' = sstRows \ delRows
                     /\ coldLogRows' = coldLogRows \ delPairs
                     /\ UNCHANGED groupHashCancels
                     /\ BumpColdMutateGen
    /\ UNCHANGED <<ckpts, itemCancels, pointerCancels, bulkCancels,
                   readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

\* Time-windowed BulkCancel(startTS, endTS) (C6): lazy tombstone swept by GC.
BulkCancel(startTS, endTS) ==
    /\ seq < MaxSeq
    /\ startTS \in Timestamps
    /\ endTS \in Timestamps
    /\ startTS <= endTS
    /\ \E e \in enqLog : ~e.canceled /\ RunTS(e.run) >= startTS /\ RunTS(e.run) <= endTS
    /\ LET s == seq + 1
       IN /\ seq' = s
          /\ enqLog' = {IF ~e.canceled /\ RunTS(e.run) >= startTS /\
                           RunTS(e.run) <= endTS /\ e.enqSeq <= s
                        THEN [e EXCEPT !.canceled = TRUE]
                        ELSE e : e \in enqLog}
          /\ hotRows' = {row \in hotRows :
                           ~(RunTS(row.run) >= startTS /\ RunTS(row.run) <= endTS)}
          /\ bulkCancels' = bulkCancels \cup
                            {[startTS |-> startTS, endTS |-> endTS, maxSeq |-> s]}
    /\ UNCHANGED <<ckpts, pendingDelta, sstRows, coldLogRows, itemCancels,
                   pointerCancels, groupHashCancels, reader,
                   readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

-----------------------------------------------------------------------------
(* GC Sweep of Canceled Cold Rows & Off-Lock Cold Reader *)

\* GCSweepCanceledCold: physically deletes a canceled SST row and reclaims its
\* ColdLog payload (unless BugBulkCancelLeaksColdLog omits ColdLog reclamation).
GCSweepCanceledCold(row) ==
    /\ row \in sstRows
    /\ IsRowHiddenByCancel(row)
    /\ sstRows' = sstRows \ {row}
    /\ IF BugBulkCancelLeaksColdLog /\ (\E bc \in bulkCancels : MatchesBulkCancel(row, bc))
       THEN UNCHANGED coldLogRows
       ELSE coldLogRows' = coldLogRows \ {[item |-> row.item, enqSeq |-> row.enqSeq]}
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, pendingDelta, itemCancels,
                   pointerCancels, bulkCancels, groupHashCancels, reader,
                   readerClaimedCanceled, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

\* Off-stripe-lock ClaimBatch cold scan takes a visible cold row without holding
\* commitMu, snapshotting coldMutateGen (genBumped = FALSE).
ReaderTake(row) ==
    /\ ~reader.active
    /\ row \in AllColdRows
    /\ ~IsRowHiddenByCancel(row)
    /\ reader' = [active |-> TRUE, item |-> row.item, ptr |-> row.ptr,
                  run |-> row.run, enqSeq |-> row.enqSeq, genBumped |-> FALSE]
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, pendingDelta, sstRows,
                   coldLogRows, itemCancels, pointerCancels, bulkCancels,
                   groupHashCancels, readerClaimedCanceled, ckptCutID,
                   pebbleCutID, coldLogCutID, restoredCut>>

\* ReaderConfirmClaim: runs dropStaleClaimsLocked under commitMu.
\* Checks tombstones first; only re-reads the exact cold index (AllColdRows)
\* when coldMutateGen changed (reader.genBumped = TRUE)!
ReaderConfirmClaim ==
    /\ reader.active
    /\ LET row == [item |-> reader.item, ptr |-> reader.ptr,
                   run |-> reader.run, enqSeq |-> reader.enqSeq]
           tombOK == ~IsRowHiddenByCancel(row)
           indexOK == ~reader.genBumped \/ (row \in AllColdRows)
           accepted == tombOK /\ indexOK
       IN /\ readerClaimedCanceled' =
               (readerClaimedCanceled \/
                (accepted /\ IsCanceledInOracle(row.item, row.enqSeq)))
          /\ reader' = NoReader
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, pendingDelta, sstRows,
                   coldLogRows, itemCancels, pointerCancels, bulkCancels,
                   groupHashCancels, ckptCutID, pebbleCutID, coldLogCutID,
                   restoredCut>>

ReaderDone ==
    /\ reader.active
    /\ reader' = NoReader
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, pendingDelta, sstRows,
                   coldLogRows, itemCancels, pointerCancels, bulkCancels,
                   groupHashCancels, readerClaimedCanceled, ckptCutID,
                   pebbleCutID, coldLogCutID, restoredCut>>

-----------------------------------------------------------------------------
(* Checkpoint Pruning & 3-Family Cut Identity (ckpt.bin + Pebble + ColdLog) *)

NextCutID == IF ckpts = 0 THEN "cutA" ELSE "cutB"

\* Checkpoint flushes pendingDelta -> sstRows, cuts a fresh 3-family cutID
\* across ckpt.bin, Pebble, and ColdLog, bumps coldMutateGen (unless
\* BugReaderRacesPrune), and prunes obsolete tombstones.
Checkpoint ==
    /\ ckpts < MaxCheckpoints
    /\ seq > 0
    /\ LET allRows == sstRows \cup pendingDelta
           hasUnsweptItem(k, cSeq) ==
               \E r \in allRows : r.item = k /\ r.enqSeq <= cSeq
           hasUnsweptPtr(p, cSeq) ==
               \E r \in allRows : r.ptr = p /\ r.enqSeq <= cSeq
           hasUnsweptBulk(bc) ==
               \E r \in allRows : MatchesBulkCancel(r, bc)
           canPruneItem(k) ==
               /\ itemCancels[k].seq > 0
               /\ (BugPruneCancelWhileColdRowUnSwept \/
                   ~itemCancels[k].shadowOnly \/
                   ~hasUnsweptItem(k, itemCancels[k].seq))
           canPrunePtr(p) ==
               /\ pointerCancels[p] > 0
               /\ (BugPruneCancelWhileColdRowUnSwept \/
                   ~hasUnsweptPtr(p, pointerCancels[p]))
           canPruneBulk(bc) ==
               BugPruneCancelWhileColdRowUnSwept \/ ~hasUnsweptBulk(bc)
           prunedAny ==
               \/ (\E k \in Items : canPruneItem(k))
               \/ (\E p \in Pointers : canPrunePtr(p))
               \/ (\E bc \in bulkCancels : canPruneBulk(bc))
           cut == NextCutID
       IN /\ ckpts' = ckpts + 1
          /\ sstRows' = allRows
          /\ pendingDelta' = {}
          /\ itemCancels' = [k \in Items |->
               IF canPruneItem(k) THEN NoItemCancel ELSE itemCancels[k]]
          /\ pointerCancels' = [p \in Pointers |->
               IF canPrunePtr(p) THEN 0 ELSE pointerCancels[p]]
          /\ bulkCancels' = {bc \in bulkCancels : ~canPruneBulk(bc)}
          /\ ckptCutID' = cut
          /\ pebbleCutID' = cut
          /\ coldLogCutID' = cut
          /\ IF prunedAny /\ ~BugReaderRacesPrune
             THEN BumpColdMutateGen
             ELSE UNCHANGED reader
    /\ UNCHANGED <<seq, enqLog, hotRows, coldLogRows, groupHashCancels,
                   readerClaimedCanceled, restoredCut>>

\* 3-family cut identity restore validation across ckpt.bin (cCut), Pebble
\* StoreMeta (pCut), and ColdLog manifest (lCut), when metadata counts match.
\* Clean: accepts ONLY when all 3 families carry the identical non-zero cutID.
\* BugMismatchedCutIDRestore: validates ckpt.bin vs Pebble only, ignoring ColdLog!
AttemptRestore(cCut, pCut, lCut) ==
    /\ ~restoredCut.valid
    /\ ckpts > 0
    /\ cCut \in CutIDs /\ pCut \in CutIDs /\ lCut \in CutIDs
    /\ LET accepted ==
             IF BugMismatchedCutIDRestore
             THEN (cCut \in ValidCutIDs /\ cCut = pCut)
             ELSE (cCut \in ValidCutIDs /\ cCut = pCut /\ pCut = lCut)
       IN /\ accepted
          /\ restoredCut' = [valid |-> TRUE, ckpt |-> cCut,
                             pebble |-> pCut, coldLog |-> lCut]
    /\ UNCHANGED <<seq, ckpts, enqLog, hotRows, pendingDelta, sstRows,
                   coldLogRows, itemCancels, pointerCancels, bulkCancels,
                   groupHashCancels, reader, readerClaimedCanceled,
                   ckptCutID, pebbleCutID, coldLogCutID>>

-----------------------------------------------------------------------------
(* Next-State Relation *)

Next ==
    \/ \E k \in Items, p \in Pointers, r \in Runs : EnqueueHot(k, p, r)
    \/ \E k \in Items, p \in Pointers, r \in Runs : EnqueueDirectCold(k, p, r)
    \/ FlushPendingSST
    \/ \E k \in Items : CancelItem(k)
    \/ \E p \in Pointers : CancelPointer(p)
    \/ \E r \in Runs : CancelGroup(r)
    \/ \E s \in Timestamps, e \in Timestamps : BulkCancel(s, e)
    \/ \E row \in sstRows : GCSweepCanceledCold(row)
    \/ \E row \in AllColdRows : ReaderTake(row)
    \/ ReaderConfirmClaim
    \/ ReaderDone
    \/ Checkpoint
    \/ \E c \in CutIDs, p \in CutIDs, l \in CutIDs : AttemptRestore(c, p, l)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

TypeOK ==
    /\ seq \in Seqs
    /\ ckpts \in 0..MaxCheckpoints
    /\ readerClaimedCanceled \in BOOLEAN
    /\ ckptCutID \in CutIDs
    /\ pebbleCutID \in CutIDs
    /\ coldLogCutID \in CutIDs
    /\ restoredCut.valid \in BOOLEAN

\* 1. An off-stripe-lock ClaimBatch cold reader NEVER claims a canceled item,
\* even when racing Cancel + GCSweep + Checkpoint tombstone pruning.
InvReaderNeverClaimsCanceledItem ==
    ~readerClaimedCanceled

\* 2. Pruning tombstones at Checkpoint NEVER resurrects an unswept canceled
\* cold row in pendingDelta or sstRows (including across same-ID re-enqueue +
\* double-cancel before SST ingest).
InvPruneNeverResurrectsUnSweptColdRow ==
    \A row \in AllColdRows :
        IsCanceledInOracle(row.item, row.enqSeq) => IsRowHiddenByCancel(row)

\* 3. A11: Exact 0x78 run cancel has ZERO 64-bit hash collision: canceling r1
\* NEVER hides or deletes r2's live job even though Hash64(r1) = Hash64(r2).
InvExactRunCancelNoHashCollision ==
    \A row \in AllColdRows :
        IsLiveInOracle(row.item, row.enqSeq) => ~IsRowHiddenByCancel(row)

\* 4. C6: Time-windowed BulkCancel (and all cold cancels) reclaim ColdLog disk
\* payloads when GC sweeps SST rows; no orphaned ColdLog payload outlives its
\* swept SST row.
InvTimeWindowBulkCancelReclaimsDisk ==
    \A cl \in coldLogRows :
        \E row \in AllColdRows :
            row.item = cl.item /\ row.enqSeq = cl.enqSeq

\* 5. 3-family cut identity (ckpt.bin + Pebble + ColdLog) matches on every
\* live checkpoint and every accepted RestoreFromCheckpoint.
InvMultiFamilyCutIdentityMatches ==
    /\ ckptCutID = pebbleCutID
    /\ pebbleCutID = coldLogCutID
    /\ restoredCut.valid =>
         /\ restoredCut.ckpt \in ValidCutIDs
         /\ restoredCut.ckpt = restoredCut.pebble
         /\ restoredCut.pebble = restoredCut.coldLog

Safety ==
    /\ TypeOK
    /\ InvReaderNeverClaimsCanceledItem
    /\ InvPruneNeverResurrectsUnSweptColdRow
    /\ InvExactRunCancelNoHashCollision
    /\ InvTimeWindowBulkCancelReclaimsDisk
    /\ InvMultiFamilyCutIdentityMatches

=============================================================================
