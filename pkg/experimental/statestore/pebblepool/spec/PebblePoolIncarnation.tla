------------------------ MODULE PebblePoolIncarnation ------------------------
\* Formal TLA+ specification of pebblepool's DisableWAL=true incarnation
\* lifecycle, L6 SST direct ingestion vs. memtable durability, streaming
\* PartitionImporter staging/activation/flush, pin-safe T0->T1/T2->T3 physical
\* reclamation, non-crash flush failure + live re-entry, and crash recovery.
\*
\* Key pebblepool durability asymmetry modeled explicitly (Rule #8):
\*   - Regular Pebble batches (CreatePartition, Apply, HideAndScheduleReclaim,
\*     reserveStagingIncarnation batch, commitActivationBatch, DeleteRange,
\*     reclaim Phase 2 marker delete) write ONLY to the volatile memtable
\*     (`live*`) because pebblepool sets DisableWAL=true (config.go:318).
\*     They become durable (`dur*`) ONLY when FlushContext runs (FlushMemtable).
\*   - External SST ingestion (IngestSortedSST, ImportIngest via Pebble's
\*     IngestWithStats) with no memtable overlap links SSTs directly into L6
\*     and syncs the Pebble MANIFEST, making [0x03] data rows IMMEDIATELY
\*     durable (`durData`) WITHOUT flushing the memtable ([0x04]/[0x01]/[0x02]).
\*
\* One durable I/O boundary = one TLA+ action (zero fused multi-step I/O):
\*   - CreatePartition writes [0x04]+[0x01] to memtable only; FlushMemtable is separate.
\*   - BeginImportStage writes [0x04]+[0x02] to memtable + pins dstInc; FlushMemtable
\*     and BeginImportFlushFail are separate.
\*   - ImportIngest syncs L6 SST [0x03] directly; ActivateImport writes [0x01]+[0x02]
\*     to memtable only; FlushMemtable (completes Finish + unpins) and
\*     FinishImportFlushFail (non-crash flush error) are separate.
\*   - HideAndScheduleReclaim writes [0x01]=Deleted+[0x02] to memtable only;
\*     FlushMemtable is separate.
\*   - RunReclaimOnce splits ReclaimScan -> ReclaimT0CheckPin -> ReclaimT1T2Verify
\*     -> ReclaimT3CheckPinsAndDeleteRange (memtable DeleteRange) -> FlushMemtable
\*     (Phase 1 flush, or ReclaimPhase1FlushFail) -> ReclaimPhase2DeleteMarker
\*     (memtable [0x02] delete) -> FlushMemtable (Phase 2 flush).
\*   - CrashAndRecover drops `live*` to `dur*`, runs recoverIncarnationFloorAndPending
\*     over [0x04], [0x01], [0x02], and clears volatile pins/importer/reclaimer.

EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Partitions,   \* e.g. {p1, p2}
    Keys,         \* e.g. {k1, k2}
    Values,       \* e.g. {1} or {1, 2} (disjoint from Nil = 0)
    MaxInc,       \* e.g. 4
    MaxReaderPins,\* e.g. 1 (max concurrent reader pins per inc; +1 for staging importer)
    MaxImporters, \* e.g. 1 (max concurrent streaming PartitionImporters)
    MaxCrashes,   \* e.g. 2
    MaxFlushFails,\* e.g. 1 or 2

    \* Negative-control bug injection switches (all FALSE in clean config):
    BugIngestBeforeCreateFlush,
    BugSkipPendingStagingFlush,
    BugReclaimSkipT3PinRecheck,
    BugFinishFlushFailRetrySplitBrain

Sym == Permutations(Partitions) \cup Permutations(Keys)

ASSUME
    /\ Partitions # {}
    /\ Keys # {}
    /\ Values # {}
    /\ 0 \notin Values
    /\ MaxInc \in Nat /\ MaxInc >= 1
    /\ MaxReaderPins \in Nat /\ MaxReaderPins >= 1
    /\ MaxImporters \in Nat /\ MaxImporters >= 1
    /\ MaxCrashes \in Nat
    /\ MaxFlushFails \in Nat
    /\ BugIngestBeforeCreateFlush \in BOOLEAN
    /\ BugSkipPendingStagingFlush \in BOOLEAN
    /\ BugReclaimSkipT3PinRecheck \in BOOLEAN
    /\ BugFinishFlushFailRetrySplitBrain \in BOOLEAN

MaxPins == MaxReaderPins + 1

Nil == 0
IncSet == 1..MaxInc
OptIncSet == 0..MaxInc
OptValSet == Values \cup {Nil}
EmptyKeyMap == [k \in Keys |-> Nil]

PartMetaStates == {"Absent", "Active", "Deleted"}
PartMetaRec == [state : PartMetaStates, inc : OptIncSet]
AbsentMeta == [state |-> "Absent", inc |-> 0]

DataDomain == Partitions \X IncSet \X Keys
ReclaimDomain == Partitions \X IncSet

ImpStages == {"Idle", "StagingUnflushed", "StagingFlushed", "ActivatedUnflushed"}
ImpRec == [
    stage  : ImpStages,
    dstInc : OptIncSet,
    staged : [Keys -> OptValSet]
]
IdleImp == [stage |-> "Idle", dstInc |-> 0, staged |-> EmptyKeyMap]

BlindRetryRec == [
    active : BOOLEAN,
    data   : [Keys -> OptValSet]
]
IdleBlindRetry == [active |-> FALSE, data |-> EmptyKeyMap]

ReclaimPhases == {
    "Idle",
    "Scanned",
    "T0Passed",
    "T2Verified",
    "DataDeletedUnflushed",
    "DataDeletedFlushed"
}
ReclaimStateRec == [
    phase : ReclaimPhases,
    part  : Partitions \cup {"None"},
    inc   : OptIncSet
]
IdleRecl == [phase |-> "Idle", part |-> "None", inc |-> 0]

MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

VARIABLES
    \* Volatile in-memory allocator floor (DB.nextIncarnation under incMu).
    nextInc,

    \* Live Pebble view (memtable overlaid on durable SSTs):
    liveCounter,    \* [0x04] nextIncarnation floor
    livePartMeta,   \* [0x01] Partitions -> [state, inc]
    liveReclaim,    \* [0x02] SUBSET (Partitions \X IncSet)
    liveData,       \* [0x03] (Partitions \X IncSet \X Keys) -> Values \cup {Nil}

    \* Durable on-disk Pebble view (flushed SSTs + L6 MANIFEST-synced ingests):
    durCounter,     \* [0x04] durable floor
    durPartMeta,    \* [0x01] durable partition metadata
    durReclaim,     \* [0x02] durable reclaim/staging queue
    durData,        \* [0x03] durable data rows

    \* Per-partition durability tracker for CreatePartition (models createdWriteSeq
    \* vs flushedSeq: FALSE after CreatePartition until FlushMemtable succeeds).
    createFlushed,  \* [Partitions -> BOOLEAN]

    \* Active per-incarnation reference pins (readers/snapshots + staging importers).
    pins,           \* [IncSet -> 0..MaxPins]

    \* Per-partition streaming PartitionImporter state machine.
    imp,            \* [Partitions -> ImpRec]

    \* Bug-only state for BugFinishFlushFailRetrySplitBrain: caller saw err without
    \* Committed=TRUE on FinishImportFlushFail and holds a pending blind retry.
    blindRetry,     \* [Partitions -> BlindRetryRec]

    \* Single-threaded RunReclaimOnce state machine (serialized by DB.reclaimMu).
    recl,           \* ReclaimStateRec

    \* Ground-truth logical oracle per partition (live vs durable).
    oracleActive,    \* [Partitions -> BOOLEAN]
    oracleData,      \* [Partitions -> [Keys -> OptValSet]]
    durOracleActive, \* [Partitions -> BOOLEAN]
    durOracleData,   \* [Partitions -> [Keys -> OptValSet]]

    \* Fault counters and safety violation latches (always FALSE in clean runs).
    crashes,           \* 0..MaxCrashes
    flushFails,        \* 0..MaxFlushFails
    incReused,         \* TRUE if allocation reused an inc with existing [0x03] data
    pinnedDataDeleted  \* TRUE if ReclaimT3 deleted [0x03] keys of a pinned inc

vars == <<
    nextInc,
    liveCounter, livePartMeta, liveReclaim, liveData,
    durCounter, durPartMeta, durReclaim, durData,
    createFlushed, pins, imp, blindRetry, recl,
    oracleActive, oracleData, durOracleActive, durOracleData,
    crashes, flushFails, incReused, pinnedDataDeleted
>>

-----------------------------------------------------------------------------
\* Helpers

HasDataIn(dataMap, p, i) ==
    \E k \in Keys : dataMap[<<p, i, k>>] # Nil

ClearIncData(dataMap, p, i) ==
    [t \in DataDomain |-> IF t[1] = p /\ t[2] = i THEN Nil ELSE dataMap[t]]

\* Advance importer stage on DB-wide memtable flush.
\* When ActivatedUnflushed flushes, Finish returns immediately and releases
\* its staging pin via defer releaseLocked() (snapshot.go:472, 561-574).
FlushImp(im) ==
    CASE im.stage = "StagingUnflushed"   -> [im EXCEPT !.stage = "StagingFlushed"]
      [] im.stage = "ActivatedUnflushed" -> IdleImp
      [] OTHER                           -> im

ActivatedFlushingPinCount(i) ==
    Cardinality({p \in Partitions : imp[p].stage = "ActivatedUnflushed" /\ imp[p].dstInc = i})

\* Advance reclaimer stage on DB-wide memtable flush.
FlushRecl(rc) ==
    CASE rc.phase = "DataDeletedUnflushed" -> [rc EXCEPT !.phase = "DataDeletedFlushed"]
      [] OTHER                             -> rc

\* recoverIncarnationFloorAndPending (db.go:587-664):
\* Scans [0x04], [0x01] (including StateDeleted tombstones), and [0x02].
RecoveredFloor ==
    MaxSet(
        {durCounter}
        \cup {durPartMeta[p].inc : p \in Partitions}
        \cup {pi[2] : pi \in durReclaim}
    )

-----------------------------------------------------------------------------
\* Initial state

Init ==
    /\ nextInc = 0
    /\ liveCounter = 0
    /\ livePartMeta = [p \in Partitions |-> AbsentMeta]
    /\ liveReclaim = {}
    /\ liveData = [t \in DataDomain |-> Nil]
    /\ durCounter = 0
    /\ durPartMeta = [p \in Partitions |-> AbsentMeta]
    /\ durReclaim = {}
    /\ durData = [t \in DataDomain |-> Nil]
    /\ createFlushed = [p \in Partitions |-> TRUE]
    /\ pins = [i \in IncSet |-> 0]
    /\ imp = [p \in Partitions |-> IdleImp]
    /\ blindRetry = [p \in Partitions |-> IdleBlindRetry]
    /\ recl = IdleRecl
    /\ oracleActive = [p \in Partitions |-> FALSE]
    /\ oracleData = [p \in Partitions |-> EmptyKeyMap]
    /\ durOracleActive = [p \in Partitions |-> FALSE]
    /\ durOracleData = [p \in Partitions |-> EmptyKeyMap]
    /\ crashes = 0
    /\ flushFails = 0
    /\ incReused = FALSE
    /\ pinnedDataDeleted = FALSE

-----------------------------------------------------------------------------
\* 1. CreatePartition(p)
\* Go: DB.CreatePartition (partition.go:81-144) under incMu.Lock().
\* Allocates inc = nextInc + 1, writes [0x04]=inc + [0x01][p]=Active(inc) to
\* memtable ONLY (DisableWAL=true), and records createFlushed'[p] = FALSE
\* (createdWriteSeq > flushedSeq).

CreatePartition(p) ==
    /\ livePartMeta[p].state \in {"Absent", "Deleted"}
    /\ nextInc < MaxInc
    /\ LET inc == nextInc + 1
       IN /\ nextInc' = inc
          /\ liveCounter' = inc
          /\ livePartMeta' = [livePartMeta EXCEPT ![p] = [state |-> "Active", inc |-> inc]]
          /\ createFlushed' = [createFlushed EXCEPT ![p] = FALSE]
          /\ oracleActive' = [oracleActive EXCEPT ![p] = TRUE]
          /\ oracleData' = [oracleData EXCEPT ![p] = EmptyKeyMap]
          /\ incReused' = (incReused \/ HasDataIn(durData, p, inc) \/ HasDataIn(liveData, p, inc))
          /\ UNCHANGED <<
                 liveReclaim, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 pins, imp, blindRetry, recl,
                 durOracleActive, durOracleData,
                 crashes, flushFails, pinnedDataDeleted
             >>

-----------------------------------------------------------------------------
\* 2. ApplyWrite(p, k, v) / ApplyDelete(p, k)
\* Go: PartitionHandle.Apply (partition.go:634-728) under applyMu + incMu.RLock.
\* Writes [0x03][p, inc, k] to memtable ONLY (DisableWAL=true).

ApplyWrite(p, k, v) ==
    /\ livePartMeta[p].state = "Active"
    /\ LET inc == livePartMeta[p].inc
       IN /\ liveData[<<p, inc, k>>] # v
          /\ liveData' = [liveData EXCEPT ![<<p, inc, k>>] = v]
          /\ oracleData' = [oracleData EXCEPT ![p][k] = v]
          /\ UNCHANGED <<
                 nextInc, liveCounter, livePartMeta, liveReclaim,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, pins, imp, blindRetry, recl,
                 oracleActive, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

ApplyDelete(p, k) ==
    /\ livePartMeta[p].state = "Active"
    /\ LET inc == livePartMeta[p].inc
       IN /\ liveData[<<p, inc, k>>] # Nil
          /\ liveData' = [liveData EXCEPT ![<<p, inc, k>>] = Nil]
          /\ oracleData' = [oracleData EXCEPT ![p][k] = Nil]
          /\ UNCHANGED <<
                 nextInc, liveCounter, livePartMeta, liveReclaim,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, pins, imp, blindRetry, recl,
                 oracleActive, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

-----------------------------------------------------------------------------
\* 3. FlushMemtable (coalesced DB-wide memtable flush)
\* Go: DB.FlushContext / runFlush (flush.go:85-273).
\* Coalesced DB-wide memtable rotation commits `dur' = live` atomically and
\* advances all pending flush waiters (createFlushed, imp, recl).
\* Non-crash transient flush failures are modeled explicitly at every fallible
\* caller flush site: BeginImportFlushFail, FinishImportFlushFail, and
\* ReclaimPhase1FlushFail (plus post-ReclaimPhase2DeleteMarker crash before flush).

HasUnflushedMemtable ==
    \/ liveCounter # durCounter
    \/ livePartMeta # durPartMeta
    \/ liveReclaim # durReclaim
    \/ liveData # durData
    \/ \E p \in Partitions : ~createFlushed[p]
    \/ \E p \in Partitions : imp[p].stage \in {"StagingUnflushed", "ActivatedUnflushed"}
    \/ recl.phase = "DataDeletedUnflushed"

FlushMemtable ==
    /\ HasUnflushedMemtable
    /\ durCounter' = liveCounter
    /\ durPartMeta' = livePartMeta
    /\ durReclaim' = liveReclaim
    /\ durData' = liveData
    /\ durOracleActive' = oracleActive
    /\ durOracleData' = oracleData
    /\ createFlushed' = [p \in Partitions |-> TRUE]
    /\ imp' = [p \in Partitions |-> FlushImp(imp[p])]
    /\ pins' = [i \in IncSet |-> pins[i] - ActivatedFlushingPinCount(i)]
    /\ recl' = FlushRecl(recl)
    /\ UNCHANGED <<
           nextInc, liveCounter, livePartMeta, liveReclaim, liveData,
           blindRetry, oracleActive, oracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

-----------------------------------------------------------------------------
\* 4. IngestSortedSST(p, k, v)
\* Go: PartitionHandle.IngestSortedSST (ingest.go:113-476).
\* Clean protocol requires CreatePartition's [0x04]+[0x01] batch to be flushed
\* (`createFlushed[p]`) BEFORE linking an L6 SST via pebble.IngestWithStats.
\*
\* Durability asymmetry (ingest.go:400-448):
\*   - When there is NO memtable overlap on <<p, inc, k>> (liveData = durData),
\*     Pebble links the SST straight into L6 and syncs MANIFEST: BOTH liveData
\*     and durData are updated WITHOUT flushing the memtable!
\*   - When there IS memtable overlap on <<p, inc, k>> (liveData # durData),
\*     Pebble queues a flushable ingest in memory (liveData only until flush).

IngestSortedSST(p, k, v) ==
    /\ livePartMeta[p].state = "Active"
    /\ (BugIngestBeforeCreateFlush \/ createFlushed[p])
    /\ LET inc == livePartMeta[p].inc
           noMemOverlap == (liveData[<<p, inc, k>>] = durData[<<p, inc, k>>])
           durTracksSameInc == (durPartMeta[p].state = "Active" /\ durPartMeta[p].inc = inc)
       IN /\ liveData[<<p, inc, k>>] # v
          /\ liveData' = [liveData EXCEPT ![<<p, inc, k>>] = v]
          /\ oracleData' = [oracleData EXCEPT ![p][k] = v]
          /\ durData' = IF noMemOverlap
                        THEN [durData EXCEPT ![<<p, inc, k>>] = v]
                        ELSE durData
          /\ durOracleData' = IF noMemOverlap /\ durTracksSameInc
                              THEN [durOracleData EXCEPT ![p][k] = v]
                              ELSE durOracleData
          /\ UNCHANGED <<
                 nextInc, liveCounter, livePartMeta, liveReclaim,
                 durCounter, durPartMeta, durReclaim,
                 createFlushed, pins, imp, blindRetry, recl,
                 oracleActive, durOracleActive,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

-----------------------------------------------------------------------------
\* 5. Streaming PartitionImporter lifecycle:
\*    BeginImportStage -> FlushMemtable (or BeginImportFlushFail) ->
\*    ImportIngest (0..N keys) -> ActivateImport ->
\*    FlushMemtable (unpins & returns) or FinishImportFlushFail (non-crash error)
\*    (plus AbortImport at any staging point).

\* Go: DB.NewPartitionImporter -> reserveStagingIncarnation (db.go:898-955).
\* Under incMu.Lock(): allocates dstInc, pins dstInc BEFORE writing [0x02],
\* writes [0x04]=dstInc + [0x02][p, dstInc] to memtable ONLY.
BeginImportStage(p) ==
    /\ imp[p].stage = "Idle"
    /\ Cardinality({q \in Partitions : imp[q].stage # "Idle"}) < MaxImporters
    /\ nextInc < MaxInc
    /\ LET dstInc == nextInc + 1
       IN /\ pins[dstInc] < MaxPins
          /\ nextInc' = dstInc
          /\ pins' = [pins EXCEPT ![dstInc] = @ + 1]
          /\ liveCounter' = dstInc
          /\ liveReclaim' = liveReclaim \cup {<<p, dstInc>>}
          /\ imp' = [imp EXCEPT ![p] = [
                 stage  |-> "StagingUnflushed",
                 dstInc |-> dstInc,
                 staged |-> EmptyKeyMap
             ]]
          /\ incReused' = (incReused \/ HasDataIn(durData, p, dstInc) \/ HasDataIn(liveData, p, dstInc))
          /\ UNCHANGED <<
                 livePartMeta, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, blindRetry, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, flushFails, pinnedDataDeleted
             >>

\* Go: reserveStagingIncarnation FlushContext error (db.go:957-960).
\* Non-crash failure: unpins dstInc and returns error; [0x02][p, dstInc]
\* remains in memtable for safe reclaim (or disappears on crash).
BeginImportFlushFail(p) ==
    /\ imp[p].stage = "StagingUnflushed"
    /\ flushFails < MaxFlushFails
    /\ LET dstInc == imp[p].dstInc
       IN /\ pins[dstInc] > 0
          /\ pins' = [pins EXCEPT ![dstInc] = @ - 1]
          /\ imp' = [imp EXCEPT ![p] = IdleImp]
          /\ flushFails' = flushFails + 1
          /\ UNCHANGED <<
                 nextInc,
                 liveCounter, livePartMeta, liveReclaim, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, blindRetry, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, incReused, pinnedDataDeleted
             >>

\* Go: PartitionImporter.Finish -> pebble.IngestWithStats (snapshot.go:536).
\* Clean protocol requires reserveStagingIncarnation's flush to have completed
\* (`stage = "StagingFlushed"`). Because dstInc is brand-new, there is zero
\* memtable overlap so Pebble links the SST directly into L6 (MANIFEST sync:
\* updates BOTH liveData and durData WITHOUT flushing memtable!).
ImportIngest(p, k, v) ==
    /\ imp[p].stage \in IF BugSkipPendingStagingFlush
                        THEN {"StagingUnflushed", "StagingFlushed"}
                        ELSE {"StagingFlushed"}
    /\ imp[p].staged[k] = Nil
    /\ LET dstInc == imp[p].dstInc
       IN /\ liveData' = [liveData EXCEPT ![<<p, dstInc, k>>] = v]
          /\ durData' = [durData EXCEPT ![<<p, dstInc, k>>] = v]
          /\ imp' = [imp EXCEPT ![p].staged[k] = v]
          /\ UNCHANGED <<
                 nextInc, liveCounter, livePartMeta, liveReclaim,
                 durCounter, durPartMeta, durReclaim,
                 createFlushed, pins, blindRetry, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

\* Go: PartitionImporter.Abort / Finish error before activation (snapshot.go:582-589, 645-673).
\* Unpins dstInc and closes importer; [0x02][p, dstInc] stays queued for reclaim.
AbortImport(p) ==
    /\ imp[p].stage \in {"StagingFlushed"}
    /\ LET dstInc == imp[p].dstInc
       IN /\ pins[dstInc] > 0
          /\ pins' = [pins EXCEPT ![dstInc] = @ - 1]
          /\ imp' = [imp EXCEPT ![p] = IdleImp]
          /\ UNCHANGED <<
                 nextInc,
                 liveCounter, livePartMeta, liveReclaim, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, blindRetry, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

\* Go: PartitionImporter.Finish -> commitActivationBatch (snapshot.go:554, 740-822).
\* Atomic under incMu.Lock() into memtable ONLY:
\*   - retires any existing Active oldInc into [0x02] (and hides its handles)
\*   - deletes [0x02][p, dstInc]
\*   - sets [0x01][p] = Active(dstInc)
\* Note: dstPin remains held until Finish's trailing FlushContext completes/fails.
ActivateImport(p) ==
    /\ imp[p].stage \in IF BugSkipPendingStagingFlush
                        THEN {"StagingUnflushed", "StagingFlushed"}
                        ELSE {"StagingFlushed"}
    /\ LET dstInc == imp[p].dstInc
           hadActive == (livePartMeta[p].state = "Active")
           oldInc == livePartMeta[p].inc
           newReclaim == IF hadActive /\ oldInc # dstInc
                         THEN (liveReclaim \ {<<p, dstInc>>}) \cup {<<p, oldInc>>}
                         ELSE liveReclaim \ {<<p, dstInc>>}
       IN /\ livePartMeta' = [livePartMeta EXCEPT ![p] = [state |-> "Active", inc |-> dstInc]]
          /\ liveReclaim' = newReclaim
          /\ createFlushed' = [createFlushed EXCEPT ![p] = TRUE]
          /\ imp' = [imp EXCEPT
                 ![p].stage = "ActivatedUnflushed",
                 ![p].staged = IF BugFinishFlushFailRetrySplitBrain
                               THEN imp[p].staged
                               ELSE EmptyKeyMap
             ]
          /\ oracleActive' = [oracleActive EXCEPT ![p] = TRUE]
          /\ oracleData' = [oracleData EXCEPT ![p] = imp[p].staged]
          /\ UNCHANGED <<
                 nextInc, liveCounter, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 pins, blindRetry, recl,
                 durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

\* Go: PartitionImporter.Finish trailing FlushContext failed (non-crash error,
\* snapshot.go:472, 561-563).
\* Activation IS ALREADY LIVE in memtable (`livePartMeta[p] = Active(dstInc)`).
\*   - Clean protocol: Finish returns Committed=TRUE with err; caller knows
\*     activation is live and does NOT retry activation blindly (only retries flush).
\*   - BugFinishFlushFailRetrySplitBrain: Finish returns err without Committed=TRUE;
\*     caller assumes activation did not take effect and schedules a blind retry.
FinishImportFlushFail(p) ==
    /\ imp[p].stage = "ActivatedUnflushed"
    /\ flushFails < MaxFlushFails
    /\ LET dstInc == imp[p].dstInc
       IN /\ pins[dstInc] > 0
          /\ pins' = [pins EXCEPT ![dstInc] = @ - 1]
          /\ imp' = [imp EXCEPT ![p] = IdleImp]
          /\ flushFails' = flushFails + 1
          /\ blindRetry' = IF BugFinishFlushFailRetrySplitBrain
                           THEN [blindRetry EXCEPT ![p] = [active |-> TRUE, data |-> imp[p].staged]]
                           ELSE blindRetry
          /\ UNCHANGED <<
                 nextInc,
                 liveCounter, livePartMeta, liveReclaim, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, incReused, pinnedDataDeleted
             >>

\* Negative-control action (enabled ONLY when BugFinishFlushFailRetrySplitBrain = TRUE):
\* Caller received a flush error without Committed=TRUE and blindly retries
\* importing and activating its stale snapshot over whatever live mutations or
\* hides occurred after the already-committed activation -> split-brain!
CallerBlindRetryActivate(p) ==
    /\ BugFinishFlushFailRetrySplitBrain
    /\ blindRetry[p].active
    /\ imp[p].stage = "Idle"
    /\ nextInc < MaxInc
    /\ LET retryInc == nextInc + 1
           hadActive == (livePartMeta[p].state = "Active")
           oldInc == livePartMeta[p].inc
           newReclaim == IF hadActive
                         THEN liveReclaim \cup {<<p, oldInc>>}
                         ELSE liveReclaim
           newLiveData == [t \in DataDomain |->
                              IF t[1] = p /\ t[2] = retryInc
                              THEN blindRetry[p].data[t[3]]
                              ELSE liveData[t]]
           newDurData == [t \in DataDomain |->
                             IF t[1] = p /\ t[2] = retryInc
                             THEN blindRetry[p].data[t[3]]
                             ELSE durData[t]]
       IN /\ nextInc' = retryInc
          /\ liveCounter' = retryInc
          /\ livePartMeta' = [livePartMeta EXCEPT ![p] = [state |-> "Active", inc |-> retryInc]]
          /\ liveReclaim' = newReclaim
          /\ liveData' = newLiveData
          /\ durCounter' = retryInc
          /\ durPartMeta' = livePartMeta'
          /\ durReclaim' = newReclaim
          /\ durData' = newDurData
          /\ createFlushed' = [q \in Partitions |-> TRUE]
          /\ blindRetry' = [blindRetry EXCEPT ![p] = IdleBlindRetry]
          /\ imp' = [q \in Partitions |-> FlushImp(imp[q])]
          /\ pins' = [i \in IncSet |-> pins[i] - ActivatedFlushingPinCount(i)]
          /\ recl' = FlushRecl(recl)
          \* Notice: oracleActive/oracleData represent true committed linearizable
          \* state (including any ApplyWrite/ApplyDelete/Hide after the first
          \* committed activation); blind retry clobbers them without consensus!
          /\ UNCHANGED <<
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

-----------------------------------------------------------------------------
\* 6. Reader/Snapshot Incarnation Pins: AcquirePin / ReleasePin
\* Go: PartitionHandle.acquirePinnedRead (partition.go:830-853),
\*     PartitionSnapshot.Close / PartitionIter.Close (partition.go:1168, 1309).
\* A reader can pin (p, inc) iff a non-hidden handle exists, i.e.,
\* livePartMeta[p] is Active at inc (hideRegisteredHandlesLocked runs under
\* incMu.Lock() before [0x01] switches away from inc).

\* Only reader pins may be released independently; an importer's staging pin
\* is held until BeginImportFlushFail / AbortImport / FlushMemtable /
\* FinishImportFlushFail.
ImporterPinCount(i) ==
    Cardinality({p \in Partitions : imp[p].stage # "Idle" /\ imp[p].dstInc = i})

TotalReaderPins ==
    Cardinality({i \in IncSet : pins[i] > ImporterPinCount(i)})

AcquirePin(p) ==
    /\ livePartMeta[p].state = "Active"
    /\ TotalReaderPins < MaxReaderPins
    /\ LET inc == livePartMeta[p].inc
       IN /\ pins[inc] - ImporterPinCount(inc) = 0
          /\ pins[inc] < MaxPins
          /\ pins' = [pins EXCEPT ![inc] = @ + 1]
          /\ UNCHANGED <<
                 nextInc,
                 liveCounter, livePartMeta, liveReclaim, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 createFlushed, imp, blindRetry, recl,
                 oracleActive, oracleData, durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

ReleasePin(i) ==
    /\ pins[i] > ImporterPinCount(i)
    /\ pins' = [pins EXCEPT ![i] = @ - 1]
    /\ UNCHANGED <<
           nextInc,
           liveCounter, livePartMeta, liveReclaim, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, imp, blindRetry, recl,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

-----------------------------------------------------------------------------
\* 7. HideAndScheduleReclaim + RunReclaimOnce (Scan -> T0 -> T1/T2 -> T3 ->
\*    Phase 1 DeleteRange -> Phase 1 Flush -> Phase 2 Delete [0x02] -> Phase 2 Flush)

\* Go: PartitionHandle.HideAndScheduleReclaimWithMeta (partition.go:1386-1503).
\* Under incMu.Lock(): hides registered handles BEFORE applyBatch writes
\* [0x01][p]=StateDeleted and [0x02][p, oldInc] to memtable ONLY.
\* Trailing FlushContext (partition.go:1507) is a separate FlushMemtable action!
HideAndScheduleReclaim(p) ==
    /\ livePartMeta[p].state = "Active"
    /\ LET oldInc == livePartMeta[p].inc
       IN /\ livePartMeta' = [livePartMeta EXCEPT ![p] = [state |-> "Deleted", inc |-> oldInc]]
          /\ liveReclaim' = liveReclaim \cup {<<p, oldInc>>}
          /\ createFlushed' = [createFlushed EXCEPT ![p] = TRUE]
          /\ oracleActive' = [oracleActive EXCEPT ![p] = FALSE]
          /\ oracleData' = [oracleData EXCEPT ![p] = EmptyKeyMap]
          /\ UNCHANGED <<
                 nextInc, liveCounter, liveData,
                 durCounter, durPartMeta, durReclaim, durData,
                 pins, imp, blindRetry, recl,
                 durOracleActive, durOracleData,
                 crashes, flushFails, incReused, pinnedDataDeleted
             >>

\* Go: RunReclaimOnce step 1: scanReclaimQueue (reclaim.go:91, unlocked wrt incMu).
ReclaimScan(p, i) ==
    /\ recl.phase = "Idle"
    /\ <<p, i>> \in liveReclaim
    /\ recl' = [phase |-> "Scanned", part |-> p, inc |-> i]
    /\ UNCHANGED <<
           nextInc,
           liveCounter, livePartMeta, liveReclaim, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

\* Go: RunReclaimOnce T0 pin check (reclaim.go:107).
ReclaimT0CheckPin ==
    /\ recl.phase = "Scanned"
    /\ recl' = IF pins[recl.inc] = 0
               THEN [recl EXCEPT !.phase = "T0Passed"]
               ELSE IdleRecl
    /\ UNCHANGED <<
           nextInc,
           liveCounter, livePartMeta, liveReclaim, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

\* Go: RunReclaimOnce T1/T2 consistent snapshot verification (reclaim.go:119, 255-316).
\* Confirms [0x02][p, i] still exists and [0x01][p] does not reference i as Active.
ReclaimT1T2Verify ==
    /\ recl.phase = "T0Passed"
    /\ LET p == recl.part
           i == recl.inc
           stillQueued == (<<p, i>> \in liveReclaim)
           isActive == (livePartMeta[p].state = "Active" /\ livePartMeta[p].inc = i)
       IN recl' = IF stillQueued /\ ~isActive
                  THEN [recl EXCEPT !.phase = "T2Verified"]
                  ELSE IdleRecl
    /\ UNCHANGED <<
           nextInc,
           liveCounter, livePartMeta, liveReclaim, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

\* Go: RunReclaimOnce T3 post-snapshot pin recheck + Phase 1 DeleteRange
\* (reclaim.go:135, 164). Deletes [0x03][p, i, *] in memtable ONLY; Phase 1
\* FlushContext (reclaim.go:168) is a separate FlushMemtable action!
ReclaimT3CheckPinsAndDeleteRange ==
    /\ recl.phase = "T2Verified"
    /\ LET p == recl.part
           i == recl.inc
       IN IF ~BugReclaimSkipT3PinRecheck /\ pins[i] > 0
          THEN /\ recl' = IdleRecl
               /\ UNCHANGED <<liveData, pinnedDataDeleted>>
          ELSE /\ liveData' = ClearIncData(liveData, p, i)
               /\ pinnedDataDeleted' = (pinnedDataDeleted \/ (pins[i] > 0 /\ HasDataIn(liveData, p, i)))
               /\ recl' = [recl EXCEPT !.phase = "DataDeletedUnflushed"]
    /\ UNCHANGED <<
           nextInc, liveCounter, livePartMeta, liveReclaim,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused
       >>

\* Go: RunReclaimOnce Phase 1 FlushContext error (reclaim.go:168-170).
\* Non-crash failure: returns error BEFORE deleting [0x02] marker.
ReclaimPhase1FlushFail ==
    /\ recl.phase = "DataDeletedUnflushed"
    /\ flushFails < MaxFlushFails
    /\ recl' = IdleRecl
    /\ flushFails' = flushFails + 1
    /\ UNCHANGED <<
           nextInc,
           liveCounter, livePartMeta, liveReclaim, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, incReused, pinnedDataDeleted
       >>

\* Go: RunReclaimOnce Phase 2 delete [0x02] marker batch (reclaim.go:187-204).
\* Enabled ONLY after Phase 1 FlushMemtable made DeleteRange durable in durData!
\* Writes [0x02] deletion to memtable ONLY and returns to Idle; the trailing
\* FlushContext (reclaim.go:224) is modeled by subsequent FlushMemtable (durable)
\* or CrashAndRecover before flush (durReclaim retains [0x02] over empty durData).
ReclaimPhase2DeleteMarker ==
    /\ recl.phase = "DataDeletedFlushed"
    /\ liveReclaim' = liveReclaim \ {<<recl.part, recl.inc>>}
    /\ recl' = IdleRecl
    /\ UNCHANGED <<
           nextInc, liveCounter, livePartMeta, liveData,
           durCounter, durPartMeta, durReclaim, durData,
           createFlushed, pins, imp, blindRetry,
           oracleActive, oracleData, durOracleActive, durOracleData,
           crashes, flushFails, incReused, pinnedDataDeleted
       >>

-----------------------------------------------------------------------------
\* 8. CrashAndRecover
\* Go: Process crash (drops volatile Pebble memtable because DisableWAL=true)
\* followed by openDB -> recoverIncarnationFloorAndPending (db.go:566, 587-664).
\* Drops `live*` back to `dur*`, scans [0x04]/[0x01]/[0x02] for nextInc,
\* clears all pins, importers, blind retries, and in-flight reclaim passes.

\* Non-stutter crash guard: crashing when live == dur and all volatile state
\* (nextInc, pins, imp, blindRetry, recl) already equals the post-recovery state
\* is a pure no-op on every protocol variable; pruning it is an exact reduction.
HasVolatileStateToLose ==
    \/ HasUnflushedMemtable
    \/ nextInc # RecoveredFloor
    \/ \E i \in IncSet : pins[i] > 0
    \/ \E p \in Partitions : imp[p].stage # "Idle" \/ blindRetry[p].active
    \/ recl.phase # "Idle"

CrashAndRecover ==
    /\ crashes < MaxCrashes
    /\ HasVolatileStateToLose
    /\ crashes' = crashes + 1
    /\ liveCounter' = durCounter
    /\ livePartMeta' = durPartMeta
    /\ liveReclaim' = durReclaim
    /\ liveData' = durData
    /\ nextInc' = RecoveredFloor
    /\ createFlushed' = [p \in Partitions |-> TRUE]
    /\ pins' = [i \in IncSet |-> 0]
    /\ imp' = [p \in Partitions |-> IdleImp]
    /\ blindRetry' = [p \in Partitions |-> IdleBlindRetry]
    /\ recl' = IdleRecl
    /\ oracleActive' = durOracleActive
    /\ oracleData' = durOracleData
    /\ UNCHANGED <<
           durCounter, durPartMeta, durReclaim, durData,
           durOracleActive, durOracleData,
           flushFails, incReused, pinnedDataDeleted
       >>

-----------------------------------------------------------------------------
\* Next-state relation and specification

Next ==
    \/ \E p \in Partitions : CreatePartition(p)
    \/ \E p \in Partitions, k \in Keys, v \in Values : ApplyWrite(p, k, v)
    \/ \E p \in Partitions, k \in Keys : ApplyDelete(p, k)
    \/ FlushMemtable
    \/ \E p \in Partitions, k \in Keys, v \in Values : IngestSortedSST(p, k, v)
    \/ \E p \in Partitions : BeginImportStage(p)
    \/ \E p \in Partitions : BeginImportFlushFail(p)
    \/ \E p \in Partitions, k \in Keys, v \in Values : ImportIngest(p, k, v)
    \/ \E p \in Partitions : AbortImport(p)
    \/ \E p \in Partitions : ActivateImport(p)
    \/ \E p \in Partitions : FinishImportFlushFail(p)
    \/ \E p \in Partitions : CallerBlindRetryActivate(p)
    \/ \E p \in Partitions : AcquirePin(p)
    \/ \E i \in IncSet : ReleasePin(i)
    \/ \E p \in Partitions : HideAndScheduleReclaim(p)
    \/ \E p \in Partitions, i \in IncSet : ReclaimScan(p, i)
    \/ ReclaimT0CheckPin
    \/ ReclaimT1T2Verify
    \/ ReclaimT3CheckPinsAndDeleteRange
    \/ ReclaimPhase1FlushFail
    \/ ReclaimPhase2DeleteMarker
    \/ CrashAndRecover

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Type & Safety Invariants

TypeOK ==
    /\ nextInc \in OptIncSet
    /\ liveCounter \in OptIncSet
    /\ livePartMeta \in [Partitions -> PartMetaRec]
    /\ liveReclaim \subseteq ReclaimDomain
    /\ liveData \in [DataDomain -> OptValSet]
    /\ durCounter \in OptIncSet
    /\ durPartMeta \in [Partitions -> PartMetaRec]
    /\ durReclaim \subseteq ReclaimDomain
    /\ durData \in [DataDomain -> OptValSet]
    /\ createFlushed \in [Partitions -> BOOLEAN]
    /\ pins \in [IncSet -> 0..MaxPins]
    /\ imp \in [Partitions -> ImpRec]
    /\ blindRetry \in [Partitions -> BlindRetryRec]
    /\ recl \in ReclaimStateRec
    /\ oracleActive \in [Partitions -> BOOLEAN]
    /\ oracleData \in [Partitions -> [Keys -> OptValSet]]
    /\ durOracleActive \in [Partitions -> BOOLEAN]
    /\ durOracleData \in [Partitions -> [Keys -> OptValSet]]
    /\ crashes \in 0..MaxCrashes
    /\ flushFails \in 0..MaxFlushFails
    /\ incReused \in BOOLEAN
    /\ pinnedDataDeleted \in BOOLEAN

\* Invariant 1: No active/staging partition ever allocates an incarnation that
\* already has durable (or live) [0x03] keys from a prior incarnation.
NoIncarnationReuse ==
    ~incReused

\* Invariant 2: A freshly created (or empty) active partition never exposes
\* zombie [0x03] keys from a prior incarnation.
NoZombieResurrection ==
    \A p \in Partitions :
        (livePartMeta[p].state = "Active" /\ oracleActive[p] /\ \A k \in Keys : oracleData[p][k] = Nil) =>
            \A k \in Keys : liveData[<<p, livePartMeta[p].inc, k>>] = Nil

\* Invariant 3: No [0x03] key belonging to a pinned incarnation is ever deleted
\* by physical reclamation.
PinnedDataIntact ==
    ~pinnedDataDeleted

\* Invariant 4: Every durable [0x03] incarnation is tracked in durable [0x01]
\* (as Active) or durable [0x02] (reclaim_queue), guaranteeing crash-safe
\* orphan cleanup and incarnation floor recovery.
NoOrphanedDurableSST ==
    \A p \in Partitions, i \in IncSet :
        HasDataIn(durData, p, i) =>
            ( (durPartMeta[p].state = "Active" /\ durPartMeta[p].inc = i)
              \/ (<<p, i>> \in durReclaim) )

\* Invariant 5: Durable [0x04] counter floor covers every durable incarnation
\* in [0x01], [0x02], and [0x03].
CounterFloorValid ==
    /\ \A p \in Partitions, i \in IncSet :
           HasDataIn(durData, p, i) => durCounter >= i
    /\ \A p \in Partitions : durPartMeta[p].inc <= durCounter
    /\ \A pi \in durReclaim : pi[2] <= durCounter

\* Invariant 6: Live DB state matches the caller's committed linearizable oracle
\* (catches split-brain activation / blind retry clobbering live mutations).
LiveMatchesOracle ==
    \A p \in Partitions :
        /\ (livePartMeta[p].state = "Active") <=> oracleActive[p]
        /\ oracleActive[p] =>
               \A k \in Keys :
                   liveData[<<p, livePartMeta[p].inc, k>>] = oracleData[p][k]

=============================================================================
