-------------------------- MODULE QueueV2SingleCut --------------------------
(*
 * Single-Cut Crash-Recovery Formal Specification for Queue v2.
 *
 * Core Architectural Invariant (`PreCkptImmutable`):
 *   Until `checkpoint.bin` is atomically replaced at `newCkptSeq`, NO durable
 *   Pebble key (0x79 order, 0x7B exact, 0x7C metadata) representing live state
 *   from `<= ckpt.seq` is ever deleted or overwritten in-place.
 *
 * Eliminated complexity vs. QueueV2CrashRecovery:
 *   - ZERO 0x7C|0x05 (itemCancel), ZERO 0x7C|0x06 (coldAck), ZERO 0x7C|0x07 (coldRewrite)
 *   - ZERO RecoveryPreDeleted, ZERO recoveryMaterializedCold, ZERO recoveredMarkerSeq
 *   - ZERO ErrReplayIncomplete, ZERO multi-batch split-op recovery windows
 *   - Normal mode and WAL recovery replay (`ReplayNextWAL`) execute the EXACT
 *     SAME deterministic transition helper (`ApplyRecord`)!
 *
 * Added durable metadata:
 *   - ONE monotonic field in Pebble: `appliedCutSeq` (0x7C|0x08, uint64).
 *   - `pendingCut` (deletes, rewrites, cancels) embedded in `checkpoint.bin`
 *     and committed atomically to Pebble together with `appliedCutSeq = ckpt.seq`.
 *
 * 3-Step Checkpoint State Machine (`ckptStage`):
 *   1. BeginCheckpoint ("Idle" -> "Captured"):
 *        Snapshots hot/inProg/coldCount/ptrExists and freezes the active
 *        post-checkpoint overlay (`defDeletes`, `defRewrites`, `defCancels`)
 *        into `ckptSnap.pendingCut`, resetting the active overlay for all
 *        subsequent post-capture operations (`seq > ckptSnap.seq`).
 *   2. WriteCheckpointFile ("Captured" -> "FileWritten"):
 *        Flushes non-colliding post-ckpt Pebble rows (`idxDur' = idxLive`) and
 *        atomically replaces `checkpoint.bin` (`ckpt' = ckptSnap`).
 *   3. CommitCheckpointCut ("FileWritten" -> "Idle"):
 *        Atomically applies `ckpt.pendingCut` (deletes -> scopeCancel ->
 *        rewrites) to `idxLive`, advances `idxLive.appliedCutSeq = ckpt.seq`,
 *        and releases `ckptSnap` while leaving any post-capture active overlay
 *        entries untouched.
 *
 * Nine negative-control bug switches (all FALSE in clean/conformance configs):
 *   - BugDirectDeletePreCkptRow: mutate Pebble directly on pre-cut delete/rewrite
 *   - BugIngestCollidingSameIDRow: write colliding (k, at) row directly to Pebble
 *   - BugCommitCutBeforeCkptRename: apply pendingCut to Pebble before checkpoint.bin rename
 *   - BugSkipPendingCutOnOpen: omit applying ckpt.pendingCut when appliedCutSeq < ckptSeq
 *   - BugReapplyCommittedCut: omit appliedCutSeq >= cutSeq fence on cut application
 *   - BugLowMemNoInProgDedup: omit hot inProg lease dedup in DedupHotColdOverlap
 *   - BugOverwriteInFlightCutOnRetry: allow BeginCheckpoint after transient CommitCheckpointCut failure (SC-P0-1)
 *   - BugOpenRecyclesZeroLiveSeg: recycle 0-Pebble-ref sealed segments on Open when appliedCutSeq == 0 (SC-P0-2)
 *   - BugFlushFailInvertsAppliedCutSeq: advance appliedCutSeq without advancing partCkptSeq on FlushIndex failure (SC-P1-1)
 *
 * Model check with everystate (leaving >= 1 CPU free, e.g. -workers 12):
 *   everystate -workers 12 -deadlock -config QueueV2SingleCut.cfg QueueV2SingleCut.tla
 *)
EXTENDS Naturals, Integers, Sequences, FiniteSets, TLC

CONSTANTS
    Items,
    DueTimes,
    MaxSeq,
    MaxCrashes,
    \* Hardened protocol mode: enables split Open, physical segment recycling,
    \* non-crash CommitCheckpointCut failure/retry, and split CutApply vs FlushIndex.
    ModelHardened,
    \* Negative-control bug switches (all FALSE in clean/conformance configs)
    BugDirectDeletePreCkptRow,
    BugIngestCollidingSameIDRow,
    BugCommitCutBeforeCkptRename,
    BugSkipPendingCutOnOpen,
    BugReapplyCommittedCut,
    BugLowMemNoInProgDedup,
    BugOverwriteInFlightCutOnRetry,
    BugOpenRecyclesZeroLiveSeg,
    BugFlushFailInvertsAppliedCutSeq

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
CkptStages == {"Idle", "Captured", "FileWritten", "CutRetryPending", "CutApplied"}
OpenStages == {"None", "StoreOpened", "Purged", "CutCommitted", "Spilled"}
WALOps == {"Enqueue", "Claim", "Requeue", "Reschedule", "Ack", "CancelItem", "CancelScope"}

Max2(a, b) == IF a >= b THEN a ELSE b

NoOracle == [live |-> FALSE, leased |-> FALSE, at |-> 0, enqSeq |-> 0]
NoHot == [present |-> FALSE, at |-> 0, enqSeq |-> 0, lastMutSeq |-> 0]
NoInProg == [present |-> FALSE, isCold |-> FALSE, at |-> 0, enqSeq |-> 0]
NoRewrite == [present |-> FALSE, at |-> 0, enqSeq |-> 0]

EmptyOrder == [k \in Items |-> [t \in DueTimes |-> 0]]
EmptyExact == [k \in Items |-> [s \in PosSeqs |-> 0]]
EmptyRewrites == [k \in Items |-> NoRewrite]

EmptyCut == [
    deletes  |-> {},
    rewrites |-> EmptyRewrites,
    cancels  |-> 0
]

EmptyPrevCut == [
    valid |-> FALSE,
    seq   |-> 0,
    cut   |-> EmptyCut
]

EmptyIdx == [
    order         |-> EmptyOrder,
    exact         |-> EmptyExact,
    scopeCancel   |-> 0,
    appliedCutSeq |-> 0
]

EmptyCkpt == [
    valid       |-> FALSE,
    seq         |-> 0,
    hot         |-> [k \in Items |-> NoHot],
    inProg      |-> [k \in Items |-> NoInProg],
    coldCount   |-> 0,
    ptrExists   |-> FALSE,
    scopeCancel |-> 0,
    pendingCut  |-> EmptyCut
]

EmptyCkptSnap == [
    active      |-> FALSE,
    seq         |-> 0,
    hot         |-> [k \in Items |-> NoHot],
    inProg      |-> [k \in Items |-> NoInProg],
    coldCount   |-> 0,
    ptrExists   |-> FALSE,
    scopeCancel |-> 0,
    pendingCut  |-> EmptyCut
]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    wal,           \* Sequence of committed logical WAL records
    walFloor,      \* Monotonic WAL reclaim floor (records < walFloor dropped)
    mode,          \* "Normal" or "Recovering"
    appliedSeq,    \* Last WAL record applied to in-memory replica state
    oracle,        \* Ground-truth logical queue state (untouched by crash/spill/ckpt)
    hot,           \* Volatile hot-tier items
    inProg,        \* Volatile leased items
    coldCount,     \* Volatile descriptor ColdCount (unleased live cold rows)
    ptrExists,     \* Whether the pointer descriptor currently exists in memory
    defDeletes,    \* Volatile active post-cut deferred deletes: set of <<k, enqSeq, at>>
    defRewrites,   \* Volatile active post-cut deferred cold rows: [k -> [present, at, enqSeq]]
    defCancels,    \* Volatile active post-cut scope cancel watermark (not in Pebble yet)
    ckpt,          \* Durable checkpoint.bin snapshot (includes embedded pendingCut)
    ckptSnap,      \* In-flight Phase-1 checkpoint snapshot (double-buffered in-flight cut)
    ckptStage,     \* "Idle" | "Captured" | "FileWritten" | "CutRetryPending" | "CutApplied"
    idxLive,       \* Visible Pebble index (memtable + pendingDelta + durable SSTs)
    idxDur,        \* Durable Pebble index on disk (survives power loss)
    crashesSoFar,  \* Number of crashes so far (<= MaxCrashes)
    prevCut,       \* Auxiliary history for BugReapplyCommittedCut (constant EmptyPrevCut when FALSE)
    openStage,     \* Split Open stage when ModelHardened: "None" | "StoreOpened" | "Purged"
    openLowMem,    \* Whether current split Open is running under low memory
    partCkptSeq,   \* Partition.checkpointSeq watermark in RAM (SC-P1-1)
    unlinkedSegs   \* Physical coldlog segments (identified by enqSeq) unlinked on disk (SC-P0-2)

vars == <<wal, walFloor, mode, appliedSeq, oracle,
          hot, inProg, coldCount, ptrExists,
          defDeletes, defRewrites, defCancels,
          ckpt, ckptSnap, ckptStage,
          idxLive, idxDur, crashesSoFar, prevCut,
          openStage, openLowMem, partCkptSeq, unlinkedSegs>>

-----------------------------------------------------------------------------
(* Pure Index, Overlay, & Visibility Helpers *)

\* Active in-flight cut captured by BeginCheckpoint (empty when ckptStage = "Idle").
InFlightCut ==
    IF ckptStage # "Idle" THEN ckptSnap.pendingCut ELSE EmptyCut

\* Upper bound on sequence numbers protected against in-place Pebble mutation.
\* Covers BOTH durable ckpt.seq AND any captured in-flight ckptSnap.seq.
EffectiveDurableCut ==
    IF ckptStage # "Idle" THEN Max2(ckpt.seq, ckptSnap.seq) ELSE ckpt.seq

\* Effective logical scope cancel watermark across Pebble + in-flight cut + active overlay.
EffectiveScopeCancel ==
    Max2(idxLive.scopeCancel, Max2(InFlightCut.cancels, defCancels))

\* PutDirectCold writes 0x79 (at, k) -> enqSeq and 0x7B (k, enqSeq) -> at.
PutColdRow(idx, k, at, enqSeq) ==
    [idx EXCEPT
        !.order[k][at] = enqSeq,
        !.exact[k][enqSeq] = at]

\* DeleteItemWithWALSeq deletes 0x7B (k, enqSeq) and deletes 0x79 at BOTH the
\* caller-supplied at AND the stored 0x7B AtMS (checking EnqueueSeq <= enqSeq).
DelColdRow(idx, k, at, enqSeq) ==
    LET storedAt == idx.exact[k][enqSeq]
    IN [idx EXCEPT
        !.exact[k][enqSeq] = 0,
        !.order[k] = [t \in DueTimes |->
            IF (t = at \/ (storedAt > 0 /\ t = storedAt))
               /\ idx.order[k][t] <= enqSeq
            THEN 0
            ELSE idx.order[k][t]]]

\* Atomically apply a pendingCut (deletes -> scopeCancel -> rewrites) and
\* advance 0x7C|0x08 appliedCutSeq to cutSeq.
ApplyCut(idx, cut, cutSeq) ==
    LET delPairs == { <<d[1], d[2]>> : d \in cut.deletes }
        delOrder == { <<d[1], d[3], d[2]>> : d \in cut.deletes }
                    \cup { <<d[1], idx.exact[d[1]][d[2]], d[2]>> :
                           d \in { x \in cut.deletes : idx.exact[x[1]][x[2]] > 0 } }
        idx1 == [idx EXCEPT
            !.order = [k \in Items |-> [t \in DueTimes |->
                IF \E m \in delOrder : m[1] = k /\ m[2] = t /\ idx.order[k][t] <= m[3]
                THEN 0
                ELSE idx.order[k][t]]],
            !.exact = [k \in Items |-> [s \in PosSeqs |->
                IF <<k, s>> \in delPairs THEN 0 ELSE idx.exact[k][s]]]]
        idx2 == [idx1 EXCEPT !.scopeCancel = Max2(@, cut.cancels)]
        idx3 == [idx2 EXCEPT
            !.order = [k \in Items |-> [t \in DueTimes |->
                IF cut.rewrites[k].present /\ cut.rewrites[k].at = t
                THEN cut.rewrites[k].enqSeq
                ELSE idx2.order[k][t]]],
            !.exact = [k \in Items |-> [s \in PosSeqs |->
                IF cut.rewrites[k].present /\ cut.rewrites[k].enqSeq = s
                THEN cut.rewrites[k].at
                ELSE idx2.exact[k][s]]]]
    IN [idx3 EXCEPT !.appliedCutSeq = Max2(@, cutSeq)]

\* Purge all Pebble rows with enqSeq > ckptSeq and clamp scopeCancel on open.
PurgeAboveSeq(idx, ckptSeq) ==
    [idx EXCEPT
        !.order = [k \in Items |-> [t \in DueTimes |->
            IF idx.order[k][t] > ckptSeq THEN 0 ELSE idx.order[k][t]]],
        !.exact = [k \in Items |-> [s \in PosSeqs |->
            IF s > ckptSeq THEN 0 ELSE idx.exact[k][s]]],
        !.scopeCancel = IF idx.scopeCancel > ckptSeq THEN ckptSeq ELSE idx.scopeCancel]

\* Layer masking predicates for logical cold reads across (activeOverlay, InFlightCut, idxLive).
IsMaskedInBase(k, enqSeq, at) ==
    <<k, enqSeq, at>> \in InFlightCut.deletes \/ <<k, enqSeq, at>> \in defDeletes

IsMaskedInFlight(k, enqSeq, at) ==
    <<k, enqSeq, at>> \in defDeletes

\* Set of logically visible cold enqSeqs at (k, at) across all 3 layers.
\* In a sound state, Cardinality(VisibleColdAtSet(k, at)) <= 1.
VisibleColdAtSet(k, at) ==
    LET s2 == IF defRewrites[k].present /\ defRewrites[k].at = at
                 /\ defRewrites[k].enqSeq > EffectiveScopeCancel
              THEN {defRewrites[k].enqSeq} ELSE {}
        s1 == IF InFlightCut.rewrites[k].present /\ InFlightCut.rewrites[k].at = at
                 /\ ~IsMaskedInFlight(k, InFlightCut.rewrites[k].enqSeq, at)
                 /\ InFlightCut.rewrites[k].enqSeq > EffectiveScopeCancel
              THEN {InFlightCut.rewrites[k].enqSeq} ELSE {}
        s0 == IF idxLive.order[k][at] > 0
                 /\ ~IsMaskedInBase(k, idxLive.order[k][at], at)
                 /\ idxLive.order[k][at] > EffectiveScopeCancel
              THEN {idxLive.order[k][at]} ELSE {}
    IN s2 \cup s1 \cup s0

\* Set of logically visible cold due times for exact (k, s) across all 3 layers.
VisibleColdExactAtSet(k, s) ==
    IF s <= EffectiveScopeCancel THEN {}
    ELSE LET t2 == IF defRewrites[k].present /\ defRewrites[k].enqSeq = s
                   THEN {defRewrites[k].at} ELSE {}
             t1 == IF InFlightCut.rewrites[k].present /\ InFlightCut.rewrites[k].enqSeq = s
                      /\ ~IsMaskedInFlight(k, s, InFlightCut.rewrites[k].at)
                   THEN {InFlightCut.rewrites[k].at} ELSE {}
             t0 == IF idxLive.exact[k][s] > 0
                      /\ ~IsMaskedInBase(k, s, idxLive.exact[k][s])
                   THEN {idxLive.exact[k][s]} ELSE {}
         IN t2 \cup t1 \cup t0

VisibleColdRows ==
    { <<k, t, s>> \in Items \X DueTimes \X PosSeqs : s \in VisibleColdAtSet(k, t) }

LiveOrderRows(idx, scopeCancelSeq) ==
    { <<k, t>> \in Items \X DueTimes :
        idx.order[k][t] > 0 /\ idx.order[k][t] > scopeCancelSeq }

PtrIsEmpty(h, ip, cc) ==
    /\ cc = 0
    /\ \A k \in Items : ~h[k].present /\ ~ip[k].present

\* Physical coldlog segments (keyed by enqSeq) referenced by durable Pebble vs checkpoint pendingCut.
PebbleDurSegs(idx) ==
    { s \in PosSeqs : \E k \in Items : idx.exact[k][s] > 0 }

PendingCutSegs(c) ==
    IF c.valid
    THEN { c.pendingCut.rewrites[k].enqSeq :
           k \in { x \in Items : c.pendingCut.rewrites[x].present } }
    ELSE {}

\* True when writing (k, at, enqSeq) directly into idxLive would clobber either
\* a live pre-cut row in idxLive, a deferred delete target, or an in-flight cut rewrite.
HasOrderCollision(idx, k, at, delSet) ==
    \/ (idx.order[k][at] > idx.scopeCancel
        /\ idx.order[k][at] <= IF ModelHardened
                               THEN Max2(EffectiveDurableCut, Max2(InFlightCut.cancels, defCancels))
                               ELSE EffectiveDurableCut)
    \/ (\E d \in delSet : d[1] = k /\ d[3] = at)
    \/ (\E d \in InFlightCut.deletes : d[1] = k /\ d[3] = at)
    \/ (InFlightCut.rewrites[k].present /\ InFlightCut.rewrites[k].at = at)

\* Remove an existing cold copy (k, oldAt, enqSeq).
\* Pre-cut rows (enqSeq <= EffectiveDurableCut) are NEVER deleted from idxLive;
\* instead they are masked in defDeletes (unless BugDirectDeletePreCkptRow).
RemoveColdCopy(idx, dels, rws, k, oldAt, enqSeq) ==
    IF enqSeq <= EffectiveDurableCut
    THEN LET rwsNext == IF rws[k].present /\ rws[k].enqSeq = enqSeq
                        THEN [rws EXCEPT ![k] = NoRewrite]
                        ELSE rws
         IN IF BugDirectDeletePreCkptRow /\ idx.exact[k][enqSeq] = oldAt
            THEN [idx  |-> DelColdRow(idx, k, oldAt, enqSeq),
                  dels |-> dels,
                  rws  |-> rwsNext]
            ELSE LET needDel ==
                         \/ (idx.exact[k][enqSeq] = oldAt)
                         \/ (InFlightCut.rewrites[k].present
                             /\ InFlightCut.rewrites[k].enqSeq = enqSeq
                             /\ InFlightCut.rewrites[k].at = oldAt)
                 IN [idx  |-> idx,
                     dels |-> IF needDel THEN dels \cup {<<k, enqSeq, oldAt>>} ELSE dels,
                     rws  |-> rwsNext]
    ELSE IF rws[k].present /\ rws[k].enqSeq = enqSeq
         THEN [idx  |-> idx,
               dels |-> dels,
               rws  |-> [rws EXCEPT ![k] = NoRewrite]]
         ELSE [idx  |-> DelColdRow(idx, k, oldAt, enqSeq),
               dels |-> dels,
               rws  |-> rws]

\* True when (k, enqSeq) already has a pending deferred delete in defDeletes
\* or InFlightCut.deletes (e.g. after AbortCheckpoint lowers EffectiveDurableCut
\* while a pre-abort deferred delete for (k, enqSeq) remains in activeCut).
\* Writing (k, newAt, enqSeq) directly to Pebble would overwrite 0x7B(k, enqSeq)
\* while 0x79(oldAt, k) still exists in Pebble and cause the pending delete to
\* wipe the live item on the next CommitCheckpointCut!
HasExactOverlayDelete(k, enqSeq, delSet) ==
    \/ (\E d \in delSet : d[1] = k /\ d[2] = enqSeq)
    \/ (\E d \in InFlightCut.deletes : d[1] = k /\ d[2] = enqSeq)

\* Write a new cold copy (k, newAt, enqSeq).
\* Pre-cut rewrites, items with a pending exact deferred delete in the overlay,
\* and any row colliding on (k, newAt) with pre-cut/deferred/in-flight state go
\* into defRewrites instead of mutating idxLive in-place.
WriteColdCopy(idx, dels, rws, k, newAt, enqSeq) ==
    LET mustDefer ==
            \/ enqSeq <= EffectiveDurableCut
            \/ HasExactOverlayDelete(k, enqSeq, dels)
            \/ (~BugIngestCollidingSameIDRow /\ HasOrderCollision(idx, k, newAt, dels))
    IN IF mustDefer
       THEN [idx |-> idx,
             rws |-> [rws EXCEPT ![k] = [present |-> TRUE, at |-> newAt, enqSeq |-> enqSeq]]]
       ELSE [idx |-> PutColdRow(idx, k, newAt, enqSeq),
             rws |-> rws]

-----------------------------------------------------------------------------
(* Shared Logical State-Transition Helper: IDENTICAL for Normal Mode & Replay *)

ApplyRecord(rec, seq) ==
    LET k == rec.item
        at == rec.at
        oldAt == rec.oldAt
        enqSeq == rec.enqSeq
    IN CASE rec.op = "Enqueue" ->
            /\ ptrExists' = TRUE
            /\ IF rec.routeCold
               THEN LET w == WriteColdCopy(idxLive, defDeletes, defRewrites, k, at, enqSeq)
                    IN /\ hot' = hot
                       /\ idxLive' = w.idx
                       /\ defRewrites' = w.rws
                       /\ coldCount' = coldCount + 1
                       /\ UNCHANGED <<inProg, defDeletes, defCancels>>
               ELSE /\ hot' = [hot EXCEPT ![k] =
                          [present |-> TRUE, at |-> at, enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                    /\ UNCHANGED <<inProg, coldCount, idxLive, defDeletes, defRewrites, defCancels>>

         [] rec.op = "Claim" ->
            IF ~ptrExists
            THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
            ELSE IF hot[k].present
                 THEN /\ hot' = [hot EXCEPT ![k] = NoHot]
                      /\ inProg' = [inProg EXCEPT ![k] =
                            [present |-> TRUE, isCold |-> FALSE, at |-> at, enqSeq |-> enqSeq]]
                      /\ UNCHANGED <<coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
                 ELSE IF coldCount > 0 /\ enqSeq \in VisibleColdAtSet(k, at)
                      THEN /\ hot' = hot
                           /\ inProg' = [inProg EXCEPT ![k] =
                                 [present |-> TRUE, isCold |-> TRUE, at |-> at, enqSeq |-> enqSeq]]
                           /\ coldCount' = coldCount - 1
                           /\ UNCHANGED <<ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
                      ELSE UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>

         [] rec.op = "Requeue" ->
            IF ~inProg[k].present
            THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
            ELSE LET ip == inProg[k]
                     inPlaceCold == ip.isCold /\ rec.routeCold /\ at = ip.at
                 IN /\ inProg' = [inProg EXCEPT ![k] = NoInProg]
                    /\ ptrExists' = TRUE
                    /\ IF inPlaceCold
                       THEN /\ coldCount' = coldCount + 1
                            /\ UNCHANGED <<hot, idxLive, defDeletes, defRewrites, defCancels>>
                       ELSE LET r == IF ip.isCold
                                     THEN RemoveColdCopy(idxLive, defDeletes, defRewrites, k, ip.at, ip.enqSeq)
                                     ELSE [idx |-> idxLive, dels |-> defDeletes, rws |-> defRewrites]
                            IN IF rec.routeCold
                               THEN LET w == WriteColdCopy(r.idx, r.dels, r.rws, k, at, ip.enqSeq)
                                    IN /\ hot' = hot
                                       /\ idxLive' = w.idx
                                       /\ defDeletes' = r.dels
                                       /\ defRewrites' = w.rws
                                       /\ coldCount' = coldCount + 1
                                       /\ UNCHANGED defCancels
                               ELSE /\ hot' = [hot EXCEPT ![k] =
                                          [present |-> TRUE, at |-> at,
                                           enqSeq |-> ip.enqSeq, lastMutSeq |-> seq]]
                                    /\ idxLive' = r.idx
                                    /\ defDeletes' = r.dels
                                    /\ defRewrites' = r.rws
                                    /\ coldCount' = coldCount
                                    /\ UNCHANGED defCancels

         [] rec.op = "Reschedule" ->
            IF ~ptrExists
            THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
            ELSE IF hot[k].present
                 THEN IF rec.routeCold
                      THEN LET w == WriteColdCopy(idxLive, defDeletes, defRewrites, k, at, enqSeq)
                           IN /\ hot' = [hot EXCEPT ![k] = NoHot]
                              /\ idxLive' = w.idx
                              /\ defRewrites' = w.rws
                              /\ coldCount' = coldCount + 1
                              /\ UNCHANGED <<inProg, ptrExists, defDeletes, defCancels>>
                      ELSE /\ hot' = [hot EXCEPT ![k] =
                                 [present |-> TRUE, at |-> at,
                                  enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                           /\ UNCHANGED <<inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
                 ELSE IF coldCount > 0 /\ enqSeq \in VisibleColdAtSet(k, oldAt)
                      THEN LET r == RemoveColdCopy(idxLive, defDeletes, defRewrites, k, oldAt, enqSeq)
                           IN IF rec.routeCold
                              THEN LET w == WriteColdCopy(r.idx, r.dels, r.rws, k, at, enqSeq)
                                   IN /\ hot' = hot
                                      /\ idxLive' = w.idx
                                      /\ defDeletes' = r.dels
                                      /\ defRewrites' = w.rws
                                      /\ coldCount' = coldCount
                                      /\ UNCHANGED <<inProg, ptrExists, defCancels>>
                              ELSE /\ hot' = [hot EXCEPT ![k] =
                                         [present |-> TRUE, at |-> at,
                                          enqSeq |-> enqSeq, lastMutSeq |-> seq]]
                                   /\ idxLive' = r.idx
                                   /\ defDeletes' = r.dels
                                   /\ defRewrites' = r.rws
                                   /\ coldCount' = coldCount - 1
                                   /\ UNCHANGED <<inProg, ptrExists, defCancels>>
                      ELSE UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>

         [] rec.op = "Ack" ->
            IF ~inProg[k].present
            THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
            ELSE LET ip == inProg[k]
                     newIP == [inProg EXCEPT ![k] = NoInProg]
                 IN /\ inProg' = newIP
                    /\ ptrExists' = ~PtrIsEmpty(hot, newIP, coldCount)
                    /\ IF ip.isCold
                       THEN LET r == RemoveColdCopy(idxLive, defDeletes, defRewrites, k, ip.at, ip.enqSeq)
                            IN /\ idxLive' = r.idx
                               /\ defDeletes' = r.dels
                               /\ defRewrites' = r.rws
                       ELSE UNCHANGED <<idxLive, defDeletes, defRewrites>>
                    /\ UNCHANGED <<hot, coldCount, defCancels>>

         [] rec.op = "CancelItem" ->
            IF inProg[k].present
            THEN LET ip == inProg[k]
                     newIP == [inProg EXCEPT ![k] = NoInProg]
                 IN /\ inProg' = newIP
                    /\ hot' = hot
                    /\ coldCount' = coldCount
                    /\ ptrExists' = ~PtrIsEmpty(hot, newIP, coldCount)
                    /\ IF ip.isCold
                       THEN LET r == RemoveColdCopy(idxLive, defDeletes, defRewrites, k, ip.at, ip.enqSeq)
                            IN /\ idxLive' = r.idx
                               /\ defDeletes' = r.dels
                               /\ defRewrites' = r.rws
                       ELSE UNCHANGED <<idxLive, defDeletes, defRewrites>>
                    /\ UNCHANGED defCancels
            ELSE IF hot[k].present
                 THEN LET newHot == [hot EXCEPT ![k] = NoHot]
                      IN /\ hot' = newHot
                         /\ inProg' = inProg
                         /\ coldCount' = coldCount
                         /\ ptrExists' = ~PtrIsEmpty(newHot, inProg, coldCount)
                         /\ UNCHANGED <<idxLive, defDeletes, defRewrites, defCancels>>
                 ELSE IF coldCount > 0 /\ enqSeq \in VisibleColdAtSet(k, at)
                      THEN LET r == RemoveColdCopy(idxLive, defDeletes, defRewrites, k, at, enqSeq)
                               newCC == coldCount - 1
                           IN /\ hot' = hot
                              /\ inProg' = inProg
                              /\ coldCount' = newCC
                              /\ ptrExists' = ~PtrIsEmpty(hot, inProg, newCC)
                              /\ idxLive' = r.idx
                              /\ defDeletes' = r.dels
                              /\ defRewrites' = r.rws
                              /\ UNCHANGED defCancels
                      ELSE UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>

         [] rec.op = "CancelScope" ->
            LET hasColdState ==
                    \/ coldCount > 0
                    \/ \E x \in Items : inProg[x].present /\ inProg[x].isCold
                postCutLeasedCold ==
                    { x \in Items : inProg[x].present /\ inProg[x].isCold
                                    /\ inProg[x].enqSeq > EffectiveDurableCut
                                    /\ ~(defRewrites[x].present /\ defRewrites[x].enqSeq = inProg[x].enqSeq) }
                preCutLeasedDels ==
                    { <<x, inProg[x].enqSeq, inProg[x].at>> :
                      x \in { y \in Items :
                          inProg[y].present /\ inProg[y].isCold
                          /\ inProg[y].enqSeq <= EffectiveDurableCut
                          /\ (idxLive.exact[y][inProg[y].enqSeq] = inProg[y].at
                              \/ (InFlightCut.rewrites[y].present
                                  /\ InFlightCut.rewrites[y].enqSeq = inProg[y].enqSeq
                                  /\ InFlightCut.rewrites[y].at = inProg[y].at)) } }
                idxAfterDel == [idxLive EXCEPT
                    !.exact = [x \in Items |-> [s \in PosSeqs |->
                        IF x \in postCutLeasedCold /\ s = inProg[x].enqSeq
                        THEN 0
                        ELSE idxLive.exact[x][s]]],
                    !.order = [x \in Items |-> [t \in DueTimes |->
                        IF x \in postCutLeasedCold
                           /\ (t = inProg[x].at
                               \/ (idxLive.exact[x][inProg[x].enqSeq] > 0
                                   /\ t = idxLive.exact[x][inProg[x].enqSeq]))
                           /\ idxLive.order[x][t] <= inProg[x].enqSeq
                        THEN 0
                        ELSE idxLive.order[x][t]]]]
            IN /\ hot' = [x \in Items |-> NoHot]
               /\ inProg' = [x \in Items |-> NoInProg]
               /\ coldCount' = 0
               /\ ptrExists' = FALSE
               /\ defCancels' = IF hasColdState THEN Max2(defCancels, seq) ELSE defCancels
               /\ defDeletes' = defDeletes \cup preCutLeasedDels
               /\ defRewrites' = [x \in Items |->
                     IF defRewrites[x].present /\ defRewrites[x].enqSeq <= seq
                     THEN NoRewrite
                     ELSE defRewrites[x]]
               /\ idxLive' = idxAfterDel

-----------------------------------------------------------------------------
(* Initial State *)

Init ==
    /\ wal = <<>>
    /\ walFloor = 1
    /\ mode = "Normal"
    /\ appliedSeq = 0
    /\ oracle = [k \in Items |-> NoOracle]
    /\ hot = [k \in Items |-> NoHot]
    /\ inProg = [k \in Items |-> NoInProg]
    /\ coldCount = 0
    /\ ptrExists = FALSE
    /\ defDeletes = {}
    /\ defRewrites = EmptyRewrites
    /\ defCancels = 0
    /\ ckpt = EmptyCkpt
    /\ ckptSnap = EmptyCkptSnap
    /\ ckptStage = "Idle"
    /\ idxLive = EmptyIdx
    /\ idxDur = EmptyIdx
    /\ crashesSoFar = 0
    /\ prevCut = EmptyPrevCut
    /\ openStage = "None"
    /\ openLowMem = FALSE
    /\ partCkptSeq = 0
    /\ unlinkedSegs = {}

-----------------------------------------------------------------------------
(* Normal-Mode Logical Queue Operations *)

Enqueue(k, at, routeCold) ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ Len(wal) < MaxSeq
    /\ ~oracle[k].live
    /\ LET seq == Len(wal) + 1
           rec == [op |-> "Enqueue", item |-> k, at |-> at, oldAt |-> 0,
                   enqSeq |-> seq, routeCold |-> routeCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k] =
                [live |-> TRUE, leased |-> FALSE, at |-> at, enqSeq |-> seq]]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

Claim(k) ==
    /\ openStage = "None"
    /\ mode = "Normal"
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
       IN /\ (isHot \/ (coldCount > 0 /\ enqSeq \in VisibleColdAtSet(k, at)))
          /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k].leased = TRUE]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

Requeue(k, newAt, toCold) ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ oracle[k].leased
    /\ inProg[k].present
    /\ LET seq == Len(wal) + 1
           ip == inProg[k]
           rec == [op |-> "Requeue", item |-> k, at |-> newAt, oldAt |-> ip.at,
                   enqSeq |-> ip.enqSeq, routeCold |-> toCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k].leased = FALSE, ![k].at = newAt]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

Reschedule(k, newAt, toCold) ==
    /\ openStage = "None"
    /\ mode = "Normal"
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
       IN /\ (isHot \/ (coldCount > 0 /\ enqSeq \in VisibleColdAtSet(k, oldAt)))
          /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k].at = newAt]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

Ack(k) ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ oracle[k].leased
    /\ inProg[k].present
    /\ LET seq == Len(wal) + 1
           ip == inProg[k]
           rec == [op |-> "Ack", item |-> k, at |-> ip.at, oldAt |-> 0,
                   enqSeq |-> ip.enqSeq, routeCold |-> ip.isCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k] = NoOracle]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

CancelItem(k) ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ Len(wal) < MaxSeq
    /\ oracle[k].live
    /\ LET seq == Len(wal) + 1
           enqSeq == oracle[k].enqSeq
           at == oracle[k].at
           isLeased == inProg[k].present
           isHot == hot[k].present
           isCold == (isLeased /\ inProg[k].isCold) \/ (~isLeased /\ ~isHot)
           rec == [op |-> "CancelItem", item |-> k, at |-> at, oldAt |-> 0,
                   enqSeq |-> enqSeq, routeCold |-> isCold]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [oracle EXCEPT ![k] = NoOracle]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

CancelScope ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ Len(wal) < MaxSeq
    /\ \E k \in Items : oracle[k].live
    /\ LET seq == Len(wal) + 1
           rec == [op |-> "CancelScope", item |-> "none", at |-> 0, oldAt |-> 0,
                   enqSeq |-> 0, routeCold |-> FALSE]
       IN /\ wal' = Append(wal, rec)
          /\ appliedSeq' = seq
          /\ oracle' = [k \in Items |-> NoOracle]
          /\ ApplyRecord(rec, seq)
          /\ UNCHANGED <<walFloor, mode, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

-----------------------------------------------------------------------------
(* Background Storage Actions: Spill, 3-Step Checkpoint, Flush, GC, WAL Reclaim *)

\* Low-memory / reclaim spill of a hot item to cold (Normal or Recovering,
\* even while ckptStage # "Idle"!).
\* Unmodified hot items already covered by appliedCutSeq with no order collision
\* can write directly to idxLive (deduplicated on crash by DedupHotColdOverlap);
\* all modified or colliding hot items spill into defRewrites until next cut.
SpillHotToCold(k) ==
    /\ openStage = "None"
    /\ hot[k].present
    /\ LET h == hot[k]
           canWriteDirect ==
               /\ (h.enqSeq > EffectiveDurableCut \/ h.lastMutSeq <= idxLive.appliedCutSeq)
               /\ ~HasExactOverlayDelete(k, h.enqSeq, defDeletes)
               /\ ~HasOrderCollision(idxLive, k, h.at, defDeletes)
       IN /\ hot' = [hot EXCEPT ![k] = NoHot]
          /\ coldCount' = coldCount + 1
          /\ IF canWriteDirect
             THEN /\ idxLive' = PutColdRow(idxLive, k, h.at, h.enqSeq)
                  /\ defRewrites' = defRewrites
             ELSE /\ idxLive' = idxLive
                  /\ defRewrites' = [defRewrites EXCEPT ![k] =
                        [present |-> TRUE, at |-> h.at, enqSeq |-> h.enqSeq]]
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                         inProg, ptrExists, defDeletes, defCancels,
                         ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* 3-Step Checkpoint Phase 1: Capture snapshot and freeze active overlay into
\* ckptSnap.pendingCut, resetting active overlay for post-capture operations.
\* Allowed in BOTH Normal and Recovering mode (no ErrReplayIncomplete!).
\* Under BugOverwriteInFlightCutOnRetry (SC-P0-1), a live retry after transient
\* CommitCheckpointCut failure is erroneously allowed to start a fresh capture
\* while ckptStage = "CutRetryPending", overwriting ckptSnap/inFlightCut!
BeginCheckpoint ==
    /\ openStage = "None"
    /\ \/ (ckptStage = "Idle" /\ (appliedSeq > ckpt.seq \/ ~ckpt.valid))
       \/ (BugOverwriteInFlightCutOnRetry /\ ckptStage = "CutRetryPending")
    /\ ckptStage' = "Captured"
    /\ ckptSnap' = [
           active      |-> TRUE,
           seq         |-> appliedSeq,
           hot         |-> hot,
           inProg      |-> inProg,
           coldCount   |-> coldCount,
           ptrExists   |-> ptrExists,
           scopeCancel |-> EffectiveScopeCancel,
           pendingCut  |-> [
               deletes  |-> defDeletes,
               rewrites |-> defRewrites,
               cancels  |-> defCancels
           ]
       ]
    /\ defDeletes' = {}
    /\ defRewrites' = EmptyRewrites
    /\ defCancels' = 0
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   ckpt, idxLive, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* 3-Step Checkpoint Phase 2: Flush non-colliding post-ckpt Pebble rows and
\* atomically replace checkpoint.bin (embedding pendingCut).
WriteCheckpointFile ==
    /\ openStage = "None"
    /\ ckptStage = "Captured"
    /\ idxDur' = idxLive
    /\ ckpt' = [
           valid       |-> TRUE,
           seq         |-> ckptSnap.seq,
           hot         |-> ckptSnap.hot,
           inProg      |-> ckptSnap.inProg,
           coldCount   |-> ckptSnap.coldCount,
           ptrExists   |-> ckptSnap.ptrExists,
           scopeCancel |-> ckptSnap.scopeCancel,
           pendingCut  |-> ckptSnap.pendingCut
       ]
    /\ ckptStage' = "FileWritten"
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckptSnap, idxLive, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* 3-Step Checkpoint Phase 3 (legacy/conformance single-step when ~ModelHardened):
\* Atomically apply ckpt.pendingCut to idxLive and advance 0x7C|0x08 appliedCutSeq.
CommitCheckpointCut ==
    /\ ~ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "FileWritten"
    /\ idxLive' = ApplyCut(idxLive, ckpt.pendingCut, ckpt.seq)
    /\ ckptSnap' = EmptyCkptSnap
    /\ ckptStage' = "Idle"
    /\ prevCut' =
          IF BugReapplyCommittedCut /\ ~prevCut.valid
             /\ (ckpt.pendingCut.deletes # {}
                 \/ ckpt.pendingCut.cancels > 0
                 \/ \E k \in Items : ckpt.pendingCut.rewrites[k].present)
          THEN [valid |-> TRUE, seq |-> ckpt.seq, cut |-> ckpt.pendingCut]
          ELSE prevCut
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, idxDur, crashesSoFar,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* Non-crash pre-rename failure in Phase 2a ("Captured" -> "Idle"):
\* Calls AbortCheckpointCut() / mergeInFlightIntoActiveMetaLocked(), folding
\* ckptSnap.pendingCut back into the active overlay (defDeletes, defRewrites,
\* defCancels) while preserving any newer concurrent post-capture active
\* overlay mutations.
AbortCheckpoint ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "Captured"
    /\ LET inF == ckptSnap.pendingCut
           mergedCancels == Max2(inF.cancels, defCancels)
           mergedDeletes == inF.deletes \cup defDeletes
           mergedRewrites == [k \in Items |->
               IF defRewrites[k].present
               THEN defRewrites[k]
               ELSE IF inF.rewrites[k].present
                       /\ ~(\E d \in defDeletes : d[1] = k /\ d[2] = inF.rewrites[k].enqSeq)
                       /\ ~(inF.rewrites[k].enqSeq <= defCancels)
                    THEN inF.rewrites[k]
                    ELSE NoRewrite]
       IN /\ defDeletes' = mergedDeletes
          /\ defRewrites' = mergedRewrites
          /\ defCancels' = mergedCancels
          /\ ckptSnap' = EmptyCkptSnap
          /\ ckptStage' = "Idle"
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                         hot, inProg, coldCount, ptrExists,
                         ckpt, idxLive, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* Non-crash post-rename SyncDir failure ("Captured" -> "CutRetryPending"):
\* fs.Rename already swapped checkpoint.bin on disk (ckpt' = ckptSnap), so Go
\* MUST NOT call AbortCheckpointCut; inFlightCut stays pinned in CutRetryPending
\* until the next Checkpoint runs SyncDir + CommitCheckpointCut or crashes.
SyncDirFailed ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "Captured"
    /\ idxDur' = idxLive
    /\ ckpt' = [
           valid       |-> TRUE,
           seq         |-> ckptSnap.seq,
           hot         |-> ckptSnap.hot,
           inProg      |-> ckptSnap.inProg,
           coldCount   |-> ckptSnap.coldCount,
           ptrExists   |-> ckptSnap.ptrExists,
           scopeCancel |-> ckptSnap.scopeCancel,
           pendingCut  |-> ckptSnap.pendingCut
       ]
    /\ ckptStage' = "CutRetryPending"
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckptSnap, idxLive, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* SC-P0-1: Non-crash transient failure of CommitCheckpointCut after
\* checkpoint.bin has already been atomically written ("FileWritten").
\* Process stays alive; under the clean protocol, ckptSnap/inFlightCut stays
\* pinned in "CutRetryPending" so the next checkpoint retries CommitCutApply
\* before capturing a new cut.
CommitCheckpointCutFailed ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "FileWritten"
    /\ ckptStage' = "CutRetryPending"
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, idxLive, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* SC-P1-1 Step 3a: Apply ckpt.pendingCut to Pebble memtable (idxLive) and drop
\* inFlightCut, BEFORE trailing FlushIndex and Partition.checkpointSeq update.
CommitCutApply ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage \in {"FileWritten", "CutRetryPending"}
    /\ idxLive' = ApplyCut(idxLive, ckpt.pendingCut, ckpt.seq)
    /\ ckptSnap' = EmptyCkptSnap
    /\ ckptStage' = "CutApplied"
    /\ prevCut' =
          IF BugReapplyCommittedCut /\ ~prevCut.valid
             /\ (ckpt.pendingCut.deletes # {}
                 \/ ckpt.pendingCut.cancels > 0
                 \/ \E k \in Items : ckpt.pendingCut.rewrites[k].present)
          THEN [valid |-> TRUE, seq |-> ckpt.seq, cut |-> ckpt.pendingCut]
          ELSE prevCut
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, idxDur, crashesSoFar,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* SC-P1-1 Step 3b (happy path): Trailing FlushIndex succeeds and Phase 3
\* advances Partition.checkpointSeq (partCkptSeq) before returning to "Idle".
CommitCutFlushAndFinish ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "CutApplied"
    /\ idxDur' = idxLive
    /\ partCkptSeq' = Max2(partCkptSeq, ckpt.seq)
    /\ ckptStage' = "Idle"
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, idxLive, crashesSoFar, prevCut,
                   openStage, openLowMem, unlinkedSegs>>

\* SC-P1-1 Step 3b (transient trailing FlushIndex error):
\* Clean protocol still advances partCkptSeq because checkpoint.bin is already
\* durable and appliedCutSeq is already applied to idxLive (idxDur stays
\* unflushed until next FlushIndex or crash replay of ckpt.pendingCut).
\* Under BugFlushFailInvertsAppliedCutSeq, Partition returns error without
\* advancing partCkptSeq, leaving idxLive.appliedCutSeq > partCkptSeq!
CommitCutFlushFailed ==
    /\ ModelHardened
    /\ openStage = "None"
    /\ ckptStage = "CutApplied"
    /\ partCkptSeq' = IF BugFlushFailInvertsAppliedCutSeq
                      THEN partCkptSeq
                      ELSE Max2(partCkptSeq, ckpt.seq)
    /\ ckptStage' = "Idle"
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, idxLive, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, unlinkedSegs>>

\* Negative control: commit pendingCut to idxLive BEFORE checkpoint.bin rename!
PreCommitCutBeforeRename ==
    /\ BugCommitCutBeforeCkptRename
    /\ openStage = "None"
    /\ ckptStage = "Captured"
    /\ (ckptSnap.pendingCut.deletes # {}
        \/ ckptSnap.pendingCut.cancels > 0
        \/ \E k \in Items : ckptSnap.pendingCut.rewrites[k].present)
    /\ idxLive.appliedCutSeq < ckptSnap.seq
    /\ idxLive' = ApplyCut(idxLive, ckptSnap.pendingCut, ckptSnap.seq)
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* Negative control: re-apply an already-committed cut without checking
\* idxLive.appliedCutSeq >= cutSeq.
ReapplyCommittedCut ==
    /\ BugReapplyCommittedCut
    /\ openStage = "None"
    /\ prevCut.valid
    /\ idxLive.appliedCutSeq > prevCut.seq
    /\ idxLive' = ApplyCut(idxLive, prevCut.cut, prevCut.seq)
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* Out-of-band Pebble memtable flush (can happen at ANY time, including
\* mid-checkpoint and mid-replay!).
FlushIndex ==
    /\ openStage = "None"
    /\ idxDur # idxLive
    /\ idxDur' = idxLive
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, ckptStage, idxLive, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* GC sweeps one cold row covered by ALREADY-COMMITTED idxLive.scopeCancel
\* (never uncheckpointed defCancels!).
GCSweepCanceled(k, s) ==
    /\ openStage = "None"
    /\ idxLive.scopeCancel > 0
    /\ s <= idxLive.scopeCancel
    /\ idxLive.exact[k][s] > 0
    /\ idxLive' = DelColdRow(idxLive, k, idxLive.exact[k][s], s)
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* GC prunes obsolete 0x7C|0x02/0x03 scopeCancel once all rows <= scopeCancel
\* have been swept from BOTH idxLive and flushed idxDur and scopeCancel <= ckpt.seq
\* (enforced in Go by pruneObsoleteCancels checking flushedApplySeq >=
\* lastExactDeleteApplySeq under applyIndex in both DeferFlush=false and
\* DeferFlush=true modes).
GCPruneScopeCancel ==
    /\ openStage = "None"
    /\ idxLive.scopeCancel > 0
    /\ ckpt.valid
    /\ idxLive.scopeCancel <= ckpt.seq
    /\ \A k \in Items, s \in PosSeqs :
         ~(s <= idxLive.scopeCancel /\ (idxLive.exact[k][s] > 0 \/ idxDur.exact[k][s] > 0))
    /\ idxLive' = [idxLive EXCEPT !.scopeCancel = 0]
    /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                   hot, inProg, coldCount, ptrExists,
                   defDeletes, defRewrites, defCancels,
                   ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                   openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* Advance WAL reclaim floor. Safe bound is ckpt.seq + 1 (if ckpt.valid),
\* or partCkptSeq + 1 when ModelHardened tracks Partition.checkpointSeq.
AdvanceWALFloor ==
    /\ openStage = "None"
    /\ mode = "Normal"
    /\ LET maxAllowed == IF ModelHardened
                         THEN partCkptSeq + 1
                         ELSE IF ckpt.valid THEN ckpt.seq + 1 ELSE 1
       IN /\ walFloor < maxAllowed
          /\ walFloor' = maxAllowed
          /\ UNCHANGED <<wal, mode, appliedSeq, oracle,
                         hot, inProg, coldCount, ptrExists,
                         defDeletes, defRewrites, defCancels,
                         ckpt, ckptSnap, ckptStage, idxLive, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

-----------------------------------------------------------------------------
(* Crash and Open *)

\* Spill checkpoint hot/inProg items into coldstore when Arena.Alloc fails.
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

\* Deduplicate hot+cold overlap (BOTH hot queued items AND hot inProg leases
\* left in coldstore by an earlier low-memory restart or unmodified hot spill).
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
            IF \E <<k2, t2, s2>> \in delOrder : k2 = k /\ t2 = t /\ idx.order[k][t] <= s2
            THEN 0
            ELSE idx.order[k][t]]],
        !.exact = [k \in Items |-> [s \in PosSeqs |->
            IF <<k, s>> \in dupPairs THEN 0 ELSE idx.exact[k][s]]]]

\* Crash at any time (legacy/conformance single-step when ~ModelHardened)
\* and reopen from durable (ckpt, idxDur), optionally under low memory.
CrashAndOpen(lowMem) ==
    /\ ~ModelHardened
    /\ crashesSoFar < MaxCrashes
    /\ LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
           baseHot == IF ckpt.valid THEN ckpt.hot ELSE [k \in Items |-> NoHot]
           baseIP  == IF ckpt.valid THEN ckpt.inProg ELSE [k \in Items |-> NoInProg]

           \* 1. Purge all post-checkpoint Pebble rows (enqSeq > ckptSeq).
           idx1 == PurgeAboveSeq(idxDur, ckptSeq)

           \* 2. If ckpt.valid and appliedCutSeq < ckptSeq, atomically apply ckpt.pendingCut.
           idx2 == IF ckpt.valid /\ ~BugSkipPendingCutOnOpen
                      /\ (BugReapplyCommittedCut \/ idx1.appliedCutSeq < ckptSeq)
                   THEN ApplyCut(idx1, ckpt.pendingCut, ckptSeq)
                   ELSE idx1

           \* 3. If lowMem /\ ckpt.valid, spill all ckpt hot & hot-inProg items to idxLive.
           spillSet ==
               IF lowMem /\ ckpt.valid
               THEN { k \in Items : baseHot[k].present \/ (baseIP[k].present /\ ~baseIP[k].isCold) }
               ELSE {}
           idx3 == IF spillSet # {}
                   THEN RestoreSpillIdx(idx2, baseHot, baseIP, spillSet)
                   ELSE idx2

           restoredHot == [k \in Items |->
               IF k \in spillSet THEN NoHot ELSE baseHot[k]]
           restoredIP == [k \in Items |->
               IF ~baseIP[k].present THEN NoInProg
               ELSE IF k \in spillSet /\ ~baseIP[k].isCold
                    THEN [baseIP[k] EXCEPT !.isCold = TRUE]
                    ELSE baseIP[k]]

           \* 4. Deduplicate hot queued AND hot inProg overlaps against idxLive.
           idx4 == DedupHotColdOverlap(idx3, restoredHot, restoredIP)

           \* 5. Recompute exact coldCount from idx4 and restoredIP.
           liveColdRows == Cardinality(LiveOrderRows(idx4, idx4.scopeCancel))
           leasedColdCount == Cardinality({ k \in Items :
               restoredIP[k].present /\ restoredIP[k].isCold /\ restoredIP[k].enqSeq > idx4.scopeCancel })
           newColdCount == IF liveColdRows >= leasedColdCount
                           THEN liveColdRows - leasedColdCount
                           ELSE 0
           restoredPtr ==
               IF ckpt.valid THEN ckpt.ptrExists
               ELSE ~PtrIsEmpty(restoredHot, restoredIP, newColdCount)
       IN /\ crashesSoFar' = crashesSoFar + 1
          /\ appliedSeq' = ckptSeq
          /\ hot' = restoredHot
          /\ inProg' = restoredIP
          /\ coldCount' = newColdCount
          /\ ptrExists' = restoredPtr
          /\ defDeletes' = {}
          /\ defRewrites' = EmptyRewrites
          /\ defCancels' = 0
          /\ ckptSnap' = EmptyCkptSnap
          /\ ckptStage' = "Idle"
          /\ idxLive' = idx4
          /\ mode' = IF ckptSeq < Len(wal) THEN "Recovering" ELSE "Normal"
          /\ UNCHANGED <<wal, walFloor, oracle, ckpt, idxDur, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

\* SC-P0-2 Split Open Step 1: Crash at ANY time (including mid-checkpoint,
\* mid-replay, and mid-Open between OpenPurgeAboveSeq and OpenCommitAndFinish!)
\* and run coldstore.Open() / recoverFromIndex() against durable idxDur.
\* Under BugOpenRecyclesZeroLiveSeg, sealed segments with 0 Pebble refs are
\* erroneously unlinked when idxDur.appliedCutSeq == 0, destroying payloads
\* referenced solely by an uncommitted checkpoint.bin pendingCut.Rewrites!
CrashStartOpen(lowMem) ==
    /\ ModelHardened
    /\ crashesSoFar < MaxCrashes
    /\ LET hasHotInCkpt ==
               ckpt.valid /\ \E k \in Items :
                   ckpt.hot[k].present \/ (ckpt.inProg[k].present /\ ~ckpt.inProg[k].isCold)
           newlyUnlinked ==
               IF BugOpenRecyclesZeroLiveSeg /\ idxDur.appliedCutSeq = 0
               THEN PendingCutSegs(ckpt) \ PebbleDurSegs(idxDur)
               ELSE {}
       IN /\ (lowMem => hasHotInCkpt)
          /\ crashesSoFar' = crashesSoFar + 1
          /\ openStage' = "StoreOpened"
          /\ openLowMem' = (lowMem /\ hasHotInCkpt)
          /\ unlinkedSegs' = unlinkedSegs \cup newlyUnlinked
          /\ appliedSeq' = 0
          /\ partCkptSeq' = 0
          /\ hot' = [k \in Items |-> NoHot]
          /\ inProg' = [k \in Items |-> NoInProg]
          /\ coldCount' = 0
          /\ ptrExists' = FALSE
          /\ defDeletes' = {}
          /\ defRewrites' = EmptyRewrites
          /\ defCancels' = 0
          /\ ckptSnap' = EmptyCkptSnap
          /\ ckptStage' = "Idle"
          /\ idxLive' = idxDur
          /\ mode' = "Recovering"
          /\ UNCHANGED <<wal, walFloor, oracle, ckpt, idxDur, prevCut>>

\* SC-P0-2 Split Open Step 2: Partition.Open purges post-checkpoint Pebble rows
\* (> ckptSeq) and flushes Pebble durably (idxDur' = purged) BEFORE committing
\* ckpt.pendingCut — permitting a 2nd crash right between PurgeAboveSeq and
\* CommitCheckpointCut!
OpenPurgeAboveSeq ==
    /\ ModelHardened
    /\ openStage = "StoreOpened"
    /\ LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
           purged  == PurgeAboveSeq(idxLive, ckptSeq)
       IN /\ idxLive' = purged
          /\ idxDur' = purged
          /\ openStage' = "Purged"
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                         hot, inProg, coldCount, ptrExists,
                         defDeletes, defRewrites, defCancels,
                         ckpt, ckptSnap, ckptStage, crashesSoFar, prevCut,
                         openLowMem, partCkptSeq, unlinkedSegs>>

\* Split Open Step 3: Commit checkpoint.bin's pendingCut (if
\* appliedCutSeq < ckptSeq) and durably flush committed cut to idxDur
\* (matching RestoreFromCheckpoint -> CommitCheckpointCut), permitting a
\* crash right between OpenCommitCut and OpenRestoreSpill.
OpenCommitCut ==
    /\ ModelHardened
    /\ openStage = "Purged"
    /\ LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
           needCut == ckpt.valid /\ ~BugSkipPendingCutOnOpen
                      /\ (BugReapplyCommittedCut \/ idxLive.appliedCutSeq < ckptSeq)
           idx2 == IF needCut
                   THEN ApplyCut(idxLive, ckpt.pendingCut, ckptSeq)
                   ELSE idxLive
       IN /\ idxLive' = idx2
          /\ idxDur' = IF needCut THEN idx2 ELSE idxDur
          /\ openStage' = "CutCommitted"
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                         hot, inProg, coldCount, ptrExists,
                         defDeletes, defRewrites, defCancels,
                         ckpt, ckptSnap, ckptStage, crashesSoFar, prevCut,
                         openLowMem, partCkptSeq, unlinkedSegs>>

\* Split Open Step 4: Restore hot/inProg state from checkpoint.bin, spilling
\* to coldstore + flushing durably if openLowMem is active (matching
\* RestoreFromCheckpoint's Arena.Alloc spill loop + FlushAndSync +
\* FlushPendingSST + FlushIndex), permitting a crash right between
\* OpenRestoreSpill and OpenDedupAndFinish.
OpenRestoreSpill ==
    /\ ModelHardened
    /\ openStage = "CutCommitted"
    /\ LET baseHot == IF ckpt.valid THEN ckpt.hot ELSE [k \in Items |-> NoHot]
           baseIP  == IF ckpt.valid THEN ckpt.inProg ELSE [k \in Items |-> NoInProg]
           spillSet ==
               IF openLowMem /\ ckpt.valid
               THEN { k \in Items : baseHot[k].present \/ (baseIP[k].present /\ ~baseIP[k].isCold) }
               ELSE {}
           idx3 == IF spillSet # {}
                   THEN RestoreSpillIdx(idxLive, baseHot, baseIP, spillSet)
                   ELSE idxLive
           restoredHot == [k \in Items |->
               IF k \in spillSet THEN NoHot ELSE baseHot[k]]
           restoredIP == [k \in Items |->
               IF ~baseIP[k].present THEN NoInProg
               ELSE IF k \in spillSet /\ ~baseIP[k].isCold
                    THEN [baseIP[k] EXCEPT !.isCold = TRUE]
                    ELSE baseIP[k]]
       IN /\ hot' = restoredHot
          /\ inProg' = restoredIP
          /\ idxLive' = idx3
          /\ idxDur' = IF spillSet # {} THEN idx3 ELSE idxDur
          /\ openStage' = "Spilled"
          /\ UNCHANGED <<wal, walFloor, mode, appliedSeq, oracle,
                         coldCount, ptrExists,
                         defDeletes, defRewrites, defCancels,
                         ckpt, ckptSnap, ckptStage, crashesSoFar, prevCut,
                         openLowMem, partCkptSeq, unlinkedSegs>>

\* Split Open Step 5: Deduplicate hot+cold overlap (reconcileColdCountsLocked),
\* recompute exact coldCount, restore partCkptSeq, and finish Open().
\* Leaves idxDur unchanged so a crash immediately after OpenDedupAndFinish
\* (before FlushIndex) is also verified.
OpenDedupAndFinish ==
    /\ ModelHardened
    /\ openStage = "Spilled"
    /\ LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
           idx4 == DedupHotColdOverlap(idxLive, hot, inProg)
           liveColdRows == Cardinality(LiveOrderRows(idx4, idx4.scopeCancel))
           leasedColdCount == Cardinality({ k \in Items :
               inProg[k].present /\ inProg[k].isCold /\ inProg[k].enqSeq > idx4.scopeCancel })
           newColdCount == IF liveColdRows >= leasedColdCount
                           THEN liveColdRows - leasedColdCount
                           ELSE 0
           restoredPtr ==
               IF ckpt.valid THEN ckpt.ptrExists
               ELSE ~PtrIsEmpty(hot, inProg, newColdCount)
       IN /\ appliedSeq' = ckptSeq
          /\ partCkptSeq' = ckptSeq
          /\ coldCount' = newColdCount
          /\ ptrExists' = restoredPtr
          /\ idxLive' = idx4
          /\ openStage' = "None"
          /\ openLowMem' = FALSE
          /\ mode' = IF ckptSeq < Len(wal) THEN "Recovering" ELSE "Normal"
          /\ UNCHANGED <<wal, walFloor, oracle,
                         hot, inProg,
                         defDeletes, defRewrites, defCancels,
                         ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut, unlinkedSegs>>

-----------------------------------------------------------------------------
(* WAL Recovery Replay: Calls the EXACT SAME ApplyRecord as Normal Mode! *)

ReplayNextWAL ==
    /\ openStage = "None"
    /\ mode = "Recovering"
    /\ appliedSeq < Len(wal)
    /\ LET seq == appliedSeq + 1
           rec == wal[seq]
           nextMode == IF seq = Len(wal) THEN "Normal" ELSE "Recovering"
       IN /\ appliedSeq' = seq
          /\ mode' = nextMode
          /\ IF seq < walFloor
             THEN UNCHANGED <<hot, inProg, coldCount, ptrExists, idxLive, defDeletes, defRewrites, defCancels>>
             ELSE ApplyRecord(rec, seq)
          /\ UNCHANGED <<wal, walFloor, oracle, ckpt, ckptSnap, ckptStage, idxDur, crashesSoFar, prevCut,
                         openStage, openLowMem, partCkptSeq, unlinkedSegs>>

-----------------------------------------------------------------------------
(* Next-State Relation *)

Next ==
    \/ \E k \in Items, at \in DueTimes, rc \in BOOLEAN : Enqueue(k, at, rc)
    \/ \E k \in Items : Claim(k)
    \/ \E k \in Items, at \in DueTimes, tc \in BOOLEAN : Requeue(k, at, tc)
    \/ \E k \in Items, at \in DueTimes, tc \in BOOLEAN : Reschedule(k, at, tc)
    \/ \E k \in Items : Ack(k)
    \/ \E k \in Items : CancelItem(k)
    \/ CancelScope
    \/ \E k \in Items : SpillHotToCold(k)
    \/ BeginCheckpoint
    \/ AbortCheckpoint
    \/ SyncDirFailed
    \/ WriteCheckpointFile
    \/ CommitCheckpointCut
    \/ CommitCheckpointCutFailed
    \/ CommitCutApply
    \/ CommitCutFlushAndFinish
    \/ CommitCutFlushFailed
    \/ PreCommitCutBeforeRename
    \/ ReapplyCommittedCut
    \/ FlushIndex
    \/ \E k \in Items, s \in PosSeqs : GCSweepCanceled(k, s)
    \/ GCPruneScopeCancel
    \/ AdvanceWALFloor
    \/ \E lm \in BOOLEAN : CrashAndOpen(lm)
    \/ \E lm \in BOOLEAN : CrashStartOpen(lm)
    \/ OpenPurgeAboveSeq
    \/ OpenCommitCut
    \/ OpenRestoreSpill
    \/ OpenDedupAndFinish
    \/ ReplayNextWAL

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants *)

\* 1. Every live item in the logical oracle must exist in the replica with
\*    exact matching lease status, due time, and EnqueueSeq.
NoLostItems ==
    mode = "Normal" =>
        \A k \in Items :
            oracle[k].live =>
                IF oracle[k].leased
                THEN /\ inProg[k].present
                     /\ inProg[k].at = oracle[k].at
                     /\ inProg[k].enqSeq = oracle[k].enqSeq
                     /\ ~hot[k].present
                     /\ (inProg[k].isCold =>
                            /\ VisibleColdAtSet(k, oracle[k].at) = {oracle[k].enqSeq}
                            /\ VisibleColdExactAtSet(k, oracle[k].enqSeq) = {oracle[k].at})
                     /\ (~inProg[k].isCold =>
                            \A t \in DueTimes : VisibleColdAtSet(k, t) = {})
                ELSE /\ ~inProg[k].present
                     /\ LET inHot == hot[k].present /\ hot[k].at = oracle[k].at /\ hot[k].enqSeq = oracle[k].enqSeq
                            inCold == VisibleColdAtSet(k, oracle[k].at) = {oracle[k].enqSeq}
                                      /\ VisibleColdExactAtSet(k, oracle[k].enqSeq) = {oracle[k].at}
                        IN (inHot \/ inCold) /\ ~(inHot /\ inCold)

\* 2. No ghost items, no resurrected canceled/acked items, and NO DUPLICATE
\*    DELIVERY (an item can NEVER exist at two due times simultaneously, nor in
\*    both hot and cold tiers simultaneously, nor in two overlay layers at once!).
NoGhostOrDuplicateItems ==
    mode = "Normal" =>
        \A k \in Items :
            /\ (~oracle[k].live =>
                    /\ ~hot[k].present
                    /\ ~inProg[k].present
                    /\ \A t \in DueTimes : VisibleColdAtSet(k, t) = {})
            /\ (oracle[k].live =>
                    \A t \in DueTimes :
                        (t # oracle[k].at) => VisibleColdAtSet(k, t) = {})

\* 3. Exact 0x79 <-> 0x7B index symmetry for Pebble rows (including masked
\*    pre-cut rows so CommitCheckpointCut and GC can always find and delete them!).
ExactIndexSymmetry ==
    mode = "Normal" =>
        /\ \A k \in Items, t \in DueTimes :
            (idxLive.order[k][t] > 0) =>
                idxLive.exact[k][idxLive.order[k][t]] = t
        /\ \A k \in Items, s \in PosSeqs :
            (idxLive.exact[k][s] > 0 /\ s > EffectiveScopeCancel) =>
                idxLive.order[k][idxLive.exact[k][s]] = s

\* 4. ColdCount matches the exact count of live logically visible unleased cold rows.
ExactColdCount ==
    mode = "Normal" =>
        LET visibleCold == Cardinality(VisibleColdRows)
            leasedCold == Cardinality({ k \in Items :
                inProg[k].present /\ inProg[k].isCold /\ inProg[k].enqSeq > EffectiveScopeCancel })
        IN /\ visibleCold >= leasedCold
           /\ coldCount = visibleCold - leasedCold

\* 5. WAL reclaim floor never overtakes durable checkpoint.
WALFloorSafe ==
    walFloor <= (IF ckpt.valid THEN ckpt.seq + 1 ELSE 1)

\* 6. Checkpoint never advances ahead of WAL.
CheckpointMonotonic ==
    ckpt.valid => ckpt.seq <= Len(wal)

\* 7. Durable Pebble metadata (scopeCancel and appliedCutSeq) NEVER advances
\*    ahead of durable checkpoint.bin!
PreCkptDurableIntact ==
    LET ckptSeq == IF ckpt.valid THEN ckpt.seq ELSE 0
    IN /\ idxDur.scopeCancel <= ckptSeq
       /\ idxDur.appliedCutSeq <= ckptSeq
       /\ idxLive.scopeCancel <= ckptSeq
       /\ idxLive.appliedCutSeq <= ckptSeq

\* 8. No unlinked coldlog segment is ever referenced by Pebble, checkpoint.bin
\*    pendingCut.Rewrites, or active/in-flight Single-Cut overlays (SC-P0-2).
InvNoDanglingSegmentRef ==
    ModelHardened =>
        \A s \in unlinkedSegs :
            /\ ~\E k \in Items : idxLive.exact[k][s] > 0
            /\ ~\E k \in Items : idxDur.exact[k][s] > 0
            /\ ~(ckpt.valid /\ \E k \in Items :
                   ckpt.pendingCut.rewrites[k].present
                   /\ ckpt.pendingCut.rewrites[k].enqSeq = s)
            /\ ~\E k \in Items :
                   defRewrites[k].present /\ defRewrites[k].enqSeq = s
            /\ ~\E k \in Items :
                   InFlightCut.rewrites[k].present /\ InFlightCut.rewrites[k].enqSeq = s

\* 9. Once Checkpoint returns to Idle (and Open is complete), Pebble's
\*    0x7C|0x08 appliedCutSeq never exceeds Partition.checkpointSeq (SC-P1-1).
AppliedCutNeverExceedsPartCkptSeq ==
    (ModelHardened /\ openStage = "None" /\ ckptStage = "Idle") =>
        idxLive.appliedCutSeq <= partCkptSeq

Safety ==
    /\ NoLostItems
    /\ NoGhostOrDuplicateItems
    /\ ExactIndexSymmetry
    /\ ExactColdCount
    /\ WALFloorSafe
    /\ CheckpointMonotonic
    /\ PreCkptDurableIntact
    /\ InvNoDanglingSegmentRef
    /\ AppliedCutNeverExceedsPartCkptSeq

=============================================================================
