---------------------- MODULE QueueV2MoveColdIntegrity ----------------------
(*
 * Formal specification for Queue v2 live partition move + crash recovery +
 * ColdCount / inProg / ConfirmLease / Scavenge integrity (A18 bug class).
 *
 * Models two replication groups (Src and Dst) transferring a Queue v2 partition
 * via the split live-migration protocol:
 *   MoveExportSnapshot -> MoveImportDest -> MoveFreezeSrc ->
 *   MoveTailReplay -> MoveActivateDest
 * interleaved with:
 *   - Cold queue operations on the active owner:
 *       EnqueueCold, ClaimProvisional, ConfirmLease, AckLease,
 *       RequeueCold, CancelCold, ExpireLease, Scavenge
 *   - Split durability steps:
 *       FlushPebble (pebLive -> pebDur, pebMetaSeq),
 *       WriteCheckpoint (queue_v2_checkpoint.bin on partFS),
 *       WriteCheckpointSplitDisk (split-volume / crash-clone race where
 *       queue_v2_checkpoint.bin lands ahead of Pebble StoreMeta)
 *   - Power-loss crashes & reopen on Src or Dst (before or after Activate):
 *       CrashReopen(g) -> RecoverViaCatchup(g)
 *
 * Four negative-control bug switches (all absent in clean config):
 *   - "SkipCkptPebbleCutCheck":
 *       RestoreFromCheckpoint / reopenAllPartitionsFromDB fails to reject
 *       ckpt.seq > pebMetaSeq (Pebble StoreMeta behind queue_v2_checkpoint.bin),
 *       reconciling ColdCount from stale Pebble and skipping WAL replay <= ckpt.seq
 *       (losing cold enqueues/requeues and resurrecting canceled cold items).
 *   - "BlindReconcileSubtract":
 *       reconcileColdCounts subtracts all IsCold inProg leases from ColdCount
 *       without verifying backing 0x7B row existence in Pebble, undercounting
 *       live siblings and causing ConfirmLeaseBatch -> ErrNotFound.
 *   - "ScavengeSkipMissing":
 *       Scavenge skips (continue) expired inProg leases whose backing 0x7B row
 *       is missing instead of dropping preDeleted/canceled leases or escalating
 *       to catchup, stranding inprog=1 forever across all replicas.
 *   - "SkipTailReplay":
 *       MoveActivateDest activates Dst without replaying committed WAL tail
 *       records in (snapSeq .. frozenAtSeq].
 *
 * Verify with everystate:
 *   everystate -workers 2 -config QueueV2MoveColdIntegrity.cfg QueueV2MoveColdIntegrity.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Items,        \* e.g. {i1, i2}
    MaxSeq,       \* bound on partition sequence numbers (e.g. 4)
    MaxCrashes,   \* bound on power-loss crashes (e.g. 1)
    Bugs          \* set of injected bug flags

ASSUME
    /\ IsFiniteSet(Items) /\ Cardinality(Items) >= 2
    /\ MaxSeq \in Nat /\ MaxSeq >= 4
    /\ MaxCrashes \in Nat /\ MaxCrashes >= 1
    /\ Bugs \subseteq {
           "SkipCkptPebbleCutCheck",
           "BlindReconcileSubtract",
           "ScavengeSkipMissing",
           "SkipTailReplay"
       }

Groups == {"Src", "Dst"}
Seqs == 0..MaxSeq
OracleStates == {"absent", "queued", "leased", "acked", "canceled"}
InProgStates == {"none", "active", "expired"}
MovePhases == {"idle", "snap_exported", "snap_imported", "frozen", "tail_replayed", "activated"}
WALOpKinds == {"EnqueueCold", "ConfirmLease", "Ack", "Requeue", "Cancel", "ScavengeRequeue", "ScavengeDrop"}

Bug(name) == name \in Bugs

NoCkpt == [
    seq     |-> 0,
    inProg  |-> [i \in Items |-> "none"],
    ipEnq   |-> [i \in Items |-> 0],
    cancels |-> {}
]

NoSnap == [
    snapSeq |-> 0,
    pebRows |-> [i \in Items |-> 0],
    inProg  |-> [i \in Items |-> "none"],
    ipEnq   |-> [i \in Items |-> 0],
    ipPreDel|-> [i \in Items |-> FALSE],
    cancels |-> {}
]

VARIABLES
    \* Logical ground-truth oracle for every cold item
    oracle,            \* [Items -> OracleStates]
    oracleEnqSeq,      \* [Items -> Seqs]

    \* Partition ownership & live move state machine
    owner,             \* "Src" | "Dst"
    movePhase,         \* MovePhases
    frozenAtSeq,       \* Seqs (valid once movePhase \in {"frozen", "tail_replayed", "activated"})
    moveSnap,          \* exported snapshot payload

    \* Replicated committed WAL (partition-local seq 1..walTip)
    walLog,            \* Seq of [seq, kind, item, enqSeq]
    walTip,            \* Seqs

    \* Per-group Queue v2 + Pebble + Checkpoint state
    appliedSeq,        \* [Groups -> Seqs]
    pebLive,           \* [Groups -> [Items -> Seqs]] (0 = absent, >0 = enqSeq of 0x7B row)
    pebDur,            \* [Groups -> [Items -> Seqs]] (durable Pebble SSTs)
    pebMetaSeq,        \* [Groups -> Seqs] (durable Pebble StoreMeta/PartitionMeta cut)
    ckpt,              \* [Groups -> ckpt record] (durable queue_v2_checkpoint.bin on partFS)
    descColdCount,     \* [Groups -> 0..Cardinality(Items)]
    inProg,            \* [Groups -> [Items -> InProgStates]]
    inProgEnqSeq,      \* [Groups -> [Items -> Seqs]]
    inProgPreDel,      \* [Groups -> [Items -> BOOLEAN]]
    cancels,           \* [Groups -> SUBSET Items]
    provClaimed,       \* [Groups -> SUBSET Items]
    needsCatchup,      \* [Groups -> BOOLEAN]

    \* Fault & safety observability latches
    crashes,           \* 0..MaxCrashes
    confirmErrNotFound,\* BOOLEAN: live cold item failed ConfirmLease with ErrNotFound
    strandedExpired,   \* BOOLEAN: Scavenge skipped missing-row expired inProg lease
    deliveredCanceled  \* BOOLEAN: canceled item was claimed/delivered

vars == <<
    oracle, oracleEnqSeq,
    owner, movePhase, frozenAtSeq, moveSnap,
    walLog, walTip,
    appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
    descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
    provClaimed, needsCatchup,
    crashes, confirmErrNotFound, strandedExpired, deliveredCanceled
>>

\* ---------------------------------------------------------------------------
\* Helper Operators
\* ---------------------------------------------------------------------------

Max2(a, b) == IF a >= b THEN a ELSE b

\* Live unleased cold rows physically present in Pebble for group g.
LiveUnleasedColdRows(pebMap, ipMap, cancelSet) ==
    { i \in Items : pebMap[i] > 0 /\ ipMap[i] = "none" /\ i \notin cancelSet }

\* All physical rows present in Pebble for group g.
PhysicalColdRows(pebMap) ==
    { i \in Items : pebMap[i] > 0 }

\* Reconcile descColdCount from Pebble rows and restored inProg leases.
\* Clean mode checks LookupExactItemUnfiltered (pebMap[i] = ipEnq[i] > 0) for
\* every IsCold inProg entry before subtracting from physical count.
\* Bug "BlindReconcileSubtract" subtracts all inProg entries unconditionally
\* (mirroring queue/v2/checkpoint.go:2555-2635 when future-recovery flags are false).
ReconciledColdCount(pebMap, ipMap, ipEnq) ==
    LET totalPhys == Cardinality(PhysicalColdRows(pebMap))
        leasedSub ==
            IF Bug("BlindReconcileSubtract")
            THEN Cardinality({ i \in Items : ipMap[i] # "none" })
            ELSE Cardinality({ i \in Items : ipMap[i] # "none" /\ pebMap[i] > 0 /\ pebMap[i] = ipEnq[i] })
    IN IF totalPhys > leasedSub THEN totalPhys - leasedSub ELSE 0

\* PreDeleted flags computed by reconcileColdCounts.
ReconciledPreDel(pebMap, ipMap, ipEnq) ==
    [ i \in Items |->
        IF ipMap[i] # "none"
        THEN IF Bug("BlindReconcileSubtract")
             THEN FALSE
             ELSE ~(pebMap[i] > 0 /\ pebMap[i] = ipEnq[i])
        ELSE FALSE ]

\* Purge post-checkpoint Pebble rows (enqSeq > ckptSeq), mirroring
\* queue/v2/checkpoint.go purgePostCheckpointRowsLocked.
PurgePostCkptRows(pebMap, ckptSeq) ==
    [ i \in Items |-> IF pebMap[i] > ckptSeq THEN 0 ELSE pebMap[i] ]

\* Apply a single WAL record to a group state tuple during WAL replay or TailReplay.
\* Returns a record [peb, cc, ip, ipEnq, ipPre, canc, seq].
ApplyOneWALRec(st, rec) ==
    IF rec.seq <= st.seq
    THEN st \* idempotent skip (queue/v2/apply.go:1726)
    ELSE CASE rec.kind = "EnqueueCold" ->
            [ st EXCEPT
                !.peb[rec.item] = rec.enqSeq,
                !.cc            = IF st.cc < Cardinality(Items) THEN st.cc + 1 ELSE st.cc,
                !.seq           = rec.seq ]
         [] rec.kind = "ConfirmLease" ->
            IF st.peb[rec.item] > 0 /\ st.cc > 0 THEN
                [ st EXCEPT
                    !.cc              = st.cc - 1,
                    !.ip[rec.item]    = "active",
                    !.ipEnq[rec.item] = rec.enqSeq,
                    !.ipPre[rec.item] = FALSE,
                    !.seq             = rec.seq ]
            ELSE
                \* Recovery replay of a pre-deleted cold lease (row already deleted
                \* ahead of checkpoint): keep sibling ColdCount intact.
                [ st EXCEPT
                    !.ip[rec.item]    = "active",
                    !.ipEnq[rec.item] = rec.enqSeq,
                    !.ipPre[rec.item] = TRUE,
                    !.seq             = rec.seq ]
         [] rec.kind = "Ack" ->
            [ st EXCEPT
                !.peb[rec.item]   = 0,
                !.ip[rec.item]    = "none",
                !.ipEnq[rec.item] = 0,
                !.ipPre[rec.item] = FALSE,
                !.seq             = rec.seq ]
         [] rec.kind = "Requeue" ->
            [ st EXCEPT
                !.peb[rec.item]   = rec.enqSeq,
                !.cc              = IF st.cc < Cardinality(Items) THEN st.cc + 1 ELSE st.cc,
                !.ip[rec.item]    = "none",
                !.ipEnq[rec.item] = 0,
                !.ipPre[rec.item] = FALSE,
                !.seq             = rec.seq ]
         [] rec.kind = "Cancel" ->
            LET wasUnleased == st.ip[rec.item] = "none" /\ st.peb[rec.item] > 0
            IN [ st EXCEPT
                !.peb[rec.item]   = 0,
                !.cc              = IF wasUnleased /\ st.cc > 0 THEN st.cc - 1 ELSE st.cc,
                !.ip[rec.item]    = "none",
                !.ipEnq[rec.item] = 0,
                !.ipPre[rec.item] = FALSE,
                !.canc            = st.canc \cup {rec.item},
                !.seq             = rec.seq ]
         [] rec.kind = "ScavengeRequeue" ->
            [ st EXCEPT
                !.peb[rec.item]   = rec.enqSeq,
                !.cc              = IF st.cc < Cardinality(Items) THEN st.cc + 1 ELSE st.cc,
                !.ip[rec.item]    = "none",
                !.ipEnq[rec.item] = 0,
                !.ipPre[rec.item] = FALSE,
                !.seq             = rec.seq ]
         [] rec.kind = "ScavengeDrop" ->
            [ st EXCEPT
                !.peb[rec.item]   = 0,
                !.ip[rec.item]    = "none",
                !.ipEnq[rec.item] = 0,
                !.ipPre[rec.item] = FALSE,
                !.seq             = rec.seq ]

\* Fold WAL records in index range lo..hi onto state st.
RECURSIVE ReplayRange(_, _, _, _)
ReplayRange(st, log, lo, hi) ==
    IF lo > hi \/ lo > Len(log)
    THEN st
    ELSE ReplayRange(ApplyOneWALRec(st, log[lo]), log, lo + 1, hi)

\* Whether the active owner can accept client queue mutations.
OwnerWritable ==
    /\ ~needsCatchup[owner]
    /\ ~(owner = "Src" /\ movePhase \in {"frozen", "tail_replayed"})

\* ---------------------------------------------------------------------------
\* Initial State
\* ---------------------------------------------------------------------------

Init ==
    /\ oracle            = [i \in Items |-> "absent"]
    /\ oracleEnqSeq      = [i \in Items |-> 0]
    /\ owner             = "Src"
    /\ movePhase         = "idle"
    /\ frozenAtSeq       = 0
    /\ moveSnap          = NoSnap
    /\ walLog            = <<>>
    /\ walTip            = 0
    /\ appliedSeq        = [g \in Groups |-> 0]
    /\ pebLive           = [g \in Groups |-> [i \in Items |-> 0]]
    /\ pebDur            = [g \in Groups |-> [i \in Items |-> 0]]
    /\ pebMetaSeq        = [g \in Groups |-> 0]
    /\ ckpt              = [g \in Groups |-> NoCkpt]
    /\ descColdCount     = [g \in Groups |-> 0]
    /\ inProg            = [g \in Groups |-> [i \in Items |-> "none"]]
    /\ inProgEnqSeq      = [g \in Groups |-> [i \in Items |-> 0]]
    /\ inProgPreDel      = [g \in Groups |-> [i \in Items |-> FALSE]]
    /\ cancels           = [g \in Groups |-> {}]
    /\ provClaimed       = [g \in Groups |-> {}]
    /\ needsCatchup      = [g \in Groups |-> FALSE]
    /\ crashes           = 0
    /\ confirmErrNotFound = FALSE
    /\ strandedExpired   = FALSE
    /\ deliveredCanceled = FALSE

\* ---------------------------------------------------------------------------
\* Queue v2 Data-Path Actions (on active owner)
\* ---------------------------------------------------------------------------

EnqueueCold(i) ==
    /\ OwnerWritable
    /\ walTip < MaxSeq
    /\ oracle[i] = "absent"
    /\ LET nextSeq == walTip + 1
           rec     == [seq |-> nextSeq, kind |-> "EnqueueCold", item |-> i, enqSeq |-> nextSeq]
       IN /\ walTip'        = nextSeq
          /\ walLog'        = Append(walLog, rec)
          /\ oracle'        = [oracle EXCEPT ![i] = "queued"]
          /\ oracleEnqSeq'  = [oracleEnqSeq EXCEPT ![i] = nextSeq]
          /\ appliedSeq'    = [appliedSeq EXCEPT ![owner] = nextSeq]
          /\ pebLive'       = [pebLive EXCEPT ![owner][i] = nextSeq]
          /\ descColdCount' = [descColdCount EXCEPT ![owner] = @ + 1]
          /\ UNCHANGED <<owner, movePhase, frozenAtSeq, moveSnap,
                         pebDur, pebMetaSeq, ckpt, inProg, inProgEnqSeq,
                         inProgPreDel, cancels, provClaimed, needsCatchup,
                         crashes, confirmErrNotFound, strandedExpired, deliveredCanceled>>

\* Provisional ClaimBatch scans Pebble when descColdCount > 0 (or batch-scans
\* all due items in the pointer once coldCount > 0).
ClaimProvisional(i) ==
    /\ OwnerWritable
    /\ i \notin provClaimed[owner]
    /\ inProg[owner][i] = "none"
    /\ pebLive[owner][i] > 0
    /\ i \notin cancels[owner]
    /\ descColdCount[owner] > 0
    /\ provClaimed' = [provClaimed EXCEPT ![owner] = @ \cup {i}]
    /\ deliveredCanceled' = (deliveredCanceled \/ oracle[i] = "canceled")
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                   descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                   needsCatchup, crashes, confirmErrNotFound, strandedExpired>>

\* ConfirmLeaseBatch converts a provisional reservation into a replicated inProg
\* lease. Mirrors queue/v2/apply.go:1441 & :2753 failing with ErrNotFound when
\* !hasHot && d.ColdCount() == 0.
ConfirmLease(i) ==
    /\ OwnerWritable
    /\ i \in provClaimed[owner]
    /\ IF descColdCount[owner] = 0
       THEN /\ confirmErrNotFound' = (confirmErrNotFound \/ oracle[i] = "queued")
            /\ provClaimed' = [provClaimed EXCEPT ![owner] = @ \ {i}]
            /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                           walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                           descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                           needsCatchup, crashes, strandedExpired, deliveredCanceled>>
       ELSE /\ walTip < MaxSeq
            /\ LET nextSeq == walTip + 1
                   enqS    == pebLive[owner][i]
                   rec     == [seq |-> nextSeq, kind |-> "ConfirmLease", item |-> i, enqSeq |-> enqS]
               IN /\ walTip'        = nextSeq
                  /\ walLog'        = Append(walLog, rec)
                  /\ oracle'        = [oracle EXCEPT ![i] = IF @ = "queued" THEN "leased" ELSE @]
                  /\ appliedSeq'    = [appliedSeq EXCEPT ![owner] = nextSeq]
                  /\ descColdCount' = [descColdCount EXCEPT ![owner] = @ - 1]
                  /\ inProg'        = [inProg EXCEPT ![owner][i] = "active"]
                  /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![owner][i] = enqS]
                  /\ inProgPreDel'  = [inProgPreDel EXCEPT ![owner][i] = FALSE]
                  /\ provClaimed'   = [provClaimed EXCEPT ![owner] = @ \ {i}]
                  /\ UNCHANGED <<oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                                 pebLive, pebDur, pebMetaSeq, ckpt, cancels,
                                 needsCatchup, crashes, confirmErrNotFound,
                                 strandedExpired, deliveredCanceled>>

AckLease(i) ==
    /\ OwnerWritable
    /\ walTip < MaxSeq
    /\ inProg[owner][i] # "none"
    /\ LET nextSeq == walTip + 1
           rec     == [seq |-> nextSeq, kind |-> "Ack", item |-> i, enqSeq |-> inProgEnqSeq[owner][i]]
       IN /\ walTip'       = nextSeq
          /\ walLog'       = Append(walLog, rec)
          /\ oracle'       = [oracle EXCEPT ![i] = "acked"]
          /\ appliedSeq'   = [appliedSeq EXCEPT ![owner] = nextSeq]
          /\ pebLive'      = [pebLive EXCEPT ![owner][i] = 0]
          /\ inProg'       = [inProg EXCEPT ![owner][i] = "none"]
          /\ inProgEnqSeq' = [inProgEnqSeq EXCEPT ![owner][i] = 0]
          /\ inProgPreDel' = [inProgPreDel EXCEPT ![owner][i] = FALSE]
          /\ UNCHANGED <<oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                         pebDur, pebMetaSeq, ckpt, descColdCount, cancels,
                         provClaimed, needsCatchup, crashes,
                         confirmErrNotFound, strandedExpired, deliveredCanceled>>

RequeueCold(i) ==
    /\ OwnerWritable
    /\ walTip < MaxSeq
    /\ inProg[owner][i] = "active"
    /\ pebLive[owner][i] > 0
    /\ LET nextSeq == walTip + 1
           rec     == [seq |-> nextSeq, kind |-> "Requeue", item |-> i, enqSeq |-> nextSeq]
       IN /\ walTip'        = nextSeq
          /\ walLog'        = Append(walLog, rec)
          /\ oracle'        = [oracle EXCEPT ![i] = "queued"]
          /\ oracleEnqSeq'  = [oracleEnqSeq EXCEPT ![i] = nextSeq]
          /\ appliedSeq'    = [appliedSeq EXCEPT ![owner] = nextSeq]
          /\ pebLive'       = [pebLive EXCEPT ![owner][i] = nextSeq]
          /\ descColdCount' = [descColdCount EXCEPT ![owner] = @ + 1]
          /\ inProg'        = [inProg EXCEPT ![owner][i] = "none"]
          /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![owner][i] = 0]
          /\ inProgPreDel'  = [inProgPreDel EXCEPT ![owner][i] = FALSE]
          /\ UNCHANGED <<owner, movePhase, frozenAtSeq, moveSnap,
                         pebDur, pebMetaSeq, ckpt, cancels, provClaimed,
                         needsCatchup, crashes, confirmErrNotFound,
                         strandedExpired, deliveredCanceled>>

CancelCold(i) ==
    /\ OwnerWritable
    /\ walTip < MaxSeq
    /\ oracle[i] \in {"queued", "leased"}
    /\ LET nextSeq     == walTip + 1
           wasUnleased == inProg[owner][i] = "none" /\ pebLive[owner][i] > 0
           rec         == [seq |-> nextSeq, kind |-> "Cancel", item |-> i, enqSeq |-> 0]
       IN /\ walTip'        = nextSeq
          /\ walLog'        = Append(walLog, rec)
          /\ oracle'        = [oracle EXCEPT ![i] = "canceled"]
          /\ appliedSeq'    = [appliedSeq EXCEPT ![owner] = nextSeq]
          /\ pebLive'       = [pebLive EXCEPT ![owner][i] = 0]
          /\ descColdCount' = [descColdCount EXCEPT ![owner] = IF wasUnleased /\ @ > 0 THEN @ - 1 ELSE @]
          /\ inProg'        = [inProg EXCEPT ![owner][i] = "none"]
          /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![owner][i] = 0]
          /\ inProgPreDel'  = [inProgPreDel EXCEPT ![owner][i] = FALSE]
          /\ cancels'       = [cancels EXCEPT ![owner] = @ \cup {i}]
          /\ provClaimed'   = [provClaimed EXCEPT ![owner] = @ \ {i}]
          /\ UNCHANGED <<oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                         pebDur, pebMetaSeq, ckpt, needsCatchup, crashes,
                         confirmErrNotFound, strandedExpired, deliveredCanceled>>

ExpireLease(i) ==
    /\ OwnerWritable
    /\ inProg[owner][i] = "active"
    /\ inProg' = [inProg EXCEPT ![owner][i] = "expired"]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                   descColdCount, inProgEnqSeq, inProgPreDel, cancels, provClaimed,
                   needsCatchup, crashes, confirmErrNotFound, strandedExpired,
                   deliveredCanceled>>

\* Models an expired cold lease whose backing 0x7B row is absent on disk
\* (e.g., swept/corrupt/missing cold row after failover or storage loss).
\* Only models the missing-row hazard on an already-expired lease so Scavenge's
\* handling of ErrNotFound from readEntryBodyPrimary is directly exercised.
MissingRowOnExpiredLease(i) ==
    /\ OwnerWritable
    /\ inProg[owner][i] = "expired"
    /\ pebLive[owner][i] > 0
    /\ pebLive'      = [pebLive EXCEPT ![owner][i] = 0]
    /\ pebDur'       = [pebDur EXCEPT ![owner][i] = 0]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebMetaSeq, ckpt, descColdCount,
                   inProg, inProgEnqSeq, inProgPreDel, cancels, provClaimed,
                   needsCatchup, crashes, confirmErrNotFound, strandedExpired,
                   deliveredCanceled>>

\* Leader Scavenge tick on an expired inProg lease.
Scavenge(i) ==
    /\ OwnerWritable
    /\ inProg[owner][i] = "expired"
    /\ IF pebLive[owner][i] > 0 /\ pebLive[owner][i] = inProgEnqSeq[owner][i]
       THEN \* Normal path: backing 0x7B row exists -> requeue cleanly.
            /\ walTip < MaxSeq
            /\ LET nextSeq == walTip + 1
                   rec     == [seq |-> nextSeq, kind |-> "ScavengeRequeue", item |-> i, enqSeq |-> nextSeq]
               IN /\ walTip'        = nextSeq
                  /\ walLog'        = Append(walLog, rec)
                  /\ oracle'        = [oracle EXCEPT ![i] = "queued"]
                  /\ oracleEnqSeq'  = [oracleEnqSeq EXCEPT ![i] = nextSeq]
                  /\ appliedSeq'    = [appliedSeq EXCEPT ![owner] = nextSeq]
                  /\ pebLive'       = [pebLive EXCEPT ![owner][i] = nextSeq]
                  /\ descColdCount' = [descColdCount EXCEPT ![owner] = @ + 1]
                  /\ inProg'        = [inProg EXCEPT ![owner][i] = "none"]
                  /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![owner][i] = 0]
                  /\ inProgPreDel'  = [inProgPreDel EXCEPT ![owner][i] = FALSE]
                  /\ UNCHANGED <<owner, movePhase, frozenAtSeq, moveSnap,
                                 pebDur, pebMetaSeq, ckpt, cancels, provClaimed,
                                 needsCatchup, crashes, confirmErrNotFound,
                                 strandedExpired, deliveredCanceled>>
       ELSE \* Missing backing 0x7B row (readEntryBodyPrimary -> ErrNotFound).
            IF Bug("ScavengeSkipMissing")
            THEN \* Buggy queue/v2/partition.go:3117-3124: silently `continue`,
                 \* stranding inprog=1 forever across all replicas.
                 /\ strandedExpired' = TRUE
                 /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                                walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                                descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                                provClaimed, needsCatchup, crashes, confirmErrNotFound,
                                deliveredCanceled>>
            ELSE IF inProgPreDel[owner][i] \/ i \in cancels[owner]
                 THEN \* Known pre-deleted/canceled lease: submit OpScavenge(DropItem=true).
                      /\ walTip < MaxSeq
                      /\ LET nextSeq == walTip + 1
                             rec     == [seq |-> nextSeq, kind |-> "ScavengeDrop", item |-> i, enqSeq |-> 0]
                         IN /\ walTip'       = nextSeq
                            /\ walLog'       = Append(walLog, rec)
                            /\ oracle'       = [oracle EXCEPT ![i] = "canceled"]
                            /\ appliedSeq'   = [appliedSeq EXCEPT ![owner] = nextSeq]
                            /\ inProg'       = [inProg EXCEPT ![owner][i] = "none"]
                            /\ inProgEnqSeq' = [inProgEnqSeq EXCEPT ![owner][i] = 0]
                            /\ inProgPreDel' = [inProgPreDel EXCEPT ![owner][i] = FALSE]
                            /\ UNCHANGED <<oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                                           pebLive, pebDur, pebMetaSeq, ckpt, descColdCount,
                                           cancels, provClaimed, needsCatchup, crashes,
                                           confirmErrNotFound, strandedExpired, deliveredCanceled>>
                 ELSE \* Unexpected missing backing row on live lease: fail closed to
                      \* catchup (never strand inprog=1 forever or drop blindly).
                      /\ needsCatchup' = [needsCatchup EXCEPT ![owner] = TRUE]
                      /\ provClaimed'  = [provClaimed EXCEPT ![owner] = {}]
                      /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                                     walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                                     descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                                     crashes, confirmErrNotFound, strandedExpired, deliveredCanceled>>

\* ---------------------------------------------------------------------------
\* Durability: Pebble Flush & Checkpoint Actions
\* ---------------------------------------------------------------------------

FlushPebble(g) ==
    /\ ~needsCatchup[g]
    /\ (pebDur[g] # pebLive[g] \/ pebMetaSeq[g] < appliedSeq[g])
    /\ pebDur'     = [pebDur EXCEPT ![g] = pebLive[g]]
    /\ pebMetaSeq' = [pebMetaSeq EXCEPT ![g] = appliedSeq[g]]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebLive, ckpt, descColdCount,
                   inProg, inProgEnqSeq, inProgPreDel, cancels, provClaimed,
                   needsCatchup, crashes, confirmErrNotFound, strandedExpired,
                   deliveredCanceled>>

\* Clean checkpoint: Pebble is flushed through appliedSeq[g] before writing
\* queue_v2_checkpoint.bin. Cancels already deleted from Pebble are pruned
\* from checkpoint.bin (queue/v2/checkpoint.go:2058).
WriteCheckpoint(g) ==
    /\ ~needsCatchup[g]
    /\ appliedSeq[g] > ckpt[g].seq
    /\ pebMetaSeq[g] >= appliedSeq[g]
    /\ ckpt' = [ckpt EXCEPT ![g] = [
           seq     |-> appliedSeq[g],
           inProg  |-> inProg[g],
           ipEnq   |-> inProgEnqSeq[g],
           cancels |-> {}
       ]]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq,
                   descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                   provClaimed, needsCatchup, crashes, confirmErrNotFound,
                   strandedExpired, deliveredCanceled>>

\* Split-disk / crash-clone checkpoint hazard: queue_v2_checkpoint.bin lands on
\* partFS at appliedSeq[g] while Pebble's durable pebDur/pebMetaSeq lags behind
\* (models split-volume crash OR crashNode racing ReadPartitionSnapshotChunk).
WriteCheckpointSplitDisk(g) ==
    /\ ~needsCatchup[g]
    /\ appliedSeq[g] > pebMetaSeq[g]
    /\ appliedSeq[g] > ckpt[g].seq
    /\ ckpt' = [ckpt EXCEPT ![g] = [
           seq     |-> appliedSeq[g],
           inProg  |-> inProg[g],
           ipEnq   |-> inProgEnqSeq[g],
           cancels |-> {}
       ]]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq, moveSnap,
                   walLog, walTip, appliedSeq, pebLive, pebDur, pebMetaSeq,
                   descColdCount, inProg, inProgEnqSeq, inProgPreDel, cancels,
                   provClaimed, needsCatchup, crashes, confirmErrNotFound,
                   strandedExpired, deliveredCanceled>>

\* ---------------------------------------------------------------------------
\* Live Partition Move Actions (Src -> Dst)
\* ---------------------------------------------------------------------------

\* Step 1: Src flushes Pebble + checkpoint and exports move snapshot at snapSeq.
MoveExportSnapshot ==
    /\ owner = "Src"
    /\ movePhase = "idle"
    /\ ~needsCatchup["Src"]
    /\ appliedSeq["Src"] > 0
    /\ movePhase'  = "snap_exported"
    /\ pebDur'     = [pebDur EXCEPT !["Src"] = pebLive["Src"]]
    /\ pebMetaSeq' = [pebMetaSeq EXCEPT !["Src"] = appliedSeq["Src"]]
    /\ ckpt'       = [ckpt EXCEPT !["Src"] = [
           seq     |-> appliedSeq["Src"],
           inProg  |-> inProg["Src"],
           ipEnq   |-> inProgEnqSeq["Src"],
           cancels |-> {}
       ]]
    /\ moveSnap'   = [
           snapSeq  |-> appliedSeq["Src"],
           pebRows  |-> pebLive["Src"],
           inProg   |-> inProg["Src"],
           ipEnq    |-> inProgEnqSeq["Src"],
           ipPreDel |-> inProgPreDel["Src"],
           cancels  |-> cancels["Src"]
       ]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, frozenAtSeq, walLog, walTip,
                   appliedSeq, pebLive, descColdCount, inProg, inProgEnqSeq,
                   inProgPreDel, cancels, provClaimed, needsCatchup, crashes,
                   confirmErrNotFound, strandedExpired, deliveredCanceled>>

\* Step 2: Dst imports moveSnap (Pebble + checkpoint) and runs reconcileColdCounts.
MoveImportDest ==
    /\ owner = "Src"
    /\ movePhase = "snap_exported"
    /\ ~needsCatchup["Dst"]
    /\ LET cc == ReconciledColdCount(moveSnap.pebRows, moveSnap.inProg, moveSnap.ipEnq)
           pd == ReconciledPreDel(moveSnap.pebRows, moveSnap.inProg, moveSnap.ipEnq)
       IN /\ movePhase'     = "snap_imported"
          /\ appliedSeq'    = [appliedSeq EXCEPT !["Dst"] = moveSnap.snapSeq]
          /\ pebLive'       = [pebLive EXCEPT !["Dst"] = moveSnap.pebRows]
          /\ pebDur'        = [pebDur EXCEPT !["Dst"] = moveSnap.pebRows]
          /\ pebMetaSeq'    = [pebMetaSeq EXCEPT !["Dst"] = moveSnap.snapSeq]
          /\ ckpt'          = [ckpt EXCEPT !["Dst"] = [
                 seq     |-> moveSnap.snapSeq,
                 inProg  |-> moveSnap.inProg,
                 ipEnq   |-> moveSnap.ipEnq,
                 cancels |-> {}
             ]]
          /\ descColdCount' = [descColdCount EXCEPT !["Dst"] = cc]
          /\ inProg'        = [inProg EXCEPT !["Dst"] = moveSnap.inProg]
          /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT !["Dst"] = moveSnap.ipEnq]
          /\ inProgPreDel'  = [inProgPreDel EXCEPT !["Dst"] = pd]
          /\ cancels'       = [cancels EXCEPT !["Dst"] = moveSnap.cancels]
          /\ provClaimed'   = [provClaimed EXCEPT !["Dst"] = {}]
          /\ UNCHANGED <<oracle, oracleEnqSeq, owner, frozenAtSeq, moveSnap,
                         walLog, walTip, needsCatchup, crashes,
                         confirmErrNotFound, strandedExpired, deliveredCanceled>>

\* Step 3: Freeze Src at frozenAtSeq (blocks new writes on Src).
MoveFreezeSrc ==
    /\ owner = "Src"
    /\ movePhase = "snap_imported"
    /\ ~needsCatchup["Src"]
    /\ movePhase'   = "frozen"
    /\ frozenAtSeq' = appliedSeq["Src"]
    /\ provClaimed' = [provClaimed EXCEPT !["Src"] = {}]
    /\ UNCHANGED <<oracle, oracleEnqSeq, owner, moveSnap, walLog, walTip,
                   appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                   descColdCount, inProg, inProgEnqSeq, inProgPreDel,
                   cancels, needsCatchup, crashes, confirmErrNotFound,
                   strandedExpired, deliveredCanceled>>

\* Step 4: Replay committed WAL tail (moveSnap.snapSeq .. frozenAtSeq] onto Dst.
MoveTailReplay ==
    /\ owner = "Src"
    /\ movePhase = "frozen"
    /\ ~needsCatchup["Dst"]
    /\ LET initSt == [
               peb   |-> pebLive["Dst"],
               cc    |-> descColdCount["Dst"],
               ip    |-> inProg["Dst"],
               ipEnq |-> inProgEnqSeq["Dst"],
               ipPre |-> inProgPreDel["Dst"],
               canc  |-> cancels["Dst"],
               seq   |-> appliedSeq["Dst"]
           ]
           finSt == ReplayRange(initSt, walLog, appliedSeq["Dst"] + 1, frozenAtSeq)
       IN /\ movePhase'     = "tail_replayed"
          /\ appliedSeq'    = [appliedSeq EXCEPT !["Dst"] = finSt.seq]
          /\ pebLive'       = [pebLive EXCEPT !["Dst"] = finSt.peb]
          /\ descColdCount' = [descColdCount EXCEPT !["Dst"] = finSt.cc]
          /\ inProg'        = [inProg EXCEPT !["Dst"] = finSt.ip]
          /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT !["Dst"] = finSt.ipEnq]
          /\ inProgPreDel'  = [inProgPreDel EXCEPT !["Dst"] = finSt.ipPre]
          /\ cancels'       = [cancels EXCEPT !["Dst"] = finSt.canc]
          /\ UNCHANGED <<oracle, oracleEnqSeq, owner, frozenAtSeq, moveSnap,
                         walLog, walTip, pebDur, pebMetaSeq, ckpt, provClaimed,
                         needsCatchup, crashes, confirmErrNotFound,
                         strandedExpired, deliveredCanceled>>

\* Step 5: Activate Dst as authoritative partition owner (epoch 2).
MoveActivateDest ==
    /\ owner = "Src"
    /\ ~needsCatchup["Dst"]
    /\ IF Bug("SkipTailReplay")
       THEN movePhase \in {"frozen", "tail_replayed"}
       ELSE movePhase = "tail_replayed"
    /\ owner'       = "Dst"
    /\ movePhase'   = "activated"
    /\ provClaimed' = [provClaimed EXCEPT !["Src"] = {}, !["Dst"] = {}]
    /\ UNCHANGED <<oracle, oracleEnqSeq, frozenAtSeq, moveSnap, walLog, walTip,
                   appliedSeq, pebLive, pebDur, pebMetaSeq, ckpt,
                   descColdCount, inProg, inProgEnqSeq, inProgPreDel,
                   cancels, needsCatchup, crashes, confirmErrNotFound,
                   strandedExpired, deliveredCanceled>>

\* ---------------------------------------------------------------------------
\* Power-Loss Crash, Reopen & Catchup Recovery
\* ---------------------------------------------------------------------------

\* Crash group g (Src or Dst, before or after Activate), rolling Pebble back to
\* pebDur[g] and reopening from ckpt[g] + WAL replay.
CrashReopen(g) ==
    /\ crashes < MaxCrashes
    /\ ~needsCatchup[g]
    /\ (g = owner \/ (g = "Dst" /\ movePhase \in {"snap_imported", "frozen", "tail_replayed"}))
    /\ LET c        == ckpt[g]
           targetSeq == appliedSeq[g]
       IN IF c.seq > pebMetaSeq[g] /\ ~Bug("SkipCkptPebbleCutCheck")
          THEN \* Clean protocol: queue_v2_checkpoint.bin is ahead of durable Pebble
               \* StoreMeta! Fail closed with ErrNeedsCatchup instead of silently
               \* dropping cold items and resurrecting canceled items.
               /\ crashes'      = crashes + 1
               /\ needsCatchup' = [needsCatchup EXCEPT ![g] = TRUE]
               /\ provClaimed'  = [provClaimed EXCEPT ![g] = {}]
               /\ pebLive'      = [pebLive EXCEPT ![g] = pebDur[g]]
               /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq,
                              moveSnap, walLog, walTip, appliedSeq, pebDur,
                              pebMetaSeq, ckpt, descColdCount, inProg,
                              inProgEnqSeq, inProgPreDel, cancels,
                              confirmErrNotFound, strandedExpired, deliveredCanceled>>
          ELSE \* RestoreFromCheckpoint + purgePostCheckpointRows + reconcileColdCounts
               \* + WAL replay from c.seq+1 .. targetSeq.
               \* Note: when Bug("SkipCkptPebbleCutCheck") is active and c.seq > pebMetaSeq[g],
               \* ApplyOneWALRec skips all records <= c.seq (queue/v2/apply.go:1726),
               \* silently losing cold rows in (pebMetaSeq .. c.seq] and resurrecting cancels!
               LET purgedPeb == PurgePostCkptRows(pebDur[g], c.seq)
                   recCC     == ReconciledColdCount(purgedPeb, c.inProg, c.ipEnq)
                   recPreDel == ReconciledPreDel(purgedPeb, c.inProg, c.ipEnq)
                   baseSt    == [
                       peb   |-> purgedPeb,
                       cc    |-> recCC,
                       ip    |-> c.inProg,
                       ipEnq |-> c.ipEnq,
                       ipPre |-> recPreDel,
                       canc  |-> c.cancels,
                       seq   |-> c.seq
                   ]
                   replayed  == ReplayRange(baseSt, walLog, c.seq + 1, targetSeq)
               IN /\ crashes'       = crashes + 1
                  /\ appliedSeq'    = [appliedSeq EXCEPT ![g] = replayed.seq]
                  /\ pebLive'       = [pebLive EXCEPT ![g] = replayed.peb]
                  /\ descColdCount' = [descColdCount EXCEPT ![g] = replayed.cc]
                  /\ inProg'        = [inProg EXCEPT ![g] = replayed.ip]
                  /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![g] = replayed.ipEnq]
                  /\ inProgPreDel'  = [inProgPreDel EXCEPT ![g] = replayed.ipPre]
                  /\ cancels'       = [cancels EXCEPT ![g] = replayed.canc]
                  /\ provClaimed'   = [provClaimed EXCEPT ![g] = {}]
                  /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq,
                                 moveSnap, walLog, walTip, pebDur, pebMetaSeq, ckpt,
                                 needsCatchup, confirmErrNotFound, strandedExpired,
                                 deliveredCanceled>>

\* Healthy peer catchup restores a failed-closed group cleanly to the committed
\* oracle state (e.g. RF3 catchup snapshot install from healthy primary/follower).
RecoverViaCatchup(g) ==
    /\ needsCatchup[g]
    /\ LET targetSeq == IF g = "Dst" /\ movePhase = "frozen" THEN frozenAtSeq
                        ELSE IF g = "Dst" /\ movePhase = "snap_imported" THEN moveSnap.snapSeq
                        ELSE walTip
           initSt    == [
               peb   |-> [i \in Items |-> 0],
               cc    |-> 0,
               ip    |-> [i \in Items |-> "none"],
               ipEnq |-> [i \in Items |-> 0],
               ipPre |-> [i \in Items |-> FALSE],
               canc  |-> {},
               seq   |-> 0
           ]
           rebuilt   == ReplayRange(initSt, walLog, 1, targetSeq)
       IN /\ needsCatchup'  = [needsCatchup EXCEPT ![g] = FALSE]
          /\ appliedSeq'    = [appliedSeq EXCEPT ![g] = rebuilt.seq]
          /\ pebLive'       = [pebLive EXCEPT ![g] = rebuilt.peb]
          /\ pebDur'        = [pebDur EXCEPT ![g] = rebuilt.peb]
          /\ pebMetaSeq'    = [pebMetaSeq EXCEPT ![g] = rebuilt.seq]
          /\ ckpt'          = [ckpt EXCEPT ![g] = [
                 seq     |-> rebuilt.seq,
                 inProg  |-> rebuilt.ip,
                 ipEnq   |-> rebuilt.ipEnq,
                 cancels |-> {}
             ]]
          /\ descColdCount' = [descColdCount EXCEPT ![g] = rebuilt.cc]
          /\ inProg'        = [inProg EXCEPT ![g] = rebuilt.ip]
          /\ inProgEnqSeq'  = [inProgEnqSeq EXCEPT ![g] = rebuilt.ipEnq]
          /\ inProgPreDel'  = [inProgPreDel EXCEPT ![g] = rebuilt.ipPre]
          /\ cancels'       = [cancels EXCEPT ![g] = rebuilt.canc]
          /\ provClaimed'   = [provClaimed EXCEPT ![g] = {}]
          /\ UNCHANGED <<oracle, oracleEnqSeq, owner, movePhase, frozenAtSeq,
                         moveSnap, walLog, walTip, crashes,
                         confirmErrNotFound, strandedExpired, deliveredCanceled>>

\* ---------------------------------------------------------------------------
\* Next-State Relation
\* ---------------------------------------------------------------------------

Next ==
    \/ \E i \in Items :
        \/ EnqueueCold(i)
        \/ ClaimProvisional(i)
        \/ ConfirmLease(i)
        \/ AckLease(i)
        \/ RequeueCold(i)
        \/ CancelCold(i)
        \/ ExpireLease(i)
        \/ MissingRowOnExpiredLease(i)
        \/ Scavenge(i)
    \/ \E g \in Groups :
        \/ FlushPebble(g)
        \/ WriteCheckpoint(g)
        \/ WriteCheckpointSplitDisk(g)
        \/ CrashReopen(g)
        \/ RecoverViaCatchup(g)
    \/ MoveExportSnapshot
    \/ MoveImportDest
    \/ MoveFreezeSrc
    \/ MoveTailReplay
    \/ MoveActivateDest

Spec == Init /\ [][Next]_vars

\* ---------------------------------------------------------------------------
\* Safety Invariants
\* ---------------------------------------------------------------------------

TypeOK ==
    /\ oracle \in [Items -> OracleStates]
    /\ oracleEnqSeq \in [Items -> Seqs]
    /\ owner \in Groups
    /\ movePhase \in MovePhases
    /\ frozenAtSeq \in Seqs
    /\ walTip \in Seqs
    /\ appliedSeq \in [Groups -> Seqs]
    /\ pebMetaSeq \in [Groups -> Seqs]
    /\ descColdCount \in [Groups -> 0..Cardinality(Items)]
    /\ inProg \in [Groups -> [Items -> InProgStates]]
    /\ inProgEnqSeq \in [Groups -> [Items -> Seqs]]
    /\ inProgPreDel \in [Groups -> [Items -> BOOLEAN]]
    /\ cancels \in [Groups -> SUBSET Items]
    /\ provClaimed \in [Groups -> SUBSET Items]
    /\ needsCatchup \in [Groups -> BOOLEAN]
    /\ crashes \in 0..MaxCrashes
    /\ confirmErrNotFound \in BOOLEAN
    /\ strandedExpired \in BOOLEAN
    /\ deliveredCanceled \in BOOLEAN

\* Invariant 1: Descriptor ColdCount ALWAYS equals unleased live cold rows in
\* Pebble AND matches the logical oracle queued count across moves and crashes.
ExactColdCountAcrossMoveAndCrash ==
    /\ (~needsCatchup[owner] =>
        /\ descColdCount[owner] =
               Cardinality(LiveUnleasedColdRows(pebLive[owner], inProg[owner], cancels[owner]))
        /\ descColdCount[owner] =
               Cardinality({ i \in Items : oracle[i] = "queued" }))
    /\ ((movePhase \in {"snap_imported", "frozen", "tail_replayed", "activated"} /\ ~needsCatchup["Dst"]) =>
        descColdCount["Dst"] =
            Cardinality(LiveUnleasedColdRows(pebLive["Dst"], inProg["Dst"], cancels["Dst"])))

\* Invariant 2: Any live cold item queued or provisionally claimed on the active
\* owner (including Dst after move activation) is confirmable — never falsely
\* hidden or rejected with ErrNotFound due to ColdCount == 0.
ClaimedItemConfirmable ==
    /\ ~confirmErrNotFound
    /\ (~needsCatchup[owner] =>
        /\ \A i \in provClaimed[owner] :
               oracle[i] = "queued" /\ pebLive[owner][i] > 0
        /\ descColdCount[owner] >= Cardinality(provClaimed[owner])
        /\ (Cardinality({ i \in Items : oracle[i] = "queued" }) > 0 =>
                descColdCount[owner] > 0))

\* Invariant 3: Every expired inProg lease either has its backing 0x7B row OR is
\* cleanly resolved by Scavenge (preDeleted drop or fail-closed catchup) — never
\* stranded permanently on all replicas.
ExpiredLeaseAlwaysScavengeable ==
    ~strandedExpired

\* Invariant 4: A canceled cold item is never resurrected and delivered.
NoDeliveredAfterCancel ==
    ~deliveredCanceled

=============================================================================
