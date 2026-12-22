------------------------- MODULE QueueGroupWALFloor -------------------------
(*
 * Multi-partition QueueGroup WAL floor, per-partition qgroup_ckpt.bin sidecar,
 * Pebble flush ordering, coldlog fsync durability, partition lifecycle states,
 * ApplyIncomplete latching, concurrent apply/freeze/reclaim interleaving with
 * checkpointAllPartitions, split durable reopen steps, and ENOSPC / double-crash
 * power-loss reopen safety.
 *
 * Models 1 QueueGroup shard hosting 2 partitions (Partitions = {p1, p2}) sharing:
 *   - one Pebble DB (pebbleMemLSN vs pebbleDurableLSN, per-partition durable state,
 *     and unflushedControlLSN)
 *   - one group WAL (walTip, walMinLSN, walCkptFloor, walCkptSet)
 *   - per-partition queue_v2_checkpoint.bin (qv2CkptSeq[p]),
 *     coldlog fsync watermark (coldLogFsynced[p]), and
 *     qgroup_ckpt.bin sidecar (sidecarLSN[p]).
 *
 * Partition states modeled:
 *   "Active", "Staging", "Frozen", "Reclaimed",
 *   "UnappliedFreeze", "UnappliedReclaim", "ApplyIncomplete".
 *
 * Concurrent operations (WriteActive, FailApplyIncomplete, StageFreeze,
 * ApplyFreeze, StageReclaim, ApplyReclaim) are NOT gated on ckptPhase = "idle":
 * they freely interleave with every step of checkpointAllPartitions, matching
 * Go's unlocked snapshot of appliedGroupLSN, unflushedControlLSN, and durable
 * HideAndScheduleReclaimWithMeta ordering in queue_group_control.go.
 *
 * Recovery is split into separate durable I/O boundaries:
 *   Crash -> ReopenFlush -> ReopenRaiseSidecar(p)* / ReopenSidecarENOSPC(p)
 *         -> ReopenPublishInitialFloor
 * permitting partial-reopen ENOSPC, double crashes, and InitialFloor(k, 0) = k+1.
 *
 * Key invariants:
 *   - SidecarNeverAheadOfPebbleOrColdLog
 *   - WALFloorCoveredByAllActiveSidecars
 *   - StagedOrReclaimedNeverWedgesFloor
 *   - OpenFailsClosedOnSidecarENOSPC
 *   - ApplyIncompleteBlocksCheckpoint
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Partitions,   \* e.g. {p1, p2}
    MaxLSN,       \* bound on group WAL LSNs
    MaxCrashes,   \* bound on power-loss crashes
    Bugs          \* set of injected bug flags for negative-control configs

ASSUME
    /\ IsFiniteSet(Partitions) /\ Cardinality(Partitions) >= 2
    /\ MaxLSN \in Nat \ {0}
    /\ MaxCrashes \in Nat
    /\ Bugs \subseteq {
           "SidecarBeforePebbleFlush",
           "SkipIdlePartitionRaiseCkptMeta",
           "StagedPartitionPinsWALFloor",
           "UnsyncedColdLogAdvancesFloor",
           "CheckpointClearsApplyIncomplete",
           "OpenIgnoresSidecarENOSPC"
       }

PartStates == {
    "Active", "Staging", "Frozen", "Reclaimed",
    "UnappliedFreeze", "UnappliedReclaim", "ApplyIncomplete"
}

DurableStates == {"Active", "Staging", "Frozen", "Reclaimed"}

CkptPhases == {"idle", "qv2", "pebble_flushed"}

OpenStates == {"open", "crashed", "reopening", "failed_closed"}

VARIABLES
    \* Shared group WAL & Pebble state
    walTip,              \* highest GroupLSN appended to group WAL
    walMinLSN,           \* lowest GroupLSN still retained in group WAL
    walCkptFloor,        \* durable wal.ckpt floor (next LSN needed on recovery)
    walCkptSet,          \* TRUE once wal.ckpt has an entry > 0 (FALSE => wal.Checkpoint == 0)
    pebbleMemLSN,        \* highest GroupLSN applied in Pebble memtable
    pebbleDurableLSN,    \* highest GroupLSN flushed to Pebble SSTs
    unflushedControlLSN, \* lowest applied control op LSN not yet flushed to Pebble (0 if none)

    \* Per-partition state
    pState,              \* current lifecycle state of each partition
    durableState,        \* durable Pebble metadata state of each partition
    partAppliedSeq,      \* in-memory applied PartitionSeq
    partAppliedLSN,      \* highest GroupLSN of a data mutation applied to p
    pebblePartSeq,       \* durable Pebble AppliedPartitionSeq
    qv2CkptSeq,          \* durable queue_v2_checkpoint.bin PartitionSeq
    coldLogSeq,          \* highest PartitionSeq written to coldlog (maybe unfsynced)
    coldLogFsynced,      \* highest PartitionSeq durably fsynced in coldlog
    sidecarLSN,          \* durable qgroup_ckpt.bin GroupLSN on disk
    pendingCtrlLSN,      \* GroupLSN of unapplied freeze/reclaim control op (0 if none)
    failApplyLSN,        \* GroupLSN where ApplyIncomplete latched (0 if not ApplyIncomplete)

    \* Multi-step checkpoint state
    ckptPhase,           \* "idle" | "qv2" | "pebble_flushed"
    ckptTargetLSN,       \* appliedGroupLSN snapshotted at checkpoint start
    ckptCoveredLSN,      \* computed covered LSN to write to sidecars & wal.ckpt
    ckptPartDone,        \* Active partitions whose qv2.Checkpoint ran in this pass
    sidecarDone,         \* partitions whose qgroup_ckpt.bin was written in this pass

    \* Split reopen & fault/safety observability state
    openState,                   \* "open" | "crashed" | "reopening" | "failed_closed"
    reopenFloorLSN,              \* floorLSN computed during reopenAllPartitionsFromDB
    reopenSidecarDone,           \* partitions whose sidecar was raised during current reopen
    sidecarENOSPC,               \* TRUE if ENOSPC occurred writing qgroup_ckpt.bin
    crashes,                     \* power-loss count so far
    reopenGapDetected,           \* TRUE if reopen found an active/frozen sidecar behind walMinLSN
    floorWedgedByNonActive,      \* TRUE if a Staging/Reclaimed partition wedged wal.ckpt floor
    ckptClearedApplyIncomplete,  \* TRUE if checkpoint cleared ApplyIncomplete
    ckptAdvancedWhileIncomplete, \* TRUE if checkpoint advanced wal.ckpt while ApplyIncomplete
    openIgnoredENOSPC            \* TRUE if reopen stayed open after sidecar ENOSPC

vars == <<
    walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN, pebbleDurableLSN,
    unflushedControlLSN, pState, durableState, partAppliedSeq, partAppliedLSN,
    pebblePartSeq, qv2CkptSeq, coldLogSeq, coldLogFsynced, sidecarLSN,
    pendingCtrlLSN, failApplyLSN, ckptPhase, ckptTargetLSN, ckptCoveredLSN,
    ckptPartDone, sidecarDone, openState, reopenFloorLSN, reopenSidecarDone,
    sidecarENOSPC, crashes, reopenGapDetected, floorWedgedByNonActive,
    ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete, openIgnoredENOSPC
>>

Max(a, b) == IF a >= b THEN a ELSE b
Min(a, b) == IF a <= b THEN a ELSE b
MinNZ(a, b) == IF a = 0 THEN b ELSE IF b = 0 THEN a ELSE Min(a, b)

Bug(name) == name \in Bugs

\* Partitions that must have qgroup_ckpt.bin raised before wal.ckpt advances:
\* any partition whose durable or current state is Active or Frozen (including
\* UnappliedFreeze / UnappliedReclaim whose durable Pebble state is still
\* Active or Frozen, since covered <= pendingCtrlLSN - 1 precedes the ctrl op).
NeedsSidecarCoverage(p) ==
    \/ pState[p] \in {"Active", "Frozen"}
    \/ durableState[p] \in {"Active", "Frozen"}

\* Minimum pending unapplied control op LSN across all partitions, or fallback.
MinPendingCtrlLSN(fallback) ==
    LET pending == {pendingCtrlLSN[p] : p \in {q \in Partitions : pendingCtrlLSN[q] > 0}}
    IN IF pending = {} THEN fallback
       ELSE CHOOSE x \in pending : \A y \in pending : x <= y

\* Expected covered LSN after Pebble flush clears unflushedControlLSN:
\* bounded by ckptTargetLSN and pending unapplied control ops
\* (Staging and Reclaimed partitions must NEVER pin or wedge the floor).
ExpectedCoveredLSN(targetLSN) ==
    LET ctrlFloor == MinPendingCtrlLSN(targetLSN + 1)
    IN Min(targetLSN, ctrlFloor - 1)

\* EffectiveGroupLSN computed by reopenAllPartitionsFromDB: starts from durable
\* Pebble GroupLSN and clamps down to sidecarLSN[p] for any active/frozen
\* partition where queue_v2_checkpoint.bin lags durable Pebble AppliedPartitionSeq.
EffectiveGroupLSN ==
    LET clamped == {sidecarLSN[p] : p \in {q \in Partitions :
                        durableState[q] \in {"Active", "Frozen"} /\ qv2CkptSeq[q] < pebblePartSeq[q]}}
    IN IF clamped = {} THEN pebbleDurableLSN
       ELSE Min(pebbleDurableLSN, CHOOSE x \in clamped : \A y \in clamped : x <= y)

\* Initial WAL floor published by shard.Recover when wal.Checkpoint(groupID) == 0:
\* InitialFloor(k, 0) = k + 1.
InitialFloor(k, hasCkpt) ==
    IF hasCkpt THEN walCkptFloor ELSE k + 1

TypeOK ==
    /\ walTip \in 0..MaxLSN
    /\ walMinLSN \in 1..(MaxLSN + 1)
    /\ walCkptFloor \in 1..(MaxLSN + 1)
    /\ walCkptSet \in BOOLEAN
    /\ pebbleMemLSN \in 0..MaxLSN
    /\ pebbleDurableLSN \in 0..MaxLSN
    /\ unflushedControlLSN \in 0..MaxLSN
    /\ pState \in [Partitions -> PartStates]
    /\ durableState \in [Partitions -> DurableStates]
    /\ partAppliedSeq \in [Partitions -> 0..MaxLSN]
    /\ partAppliedLSN \in [Partitions -> 0..MaxLSN]
    /\ pebblePartSeq \in [Partitions -> 0..MaxLSN]
    /\ qv2CkptSeq \in [Partitions -> 0..MaxLSN]
    /\ coldLogSeq \in [Partitions -> 0..MaxLSN]
    /\ coldLogFsynced \in [Partitions -> 0..MaxLSN]
    /\ sidecarLSN \in [Partitions -> 0..MaxLSN]
    /\ pendingCtrlLSN \in [Partitions -> 0..MaxLSN]
    /\ failApplyLSN \in [Partitions -> 0..MaxLSN]
    /\ ckptPhase \in CkptPhases
    /\ ckptTargetLSN \in 0..MaxLSN
    /\ ckptCoveredLSN \in 0..MaxLSN
    /\ ckptPartDone \subseteq Partitions
    /\ sidecarDone \subseteq Partitions
    /\ openState \in OpenStates
    /\ reopenFloorLSN \in 0..MaxLSN
    /\ reopenSidecarDone \subseteq Partitions
    /\ sidecarENOSPC \in BOOLEAN
    /\ crashes \in 0..MaxCrashes
    /\ reopenGapDetected \in BOOLEAN
    /\ floorWedgedByNonActive \in BOOLEAN
    /\ ckptClearedApplyIncomplete \in BOOLEAN
    /\ ckptAdvancedWhileIncomplete \in BOOLEAN
    /\ openIgnoredENOSPC \in BOOLEAN

\* Initial state: one partition is always Active; the other may start Active
\* (exercising idle-partition raiseCkptMeta & freeze/reclaim) or Staging
\* (exercising non-wedging Staging partitions from the start).
Init ==
    \E initSt \in [Partitions -> {"Active", "Staging"}] :
        /\ \E p \in Partitions : initSt[p] = "Active"
        /\ walTip = 0
        /\ walMinLSN = 1
        /\ walCkptFloor = 1
        /\ walCkptSet = FALSE
        /\ pebbleMemLSN = 0
        /\ pebbleDurableLSN = 0
        /\ unflushedControlLSN = 0
        /\ pState = initSt
        /\ durableState = initSt
        /\ partAppliedSeq = [p \in Partitions |-> 0]
        /\ partAppliedLSN = [p \in Partitions |-> 0]
        /\ pebblePartSeq = [p \in Partitions |-> 0]
        /\ qv2CkptSeq = [p \in Partitions |-> 0]
        /\ coldLogSeq = [p \in Partitions |-> 0]
        /\ coldLogFsynced = [p \in Partitions |-> 0]
        /\ sidecarLSN = [p \in Partitions |-> 0]
        /\ pendingCtrlLSN = [p \in Partitions |-> 0]
        /\ failApplyLSN = [p \in Partitions |-> 0]
        /\ ckptPhase = "idle"
        /\ ckptTargetLSN = 0
        /\ ckptCoveredLSN = 0
        /\ ckptPartDone = {}
        /\ sidecarDone = {}
        /\ openState = "open"
        /\ reopenFloorLSN = 0
        /\ reopenSidecarDone = {}
        /\ sidecarENOSPC = FALSE
        /\ crashes = 0
        /\ reopenGapDetected = FALSE
        /\ floorWedgedByNonActive = FALSE
        /\ ckptClearedApplyIncomplete = FALSE
        /\ ckptAdvancedWhileIncomplete = FALSE
        /\ openIgnoredENOSPC = FALSE

-----------------------------------------------------------------------------
\* Partition data mutations, coldlog fsync, and ApplyIncomplete latching
\* (All interleave freely with checkpointAllPartitions — no phantom ckptPhase="idle" guard.)

\* An Active partition applies a WAL mutation into Pebble memtable and
\* coldlog (not yet fsynced or flushed to SST).
WriteActive(p) ==
    /\ openState = "open"
    /\ pState[p] = "Active"
    /\ walTip < MaxLSN
    /\ LET nextLSN == walTip + 1
           nextSeq == partAppliedSeq[p] + 1
       IN
        /\ walTip' = nextLSN
        /\ pebbleMemLSN' = nextLSN
        /\ partAppliedSeq' = [partAppliedSeq EXCEPT ![p] = nextSeq]
        /\ partAppliedLSN' = [partAppliedLSN EXCEPT ![p] = nextLSN]
        /\ coldLogSeq' = [coldLogSeq EXCEPT ![p] = nextSeq]
    /\ UNCHANGED <<walMinLSN, walCkptFloor, walCkptSet, pebbleDurableLSN,
                   unflushedControlLSN, pState, durableState, pebblePartSeq,
                   qv2CkptSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, ckptPhase, ckptTargetLSN, ckptCoveredLSN,
                   ckptPartDone, sidecarDone, openState, reopenFloorLSN,
                   reopenSidecarDone, sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Fsync buffered coldlog writes for partition p.
FsyncColdLog(p) ==
    /\ openState = "open"
    /\ pState[p] \in {"Active", "Frozen"}
    /\ coldLogFsynced[p] < coldLogSeq[p]
    /\ coldLogFsynced' = [coldLogFsynced EXCEPT ![p] = coldLogSeq[p]]
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, sidecarLSN, pendingCtrlLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* A WAL record lands for Active partition p, but applying it fails partway
\* (e.g., coldlog ENOSPC during ReplacePayload/spill), latching ApplyIncomplete.
\* Checkpoint must fail closed on p and never advance wal.ckpt past failApplyLSN[p].
FailApplyIncomplete(p) ==
    /\ openState = "open"
    /\ pState[p] = "Active"
    /\ walTip < MaxLSN
    /\ LET nextLSN == walTip + 1
       IN
        /\ walTip' = nextLSN
        /\ pState' = [pState EXCEPT ![p] = "ApplyIncomplete"]
        /\ failApplyLSN' = [failApplyLSN EXCEPT ![p] = nextLSN]
    /\ UNCHANGED <<walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

-----------------------------------------------------------------------------
\* Partition lifecycle control operations (Freeze, Reclaim, Staging)
\* (All interleave freely with checkpointAllPartitions.)

\* Stage a Freeze control op in the WAL (DeferEngineApply: not yet applied).
\* FreezePartition checkpoints qv2 and fsyncs coldlog before freezing.
StageFreeze(p) ==
    /\ openState = "open"
    /\ pState[p] = "Active"
    /\ walTip < MaxLSN
    /\ LET nextLSN == walTip + 1
       IN
        /\ walTip' = nextLSN
        /\ coldLogFsynced' = [coldLogFsynced EXCEPT ![p] = coldLogSeq[p]]
        /\ qv2CkptSeq' = [qv2CkptSeq EXCEPT ![p] = partAppliedSeq[p]]
        /\ pState' = [pState EXCEPT ![p] = "UnappliedFreeze"]
        /\ pendingCtrlLSN' = [pendingCtrlLSN EXCEPT ![p] = nextLSN]
    /\ UNCHANGED <<walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, coldLogSeq,
                   sidecarLSN, failApplyLSN, ckptPhase, ckptTargetLSN,
                   ckptCoveredLSN, ckptPartDone, sidecarDone, openState,
                   reopenFloorLSN, reopenSidecarDone, sidecarENOSPC, crashes,
                   reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Deferred applier applies the committed Freeze control op to Pebble memtable
\* and records noteUnflushedControlLSN(lsn) until flushDBContext clears it.
ApplyFreeze(p) ==
    /\ openState = "open"
    /\ pState[p] = "UnappliedFreeze"
    /\ pebbleMemLSN' = Max(pebbleMemLSN, pendingCtrlLSN[p])
    /\ unflushedControlLSN' = MinNZ(unflushedControlLSN, pendingCtrlLSN[p])
    /\ pState' = [pState EXCEPT ![p] = "Frozen"]
    /\ pendingCtrlLSN' = [pendingCtrlLSN EXCEPT ![p] = 0]
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleDurableLSN,
                   durableState, partAppliedSeq, partAppliedLSN, pebblePartSeq,
                   qv2CkptSeq, coldLogSeq, coldLogFsynced, sidecarLSN,
                   failApplyLSN, ckptPhase, ckptTargetLSN, ckptCoveredLSN,
                   ckptPartDone, sidecarDone, openState, reopenFloorLSN,
                   reopenSidecarDone, sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Stage a Reclaim control op in the WAL for a Frozen or Staging partition.
StageReclaim(p) ==
    /\ openState = "open"
    /\ pState[p] \in {"Frozen", "Staging"}
    /\ walTip < MaxLSN
    /\ LET nextLSN == walTip + 1
       IN
        /\ walTip' = nextLSN
        /\ pState' = [pState EXCEPT ![p] = "UnappliedReclaim"]
        /\ pendingCtrlLSN' = [pendingCtrlLSN EXCEPT ![p] = nextLSN]
    /\ UNCHANGED <<walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Deferred applier applies the committed Reclaim control op.
\* Matches queue_group_control.go: HideAndScheduleReclaimWithMeta durably
\* persists StateDeleted (durableState'[p] = "Reclaimed") BEFORE p is detached
\* from g.partitions and marked retired, while also calling noteUnflushedControlLSN.
ApplyReclaim(p) ==
    /\ openState = "open"
    /\ pState[p] = "UnappliedReclaim"
    /\ pebbleMemLSN' = Max(pebbleMemLSN, pendingCtrlLSN[p])
    /\ unflushedControlLSN' = MinNZ(unflushedControlLSN, pendingCtrlLSN[p])
    /\ pState' = [pState EXCEPT ![p] = "Reclaimed"]
    /\ durableState' = [durableState EXCEPT ![p] = "Reclaimed"]
    /\ pendingCtrlLSN' = [pendingCtrlLSN EXCEPT ![p] = 0]
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleDurableLSN,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

-----------------------------------------------------------------------------
\* Multi-step Checkpoint pipeline (checkpointAllPartitions)

\* Step 1: Begin checkpoint pass at snapshot lsn = g.appliedGroupLSN.Load().
\* Must fail closed if any partition has latched ApplyIncomplete.
CkptStart ==
    /\ openState = "open"
    /\ ckptPhase = "idle"
    /\ pebbleMemLSN >= walCkptFloor
    /\ LET hasIncomplete == \E p \in Partitions : pState[p] = "ApplyIncomplete"
       IN
        /\ (~hasIncomplete \/ Bug("CheckpointClearsApplyIncomplete"))
        /\ IF hasIncomplete THEN
               /\ pState' = [p \in Partitions |->
                               IF pState[p] = "ApplyIncomplete" THEN "Active" ELSE pState[p]]
               /\ failApplyLSN' = [p \in Partitions |-> 0]
               /\ ckptClearedApplyIncomplete' = TRUE
               /\ ckptAdvancedWhileIncomplete' = ckptAdvancedWhileIncomplete
           ELSE
               /\ pState' = pState
               /\ failApplyLSN' = failApplyLSN
               /\ ckptClearedApplyIncomplete' = ckptClearedApplyIncomplete
               /\ ckptAdvancedWhileIncomplete' = ckptAdvancedWhileIncomplete
    /\ ckptPhase' = "qv2"
    /\ ckptTargetLSN' = pebbleMemLSN
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   openState, reopenFloorLSN, reopenSidecarDone, sidecarENOSPC,
                   crashes, reopenGapDetected, floorWedgedByNonActive,
                   openIgnoredENOSPC>>

\* Step 2: Run p.qv2.Checkpoint(ctx) for each Active partition.
\* Clean implementation fsyncs coldlog before writing queue_v2_checkpoint.bin.
CkptPartQV2(p) ==
    /\ openState = "open"
    /\ ckptPhase = "qv2"
    /\ pState[p] = "Active"
    /\ p \notin ckptPartDone
    /\ IF Bug("UnsyncedColdLogAdvancesFloor") THEN
           \* Bug: advances qv2CkptSeq without ensuring coldlog is fsynced!
           /\ qv2CkptSeq' = [qv2CkptSeq EXCEPT ![p] = partAppliedSeq[p]]
           /\ UNCHANGED coldLogFsynced
       ELSE
           /\ coldLogFsynced' = [coldLogFsynced EXCEPT ![p] = coldLogSeq[p]]
           /\ qv2CkptSeq' = [qv2CkptSeq EXCEPT ![p] = partAppliedSeq[p]]
    /\ ckptPartDone' = ckptPartDone \union {p}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, coldLogSeq,
                   sidecarLSN, pendingCtrlLSN, failApplyLSN, ckptPhase,
                   ckptTargetLSN, ckptCoveredLSN, sidecarDone, openState,
                   reopenFloorLSN, reopenSidecarDone, sidecarENOSPC, crashes,
                   reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Non-crash abort during p.qv2.Checkpoint(ctx) (e.g. ErrApplyIncomplete,
\* transient I/O error, or context cancellation): returns cleanly to idle
\* without advancing Pebble durable LSN, sidecars, or wal.ckpt.
CkptPartQV2Abort(p) ==
    /\ openState = "open"
    /\ ckptPhase = "qv2"
    /\ pState[p] \in {"Active", "ApplyIncomplete"}
    /\ p \notin ckptPartDone
    /\ ckptPhase' = "idle"
    /\ ckptTargetLSN' = 0
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Step 3: Flush Pebble DB (flushDBContext) so SSTs and partition metadata
\* are durable BEFORE any qgroup_ckpt.bin sidecar is written, and clear
\* unflushedControlLSN through flushedLSN (= pebbleMemLSN).
CkptFlushPebble ==
    /\ openState = "open"
    /\ ckptPhase = "qv2"
    /\ \A p \in Partitions : pState[p] \in {"Active", "ApplyIncomplete"} => p \in ckptPartDone
    /\ pebbleDurableLSN' = Max(pebbleDurableLSN, pebbleMemLSN)
    /\ unflushedControlLSN' = 0
    /\ pebblePartSeq' = [p \in Partitions |->
                           IF pState[p] \in {"Active", "Frozen", "UnappliedFreeze", "UnappliedReclaim", "ApplyIncomplete"}
                           THEN Max(pebblePartSeq[p], partAppliedSeq[p])
                           ELSE pebblePartSeq[p]]
    /\ durableState' = [p \in Partitions |->
                          IF pState[p] \in DurableStates
                          THEN pState[p]
                          ELSE durableState[p]]
    /\ LET expected == ExpectedCoveredLSN(ckptTargetLSN)
           wedged   == Bug("StagedPartitionPinsWALFloor") /\ (\E q \in Partitions : pState[q] = "Staging")
           actual   == IF wedged THEN 0 ELSE expected
       IN
        /\ ckptCoveredLSN' = actual
        /\ floorWedgedByNonActive' = (floorWedgedByNonActive \/ (actual < expected))
    /\ ckptPhase' = "pebble_flushed"
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pState, partAppliedSeq, partAppliedLSN, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, ckptTargetLSN, ckptPartDone, sidecarDone,
                   openState, reopenFloorLSN, reopenSidecarDone, sidecarENOSPC,
                   crashes, reopenGapDetected, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Non-crash abort during flushDBContext (e.g. ENOSPC / context deadline):
\* returns cleanly to idle without advancing pebbleDurableLSN or wal.ckpt.
CkptFlushPebbleAbort ==
    /\ openState = "open"
    /\ ckptPhase = "qv2"
    /\ \A p \in Partitions : pState[p] \in {"Active", "ApplyIncomplete"} => p \in ckptPartDone
    /\ ckptPhase' = "idle"
    /\ ckptTargetLSN' = 0
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, openState, reopenFloorLSN, reopenSidecarDone,
                   sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Step 4: Write / raise qgroup_ckpt.bin sidecar for partition p.
\* Clean implementation only writes sidecars in ckptPhase = "pebble_flushed".
\* BugSidecarBeforePebbleFlush allows writing sidecar in "qv2" before flush!
CkptWriteSidecar(p) ==
    /\ openState = "open"
    /\ NeedsSidecarCoverage(p)
    /\ p \notin sidecarDone
    /\ \/ ckptPhase = "pebble_flushed"
       \/ /\ Bug("SidecarBeforePebbleFlush")
          /\ ckptPhase = "qv2"
          /\ (pState[p] = "Active" => p \in ckptPartDone)
    /\ LET cov == IF ckptPhase = "pebble_flushed"
                  THEN ckptCoveredLSN
                  ELSE ExpectedCoveredLSN(ckptTargetLSN)
       IN sidecarLSN' = [sidecarLSN EXCEPT ![p] = Max(@, cov)]
    /\ sidecarDone' = sidecarDone \union {p}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, pendingCtrlLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   openState, reopenFloorLSN, reopenSidecarDone, sidecarENOSPC,
                   crashes, reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Fault: ENOSPC while writing qgroup_ckpt.bin during checkpoint.
\* Checkpoint aborts cleanly without advancing wal.ckpt floor.
CkptSidecarENOSPC(p) ==
    /\ openState = "open"
    /\ ckptPhase = "pebble_flushed"
    /\ NeedsSidecarCoverage(p)
    /\ p \notin sidecarDone
    /\ sidecarENOSPC' = TRUE
    /\ ckptPhase' = "idle"
    /\ ckptTargetLSN' = 0
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, openState, reopenFloorLSN, reopenSidecarDone,
                   crashes, reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Step 5: Publish covered LSN to wal.ckpt (walCkptFloor = covered + 1).
\* Clean implementation requires EVERY partition needing coverage (including
\* idle Active partitions and Frozen partitions via raiseCkptMeta) to have its
\* qgroup_ckpt.bin written first.
\* BugSkipIdlePartitionRaiseCkptMeta only waits for Active partitions that
\* received writes (partAppliedLSN[p] > 0), skipping idle/frozen partitions.
CkptPublishWALFloor ==
    /\ openState = "open"
    /\ ckptPhase = "pebble_flushed"
    /\ IF Bug("SkipIdlePartitionRaiseCkptMeta") THEN
           \A p \in Partitions :
               (pState[p] = "Active" /\ partAppliedLSN[p] > 0) => p \in sidecarDone
       ELSE
           \A p \in Partitions :
               NeedsSidecarCoverage(p) => p \in sidecarDone
    /\ LET newFloor == Max(walCkptFloor, ckptCoveredLSN + 1)
           pastFail == \E p \in Partitions :
                           pState[p] = "ApplyIncomplete" /\ newFloor > failApplyLSN[p]
       IN
        /\ walCkptFloor' = newFloor
        /\ walCkptSet' = TRUE
        /\ ckptAdvancedWhileIncomplete' = (ckptAdvancedWhileIncomplete \/ pastFail)
    /\ ckptPhase' = "idle"
    /\ ckptTargetLSN' = 0
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ sidecarENOSPC' = FALSE
    /\ UNCHANGED <<walTip, walMinLSN, pebbleMemLSN, pebbleDurableLSN,
                   unflushedControlLSN, pState, durableState, partAppliedSeq,
                   partAppliedLSN, pebblePartSeq, qv2CkptSeq, coldLogSeq,
                   coldLogFsynced, sidecarLSN, pendingCtrlLSN, failApplyLSN,
                   openState, reopenFloorLSN, reopenSidecarDone, crashes,
                   reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, openIgnoredENOSPC>>

-----------------------------------------------------------------------------
\* WAL reclaim and split power-loss crash / durable reopen pipeline

\* WAL reclaimer deletes segments strictly below durable walCkptFloor.
WALReclaim ==
    /\ walMinLSN < walCkptFloor
    /\ walMinLSN' = walCkptFloor
    /\ UNCHANGED <<walTip, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, ckptPhase, ckptTargetLSN, ckptCoveredLSN,
                   ckptPartDone, sidecarDone, openState, reopenFloorLSN,
                   reopenSidecarDone, sidecarENOSPC, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

\* Step R1: Abrupt power loss! Can fire while open, mid-reopen (double crash),
\* or failed_closed. Volatile memtable, unfsynced coldlog, pending control ops,
\* unflushedControlLSN, and in-flight checkpoint/reopen progress are lost;
\* durable Pebble SSTs, qv2_checkpoint.bin, fsynced coldlog, qgroup_ckpt.bin
\* sidecars, and WAL segments >= walMinLSN survive.
Crash ==
    /\ openState # "crashed"
    /\ crashes < MaxCrashes
    /\ crashes' = crashes + 1
    /\ LET effLSN == EffectiveGroupLSN
       IN
        /\ pebbleMemLSN' = effLSN
        /\ partAppliedLSN' = [p \in Partitions |-> Min(partAppliedLSN[p], effLSN)]
    /\ pState' = durableState
    /\ partAppliedSeq' = [p \in Partitions |-> Min(pebblePartSeq[p], qv2CkptSeq[p])]
    /\ coldLogSeq' = coldLogFsynced
    /\ pendingCtrlLSN' = [p \in Partitions |-> 0]
    /\ unflushedControlLSN' = 0
    /\ failApplyLSN' = [p \in Partitions |-> 0]
    /\ ckptPhase' = "idle"
    /\ ckptTargetLSN' = 0
    /\ ckptCoveredLSN' = 0
    /\ ckptPartDone' = {}
    /\ sidecarDone' = {}
    /\ openState' = "crashed"
    /\ reopenFloorLSN' = 0
    /\ reopenSidecarDone' = {}
    /\ sidecarENOSPC' = FALSE
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleDurableLSN,
                   durableState, pebblePartSeq, qv2CkptSeq, coldLogFsynced,
                   sidecarLSN, reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Step R2: Begin OpenQueueGroup / reopenAllPartitionsFromDB: check durable
\* sidecars & EffectiveGroupLSN against walMinLSN, flush Pebble when wal.ckpt==0,
\* and compute reopenFloorLSN for raiseCkptMeta.
ReopenFlush ==
    /\ openState \in {"crashed", "failed_closed"}
    /\ LET effLSN   == EffectiveGroupLSN
           gap      == \/ (\E p \in Partitions :
                               durableState[p] \in {"Active", "Frozen"} /\ sidecarLSN[p] + 1 < walMinLSN)
                       \/ (effLSN + 1 < walMinLSN)
           floorLSN == IF walCkptSet
                       THEN Min(effLSN, walCkptFloor - 1)
                       ELSE effLSN
       IN
        /\ reopenGapDetected' = (reopenGapDetected \/ gap)
        /\ reopenFloorLSN' = floorLSN
    /\ reopenSidecarDone' = {}
    /\ sidecarENOSPC' = FALSE
    /\ openState' = "reopening"
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, sidecarLSN, pendingCtrlLSN,
                   failApplyLSN, ckptPhase, ckptTargetLSN, ckptCoveredLSN,
                   ckptPartDone, sidecarDone, crashes, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Step R3: Durable sidecar raise (raiseCkptMeta) for one Active/Frozen
\* partition during reopen. A second Crash or ENOSPC on the next partition may
\* occur right after this step!
ReopenRaiseSidecar(p) ==
    /\ openState = "reopening"
    /\ durableState[p] \in {"Active", "Frozen"}
    /\ p \notin reopenSidecarDone
    /\ sidecarLSN' = [sidecarLSN EXCEPT ![p] =
                        IF ~Bug("SkipIdlePartitionRaiseCkptMeta")
                        THEN Max(@, reopenFloorLSN)
                        ELSE @]
    /\ reopenSidecarDone' = reopenSidecarDone \union {p}
    /\ UNCHANGED <<walTip, walMinLSN, walCkptFloor, walCkptSet, pebbleMemLSN,
                   pebbleDurableLSN, unflushedControlLSN, pState, durableState,
                   partAppliedSeq, partAppliedLSN, pebblePartSeq, qv2CkptSeq,
                   coldLogSeq, coldLogFsynced, pendingCtrlLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, openState, reopenFloorLSN, sidecarENOSPC,
                   crashes, reopenGapDetected, floorWedgedByNonActive,
                   ckptClearedApplyIncomplete, ckptAdvancedWhileIncomplete,
                   openIgnoredENOSPC>>

\* Fault during Step R3: ENOSPC while running raiseCkptMeta on qgroup_ckpt.bin
\* for partition p during reopen. OpenQueueGroup MUST fail closed
\* (openState' = "failed_closed") rather than opening with uncovered sidecars.
ReopenSidecarENOSPC(p) ==
    /\ openState = "reopening"
    /\ durableState[p] \in {"Active", "Frozen"}
    /\ p \notin reopenSidecarDone
    /\ sidecarLSN[p] < reopenFloorLSN
    /\ sidecarENOSPC' = TRUE
    /\ reopenFloorLSN' = 0
    /\ reopenSidecarDone' = {}
    /\ IF Bug("OpenIgnoresSidecarENOSPC") THEN
           /\ openState' = "open"
           /\ openIgnoredENOSPC' = TRUE
           /\ walCkptFloor' = Max(walCkptFloor, InitialFloor(reopenFloorLSN, walCkptSet))
           /\ walCkptSet' = (walCkptSet \/ (reopenFloorLSN > 0))
       ELSE
           /\ openState' = "failed_closed"
           /\ openIgnoredENOSPC' = openIgnoredENOSPC
           /\ UNCHANGED <<walCkptFloor, walCkptSet>>
    /\ UNCHANGED <<walTip, walMinLSN, pebbleMemLSN, pebbleDurableLSN,
                   unflushedControlLSN, pState, durableState, partAppliedSeq,
                   partAppliedLSN, pebblePartSeq, qv2CkptSeq, coldLogSeq,
                   coldLogFsynced, sidecarLSN, pendingCtrlLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete>>

\* Step R4: Finish OpenQueueGroup and publish InitialFloor(reopenFloorLSN, 0)
\* = reopenFloorLSN + 1 to the WAL checkpoint floor when wal.ckpt was unset.
ReopenPublishInitialFloor ==
    /\ openState = "reopening"
    /\ \A p \in Partitions : durableState[p] \in {"Active", "Frozen"} => p \in reopenSidecarDone
    /\ walCkptFloor' = Max(walCkptFloor, InitialFloor(reopenFloorLSN, walCkptSet))
    /\ walCkptSet' = (walCkptSet \/ (reopenFloorLSN > 0))
    /\ openState' = "open"
    /\ reopenFloorLSN' = 0
    /\ reopenSidecarDone' = {}
    /\ sidecarENOSPC' = FALSE
    /\ UNCHANGED <<walTip, walMinLSN, pebbleMemLSN, pebbleDurableLSN,
                   unflushedControlLSN, pState, durableState, partAppliedSeq,
                   partAppliedLSN, pebblePartSeq, qv2CkptSeq, coldLogSeq,
                   coldLogFsynced, sidecarLSN, pendingCtrlLSN, failApplyLSN,
                   ckptPhase, ckptTargetLSN, ckptCoveredLSN, ckptPartDone,
                   sidecarDone, crashes, reopenGapDetected,
                   floorWedgedByNonActive, ckptClearedApplyIncomplete,
                   ckptAdvancedWhileIncomplete, openIgnoredENOSPC>>

-----------------------------------------------------------------------------
Next ==
    \/ \E p \in Partitions : WriteActive(p)
    \/ \E p \in Partitions : FsyncColdLog(p)
    \/ \E p \in Partitions : FailApplyIncomplete(p)
    \/ \E p \in Partitions : StageFreeze(p)
    \/ \E p \in Partitions : ApplyFreeze(p)
    \/ \E p \in Partitions : StageReclaim(p)
    \/ \E p \in Partitions : ApplyReclaim(p)
    \/ CkptStart
    \/ \E p \in Partitions : CkptPartQV2(p)
    \/ \E p \in Partitions : CkptPartQV2Abort(p)
    \/ CkptFlushPebble
    \/ CkptFlushPebbleAbort
    \/ \E p \in Partitions : CkptWriteSidecar(p)
    \/ \E p \in Partitions : CkptSidecarENOSPC(p)
    \/ CkptPublishWALFloor
    \/ WALReclaim
    \/ Crash
    \/ ReopenFlush
    \/ \E p \in Partitions : ReopenRaiseSidecar(p)
    \/ \E p \in Partitions : ReopenSidecarENOSPC(p)
    \/ ReopenPublishInitialFloor

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Safety Invariants

\* 1. qgroup_ckpt.bin sidecar is never ahead of durable Pebble SST flush, and
\*    durable qv2 checkpoint / sidecar never outruns fsynced coldlog or Pebble.
SidecarNeverAheadOfPebbleOrColdLog ==
    \A p \in Partitions :
        (durableState[p] \in {"Active", "Frozen"}) =>
            /\ sidecarLSN[p] <= pebbleDurableLSN
            /\ qv2CkptSeq[p] <= coldLogFsynced[p]
            /\ (partAppliedLSN[p] > 0 /\ sidecarLSN[p] >= partAppliedLSN[p] =>
                   /\ coldLogFsynced[p] >= partAppliedSeq[p]
                   /\ pebblePartSeq[p] >= partAppliedSeq[p])

\* 2. Every Active or Frozen partition has its qgroup_ckpt.bin sidecar at or
\*    above the group WAL checkpoint floor (and retained WAL min), so reopen
\*    never sees a false WAL gap on active, idle, or frozen partitions.
WALFloorCoveredByAllActiveSidecars ==
    /\ ~reopenGapDetected
    /\ (openState = "open") =>
           \A p \in Partitions :
               (durableState[p] \in {"Active", "Frozen"}) =>
                   /\ sidecarLSN[p] + 1 >= walMinLSN
                   /\ sidecarLSN[p] + 1 >= walCkptFloor

\* 3. Staging and Reclaimed partitions never wedge or clamp the group WAL floor.
StagedOrReclaimedNeverWedgesFloor ==
    ~floorWedgedByNonActive

\* 4. Sidecar ENOSPC during reopen fails OpenQueueGroup closed rather than
\*    opening with uncovered sidecars.
OpenFailsClosedOnSidecarENOSPC ==
    (openState = "open") =>
        /\ ~openIgnoredENOSPC
        /\ \A p \in Partitions :
               (durableState[p] \in {"Active", "Frozen"}) =>
                   sidecarLSN[p] + 1 >= walCkptFloor

\* 5. A partition with latched ApplyIncomplete blocks new checkpoints from
\*    clearing it or advancing wal.ckpt past its failed record LSN.
ApplyIncompleteBlocksCheckpoint ==
    /\ ~ckptClearedApplyIncomplete
    /\ ~ckptAdvancedWhileIncomplete
    /\ \A p \in Partitions :
           (pState[p] = "ApplyIncomplete") =>
               /\ failApplyLSN[p] > 0
               /\ walCkptFloor <= failApplyLSN[p]

=============================================================================
