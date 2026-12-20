------------------------- MODULE ClusterPartitionMove -------------------------
EXTENDS Integers, Sequences, FiniteSets

(*
 * Formal specification of the 7-step live partition migration protocol
 * (Plan 015 Phase 1.1) including:
 *   - Logical PartitionSeq decoupled from per-group physical GroupLSN
 *   - Pending durable outbox intents preserved across snapshot + tail cutover
 *   - Durable source freeze preserved across source primary failover
 *   - Strictly group-local write & lease guards (no global CP peeking by
 *     storage primaries, and no live storage peeking by CP PublishEpoch)
 *   - Crashes & failovers between every pair of steps (source primary failover,
 *     destination primary failover, and coordinator crash/recovery)
 *   - Un-fused two-phase post-freeze AbortMigration (AbortPublishEpoch +
 *     AbortUnfreezeSource) with crash-safe recovery in "aborting", plus
 *     pre-freeze cancellation and post-abort retry migration to Dst2
 *   - RetargetMigration directly from frozen source at F to Dst2
 *   - Persistent inFlightPubs set proving epoch-bump CAS fencing against
 *     delayed/zombie PublishEpoch arrivals
 *   - Safe source data reclamation (Step 7) only after Step 5 & Step 6
 *
 * Negative controls (all FALSE in ClusterPartitionMove.cfg; each toggled TRUE
 * individually in ClusterPartitionMove_Bug*.cfg and verified to exit 12).
 *)

CONSTANTS
    MaxWrites,
    MaxEpoch,
    MaxTerm,
    MaxCoordCrashes,
    SrcInitGroupLSN,
    BugSkipFreeze,
    BugFreezeLostOnFailover,
    BugPublishBeforeDestDurable,
    BugStaleOwnerWrite,
    BugStaleLeaseAccepted,
    BugSeqResetToGroupLSN,
    BugEarlyReclaim,
    BugAbortWithoutEpochBump,
    BugRetargetSkipsTail,
    BugLostOutboxIntent

Groups == {"Src", "Dst1", "Dst2"}
Targets == {"Dst1", "Dst2"}
MaxGroupLSN == SrcInitGroupLSN + MaxWrites + MaxTerm + 6
MaxSeqVal == MaxGroupLSN + MaxWrites
Phases == {
    "idle", "preparing", "snapshotted", "streaming", "frozen", "dest_ready",
    "published", "active", "reclaimed", "aborting", "aborted", "recovering"
}

VARIABLES
    \* Control plane durable state
    ownerGroup,             \* Current authoritative replication group
    cpEpoch,                \* OwnershipEpoch published in control plane (starts at 1)
    targetGroup,            \* Active migration target ("None", "Dst1", "Dst2")

    \* Coordinator state (volatile phase; reconstructed on crash from durable state)
    migPhase,               \* Current migration step / phase
    coordCrashes,           \* Number of coordinator crashes so far

    \* Per-group replication & storage state
    groupTerm,              \* [Groups -> 1..MaxTerm] replication term
    groupGroupLSN,          \* [Groups -> 0..MaxGroupLSN] independent physical WAL LSN
    groupSeq,               \* [Groups -> 0..MaxSeqVal] logical PartitionSeq counter
    groupEpoch,             \* [Groups -> 0..MaxEpoch] group's local OwnershipEpoch
    groupOps,               \* [Groups -> SUBSET (1..MaxWrites)] durable hot writes
    groupOutbox,            \* [Groups -> SUBSET (1..MaxWrites)] durable pending outbox intents

    \* Source durable freeze & reclaim state
    srcFrozen,              \* Whether source primary currently enforces freeze
    frozenAt,               \* Durable freeze PartitionSeq F (valid when srcFrozen)
    frozenEpoch,            \* OwnershipEpoch at which freeze was committed (0 if unfrozen)
    everFrozenAt,           \* Ghost history: [1..MaxEpoch -> {-1} \cup (0..MaxWrites)]
    srcReclaimed,           \* Step 7: whether source partition data has been reclaimed

    \* Snapshot & destination migration durability state
    snapSeq,                \* Step 1 snapshot cut S
    snapOps,                \* Hot writes captured in Step 1 snapshot S
    snapOutbox,             \* Pending durable outbox intents captured in Step 1 snapshot S
    destAlive,              \* [Targets -> BOOLEAN] whether destination group is alive
    destSnapInstalled,      \* [Targets -> BOOLEAN] Step 1 snapshot durably installed
    destDurableSeq,         \* [Targets -> 0..MaxWrites] highest PartitionSeq durable on target
    destActive,             \* [Targets -> BOOLEAN] Step 6 destination activated at cpEpoch

    \* Persistent set of Step 5 PublishEpoch CAS messages <<target, expectedEpoch>>
    \* issued by Step 4 (never magically cleared on abort or retarget).
    inFlightPubs,

    \* Ghost publish metadata (recorded at CP PublishEpoch / ZombiePublish for
    \* verifying NoPublishBeforeDurable and SafeReclaim — never used as a guard!)
    publishedWithFreeze,    \* Whether source was durably frozen when owner moved to target
    publishedFreezeSeq,     \* Source freeze seq F at the moment of publish (-1 if unpublished)
    publishedDestDurable,   \* Target's durable seq at the moment of publish

    \* Authoritative linearizable committed history & lease tracking
    committedHistory,       \* Seq of [op, seq, group, epoch, authGroup, authEpoch]
    issuedLeaseEpochs,      \* SUBSET (1..MaxEpoch): epochs with issued active leases
    acceptedLeasePairs      \* SUBSET ((1..MaxEpoch) \X (1..MaxEpoch)): <<leaseEpoch, cpEpoch>>

cpVars == <<ownerGroup, cpEpoch, targetGroup>>
coordVars == <<migPhase, coordCrashes>>
groupVars == <<groupTerm, groupGroupLSN, groupSeq, groupEpoch, groupOps, groupOutbox>>
srcVars == <<srcFrozen, frozenAt, frozenEpoch, everFrozenAt, srcReclaimed>>
migVars == <<snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled, destDurableSeq, destActive,
             inFlightPubs, publishedWithFreeze, publishedFreezeSeq, publishedDestDurable>>
histVars == <<committedHistory, issuedLeaseEpochs, acceptedLeasePairs>>

vars == <<ownerGroup, cpEpoch, targetGroup, migPhase, coordCrashes,
          groupTerm, groupGroupLSN, groupSeq, groupEpoch, groupOps, groupOutbox,
          srcFrozen, frozenAt, frozenEpoch, everFrozenAt, srcReclaimed,
          snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled, destDurableSeq, destActive,
          inFlightPubs, publishedWithFreeze, publishedFreezeSeq, publishedDestDurable,
          committedHistory, issuedLeaseEpochs, acceptedLeasePairs>>

-----------------------------------------------------------------------------
(* Helpers *)

HistoryRecord ==
    [op : 1..MaxWrites, seq : 1..MaxSeqVal, group : Groups,
     epoch : 1..MaxEpoch, authGroup : Groups, authEpoch : 1..MaxEpoch]

AllCommittedOps ==
    { committedHistory[i].op : i \in 1..Len(committedHistory) }

\* Ops present in `ops` whose committed PartitionSeq equals `s`.
OpsAtSeq(ops, s) ==
    { committedHistory[i].op : i \in
        { j \in 1..Len(committedHistory) :
            committedHistory[j].op \in ops /\ committedHistory[j].seq = s } }

\* Strictly group-local writability checks (no global CP peeking!).
\* Step 3 DurableFreeze is what prevents Src from accepting writes or leases
\* after Step 5 PublishEpoch or during post-freeze AbortPublishEpoch.
SrcLocallyWritable ==
    /\ ~srcReclaimed
    /\ groupEpoch["Src"] > 0
    /\ (~srcFrozen \/ BugStaleOwnerWrite)

DestLocallyWritable(t) ==
    /\ destAlive[t]
    /\ destActive[t]
    /\ groupEpoch[t] > 0

GroupLocallyWritable(g) ==
    IF g = "Src" THEN SrcLocallyWritable ELSE DestLocallyWritable(g)

\* Global liveness predicate: the current authoritative CP owner is unfrozen
\* and able to serve writes at cpEpoch.
PartitionWritable ==
    \/ (ownerGroup = "Src" /\ ~srcFrozen /\ ~srcReclaimed /\ groupEpoch["Src"] = cpEpoch)
    \/ (ownerGroup \in Targets /\ destAlive[ownerGroup] /\ destActive[ownerGroup] /\ groupEpoch[ownerGroup] = cpEpoch)

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ ownerGroup \in Groups
    /\ cpEpoch \in 1..MaxEpoch
    /\ targetGroup \in {"None"} \cup Targets
    /\ migPhase \in Phases
    /\ coordCrashes \in 0..MaxCoordCrashes
    /\ groupTerm \in [Groups -> 1..MaxTerm]
    /\ groupGroupLSN \in [Groups -> 0..MaxGroupLSN]
    /\ groupSeq \in [Groups -> 0..MaxSeqVal]
    /\ groupEpoch \in [Groups -> 0..MaxEpoch]
    /\ groupOps \in [Groups -> SUBSET (1..MaxWrites)]
    /\ groupOutbox \in [Groups -> SUBSET (1..MaxWrites)]
    /\ srcFrozen \in BOOLEAN
    /\ frozenAt \in 0..MaxWrites
    /\ frozenEpoch \in 0..MaxEpoch
    /\ everFrozenAt \in [1..MaxEpoch -> {-1} \cup (0..MaxWrites)]
    /\ srcReclaimed \in BOOLEAN
    /\ snapSeq \in 0..MaxWrites
    /\ snapOps \subseteq 1..MaxWrites
    /\ snapOutbox \subseteq 1..MaxWrites
    /\ destAlive \in [Targets -> BOOLEAN]
    /\ destSnapInstalled \in [Targets -> BOOLEAN]
    /\ destDurableSeq \in [Targets -> 0..MaxWrites]
    /\ destActive \in [Targets -> BOOLEAN]
    /\ inFlightPubs \subseteq (Targets \X (1..MaxEpoch))
    /\ publishedWithFreeze \in BOOLEAN
    /\ publishedFreezeSeq \in {-1} \cup (0..MaxWrites)
    /\ publishedDestDurable \in 0..MaxWrites
    /\ Len(committedHistory) <= MaxWrites
    /\ \A i \in 1..Len(committedHistory) : committedHistory[i] \in HistoryRecord
    /\ issuedLeaseEpochs \subseteq 1..MaxEpoch
    /\ acceptedLeasePairs \subseteq (1..MaxEpoch) \X (1..MaxEpoch)

Init ==
    /\ ownerGroup = "Src"
    /\ cpEpoch = 1
    /\ targetGroup = "None"
    /\ migPhase = "idle"
    /\ coordCrashes = 0
    /\ groupTerm = [g \in Groups |-> 1]
    /\ groupGroupLSN = [g \in Groups |-> IF g = "Src" THEN SrcInitGroupLSN ELSE 0]
    /\ groupSeq = [g \in Groups |-> 0]
    /\ groupEpoch = [g \in Groups |-> IF g = "Src" THEN 1 ELSE 0]
    /\ groupOps = [g \in Groups |-> {}]
    /\ groupOutbox = [g \in Groups |-> {}]
    /\ srcFrozen = FALSE
    /\ frozenAt = 0
    /\ frozenEpoch = 0
    /\ everFrozenAt = [e \in 1..MaxEpoch |-> -1]
    /\ srcReclaimed = FALSE
    /\ snapSeq = 0
    /\ snapOps = {}
    /\ snapOutbox = {}
    /\ destAlive = [t \in Targets |-> TRUE]
    /\ destSnapInstalled = [t \in Targets |-> FALSE]
    /\ destDurableSeq = [t \in Targets |-> 0]
    /\ destActive = [t \in Targets |-> FALSE]
    /\ inFlightPubs = {}
    /\ publishedWithFreeze = FALSE
    /\ publishedFreezeSeq = -1
    /\ publishedDestDurable = 0
    /\ committedHistory = <<>>
    /\ issuedLeaseEpochs = {}
    /\ acceptedLeasePairs = {}

-----------------------------------------------------------------------------
(* Client Writes & Leases — Strictly Group-Local Checks *)

\* Client write to Src guarded ONLY by Src's local state (unreclaimed, valid
\* local epoch, unfrozen — with BugStaleOwnerWrite bypassing the freeze fence).
ClientWriteSrc ==
    /\ Len(committedHistory) < MaxWrites
    /\ SrcLocallyWritable
    /\ LET opId == Len(committedHistory) + 1
           newSeq == groupSeq["Src"] + 1
           rec == [op |-> opId, seq |-> newSeq, group |-> "Src",
                   epoch |-> groupEpoch["Src"], authGroup |-> ownerGroup, authEpoch |-> cpEpoch]
       IN /\ groupSeq' = [groupSeq EXCEPT !["Src"] = newSeq]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT !["Src"] = @ + 1]
          /\ groupOps' = [groupOps EXCEPT !["Src"] = @ \cup {opId}]
          /\ groupOutbox' = [groupOutbox EXCEPT !["Src"] = @ \cup {opId}]
          /\ committedHistory' = Append(committedHistory, rec)
    /\ UNCHANGED <<cpVars, coordVars, groupTerm, groupEpoch, srcVars, migVars,
                   issuedLeaseEpochs, acceptedLeasePairs>>

\* Client write to destination group t guarded ONLY by t's local state
\* (alive, activated, valid local epoch — never peeking at global ownerGroup/cpEpoch).
ClientWriteDest(t) ==
    /\ t \in Targets
    /\ DestLocallyWritable(t)
    /\ Len(committedHistory) < MaxWrites
    /\ LET opId == Len(committedHistory) + 1
           newSeq == groupSeq[t] + 1
           rec == [op |-> opId, seq |-> newSeq, group |-> t,
                   epoch |-> groupEpoch[t], authGroup |-> ownerGroup, authEpoch |-> cpEpoch]
       IN /\ groupSeq' = [groupSeq EXCEPT ![t] = newSeq]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
          /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup {opId}]
          /\ groupOutbox' = [groupOutbox EXCEPT ![t] = @ \cup {opId}]
          /\ committedHistory' = Append(committedHistory, rec)
    /\ UNCHANGED <<cpVars, coordVars, groupTerm, groupEpoch, srcVars, migVars,
                   issuedLeaseEpochs, acceptedLeasePairs>>

\* Client acquires a lease on group g tagged with g's local OwnershipEpoch.
AcquireLease(g) ==
    /\ g \in Groups
    /\ GroupLocallyWritable(g)
    /\ groupEpoch[g] \notin issuedLeaseEpochs
    /\ issuedLeaseEpochs' = issuedLeaseEpochs \cup {groupEpoch[g]}
    /\ UNCHANGED <<cpVars, coordVars, groupVars, srcVars, migVars,
                   committedHistory, acceptedLeasePairs>>

\* Client sends a lease mutation carrying lease epoch `le` to group `g`.
\* Group `g` checks ONLY its own local writability and local groupEpoch[g]
\* (bypassing the epoch check only when BugStaleLeaseAccepted is TRUE).
\* Records <<le, cpEpoch>> in acceptedLeasePairs so StaleLeaseFenced verifies
\* that no group (neither stale Src nor active Dst) ever accepts le /= cpEpoch!
MutateLease(g, le) ==
    /\ g \in Groups
    /\ le \in issuedLeaseEpochs
    /\ GroupLocallyWritable(g)
    /\ (le = groupEpoch[g] \/ BugStaleLeaseAccepted)
    /\ <<le, cpEpoch>> \notin acceptedLeasePairs
    /\ acceptedLeasePairs' = acceptedLeasePairs \cup {<<le, cpEpoch>>}
    /\ UNCHANGED <<cpVars, coordVars, groupVars, srcVars, migVars,
                   committedHistory, issuedLeaseEpochs>>

-----------------------------------------------------------------------------
(* 7-Step Live Partition Migration Protocol *)

\* Step 1a — StartMigration:
\* Control plane durably registers migration intent (targetGroup' = t) before
\* snapshot install begins (allowing CoordinatorCrash and DestDeath in between).
\* Supports initial migration to Dst1 and post-abort retry migration to Dst2.
StartMigration(t) ==
    /\ ownerGroup = "Src"
    /\ targetGroup = "None"
    /\ ~srcFrozen /\ ~srcReclaimed
    /\ cpEpoch < MaxEpoch
    /\ \/ (migPhase = "idle" /\ t = "Dst1" /\ destAlive["Dst1"])
       \/ (migPhase = "aborted" /\ t = "Dst2" /\ destAlive["Dst2"] /\ ~destSnapInstalled["Dst2"])
    /\ targetGroup' = t
    /\ migPhase' = "preparing"
    /\ UNCHANGED <<ownerGroup, cpEpoch, coordCrashes, groupVars, srcVars, migVars, histVars>>

\* Step 1b — InstallInitialSnapshot:
\* Source captures consistent snapshot at PartitionSeq = S (including hot state
\* and all pending durable outbox intents at S) and installs it on targetGroup.
InstallInitialSnapshot ==
    /\ ownerGroup = "Src"
    /\ migPhase = "preparing"
    /\ targetGroup \in Targets
    /\ ~srcFrozen /\ ~srcReclaimed
    /\ LET t == targetGroup
       IN /\ destAlive[t]
          /\ ~destSnapInstalled[t]
          /\ LET s == groupSeq["Src"]
                 ops == groupOps["Src"]
                 ob == groupOutbox["Src"]
             IN /\ migPhase' = "snapshotted"
                /\ snapSeq' = s
                /\ snapOps' = ops
                /\ snapOutbox' = ob
                /\ destSnapInstalled' = [destSnapInstalled EXCEPT ![t] = TRUE]
                /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = s]
                /\ groupOps' = [groupOps EXCEPT ![t] = ops]
                /\ groupOutbox' = [groupOutbox EXCEPT ![t] = IF BugLostOutboxIntent THEN {} ELSE ob]
                /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupSeq, groupEpoch,
                   srcVars, destAlive, destActive, inFlightPubs,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Step 2 — StreamTail:
\* Source streams committed mutations (S, curSeq] to active target; target
\* durably installs them, advancing its independent GroupLSN while preserving
\* PartitionSeq and pending durable outbox intents.
StreamTail ==
    /\ ownerGroup = "Src"
    /\ migPhase \in {"snapshotted", "streaming"}
    /\ targetGroup \in Targets
    /\ LET t == targetGroup
       IN /\ destAlive[t]
          /\ destSnapInstalled[t]
          /\ destDurableSeq[t] < groupSeq["Src"]
          /\ LET nextSeq == destDurableSeq[t] + 1
                 newOps == OpsAtSeq(groupOps["Src"], nextSeq)
                 newOb == OpsAtSeq(groupOutbox["Src"], nextSeq)
             IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = nextSeq]
                /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup newOps]
                /\ groupOutbox' = [groupOutbox EXCEPT ![t] =
                        IF BugLostOutboxIntent THEN @ ELSE @ \cup newOb]
                /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
                /\ migPhase' = "streaming"
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupSeq, groupEpoch,
                   srcVars, snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled,
                   destActive, inFlightPubs,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Step 3 — DurableFreeze:
\* Source commits a durable freeze WAL record at PartitionSeq = F for cpEpoch,
\* rejecting all new writes/leases on source in cpEpoch (surviving failover).
DurableFreeze ==
    /\ ownerGroup = "Src"
    /\ migPhase \in {"snapshotted", "streaming"}
    /\ targetGroup \in Targets
    /\ destAlive[targetGroup]
    /\ ~srcFrozen /\ ~srcReclaimed
    /\ LET f == groupSeq["Src"]
       IN /\ srcFrozen' = TRUE
          /\ frozenAt' = f
          /\ frozenEpoch' = cpEpoch
          /\ everFrozenAt' = [everFrozenAt EXCEPT ![cpEpoch] = f]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT !["Src"] = @ + 1]
          /\ migPhase' = "frozen"
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupSeq, groupEpoch, groupOps, groupOutbox,
                   srcReclaimed, migVars, histVars>>

\* Step 4a — InstallFrozenTailStep:
\* Target durably installs remaining frozen tail mutations & outbox intents up to F.
InstallFrozenTailStep ==
    /\ ownerGroup = "Src"
    /\ migPhase = "frozen"
    /\ srcFrozen /\ frozenEpoch = cpEpoch
    /\ targetGroup \in Targets
    /\ LET t == targetGroup
       IN /\ destAlive[t]
          /\ destSnapInstalled[t]
          /\ destDurableSeq[t] < frozenAt
          /\ LET nextSeq == destDurableSeq[t] + 1
                 newOps == OpsAtSeq(groupOps["Src"], nextSeq)
                 newOb == OpsAtSeq(groupOutbox["Src"], nextSeq)
             IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = nextSeq]
                /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup newOps]
                /\ groupOutbox' = [groupOutbox EXCEPT ![t] =
                        IF BugLostOutboxIntent THEN @ ELSE @ \cup newOb]
                /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, coordVars, groupTerm, groupSeq, groupEpoch,
                   srcVars, snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled,
                   destActive, inFlightPubs,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Step 4b — VerifyDestDurable:
\* Coordinator verifies target is durable through F and sends Step 5 PublishEpoch
\* CAS command <<t, cpEpoch>> into the persistent inFlightPubs channel.
VerifyDestDurable ==
    /\ ownerGroup = "Src"
    /\ targetGroup \in Targets
    /\ LET t == targetGroup
       IN /\ destAlive[t]
          /\ destSnapInstalled[t]
          /\ \/ (migPhase = "frozen" /\ srcFrozen /\ frozenEpoch = cpEpoch /\ destDurableSeq[t] = frozenAt)
             \/ (BugSkipFreeze /\ migPhase \in {"snapshotted", "streaming"} /\ destDurableSeq[t] = groupSeq["Src"])
             \/ (BugPublishBeforeDestDurable /\ migPhase = "frozen" /\ srcFrozen /\ frozenEpoch = cpEpoch /\ destDurableSeq[t] < frozenAt)
          /\ migPhase' = "dest_ready"
          /\ inFlightPubs' = inFlightPubs \cup {<<t, cpEpoch>>}
    /\ UNCHANGED <<cpVars, coordCrashes, groupVars, srcVars,
                   snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled,
                   destDurableSeq, destActive,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Step 5 — PublishEpoch:
\* Control plane atomically publishes (ownerGroup' = t, cpEpoch' = cpEpoch + 1)
\* strictly on CP state + Step 4 prepared evidence in inFlightPubs.
\* CP NEVER peeks at live Src freeze state or live Dst durability!
PublishEpoch(t) ==
    /\ t \in Targets
    /\ ownerGroup = "Src"
    /\ targetGroup = t
    /\ destAlive[t]
    /\ migPhase = "dest_ready"
    /\ <<t, cpEpoch>> \in inFlightPubs
    /\ cpEpoch < MaxEpoch
    /\ ownerGroup' = t
    /\ cpEpoch' = cpEpoch + 1
    /\ migPhase' = "published"
    \* Ghost snapshot of live state at publish time (checked by invariants only)
    /\ publishedWithFreeze' = srcFrozen
    /\ publishedFreezeSeq' = IF srcFrozen THEN frozenAt ELSE groupSeq["Src"]
    /\ publishedDestDurable' = destDurableSeq[t]
    /\ UNCHANGED <<targetGroup, coordCrashes, groupVars, srcVars,
                   snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled,
                   destDurableSeq, destActive, inFlightPubs, histVars>>

\* Step 6 — ActivateDest:
\* Destination activates at new cpEpoch, continuing PartitionSeq strictly
\* monotonically from F (so next write is F + 1) independent of GroupLSN.
ActivateDest ==
    /\ migPhase = "published"
    /\ ownerGroup \in Targets
    /\ LET t == ownerGroup
       IN /\ destAlive[t]
          /\ ~destActive[t]
          /\ destActive' = [destActive EXCEPT ![t] = TRUE]
          /\ groupEpoch' = [groupEpoch EXCEPT ![t] = cpEpoch]
          /\ groupSeq' = [groupSeq EXCEPT ![t] =
                IF BugSeqResetToGroupLSN THEN groupGroupLSN[t] ELSE destDurableSeq[t]]
          /\ migPhase' = "active"
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupGroupLSN, groupOps, groupOutbox,
                   srcVars, snapSeq, snapOps, snapOutbox, destAlive, destSnapInstalled,
                   destDurableSeq, inFlightPubs,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Step 7 — ReclaimSource:
\* Reclaim source partition data ONLY after Step 5 (owner moved to target)
\* and Step 6 (target activated).
ReclaimSource ==
    /\ ~srcReclaimed
    /\ \/ (migPhase = "active" /\ ownerGroup \in Targets /\ destActive[ownerGroup])
       \/ (BugEarlyReclaim /\ migPhase \in {"frozen", "dest_ready", "published"})
    /\ srcReclaimed' = TRUE
    /\ groupOps' = [groupOps EXCEPT !["Src"] = {}]
    /\ groupOutbox' = [groupOutbox EXCEPT !["Src"] = {}]
    /\ migPhase' = IF migPhase = "active" THEN "reclaimed" ELSE migPhase
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupGroupLSN, groupSeq, groupEpoch,
                   srcFrozen, frozenAt, frozenEpoch, everFrozenAt, migVars, histVars>>

-----------------------------------------------------------------------------
(* Destination Death & Recovery Paths (Cancel / Abort / Retarget) *)

\* Permanent destination death between Step 1a..4 (including between
\* StartMigration & InstallInitialSnapshot, and after Step 3 Freeze before Step 5).
DestDeath(t) ==
    /\ t \in Targets
    /\ ownerGroup = "Src"
    /\ targetGroup = t
    /\ destAlive[t]
    /\ migPhase \in {"preparing", "snapshotted", "streaming", "frozen", "dest_ready"}
    /\ destAlive' = [destAlive EXCEPT ![t] = FALSE]
    /\ UNCHANGED <<cpVars, coordVars, groupVars, srcVars,
                   snapSeq, snapOps, snapOutbox, destSnapInstalled, destDurableSeq, destActive,
                   inFlightPubs,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

\* Pre-freeze destination death recovery:
\* Src was never frozen and no Step 4 publish command exists for this attempt,
\* so CP clears targetGroup cleanly at the current cpEpoch (never bumping cpEpoch
\* while Src is unfrozen!).
CancelPreFreezeMigration ==
    /\ ownerGroup = "Src"
    /\ targetGroup \in Targets
    /\ ~destAlive[targetGroup]
    /\ ~srcFrozen
    /\ migPhase \in {"preparing", "snapshotted", "streaming"}
    /\ targetGroup' = "None"
    /\ migPhase' = "aborted"
    /\ UNCHANGED <<ownerGroup, cpEpoch, coordCrashes, groupVars, srcVars, migVars, histVars>>

\* Post-freeze Abort Step 1 (Control Plane) — AbortPublishEpoch:
\* Destination died after Step 3 Freeze before Step 5 Publish.
\* CP bumps cpEpoch (unless BugAbortWithoutEpochBump) to fence inFlightPubs
\* and stale leases, clears targetGroup, and enters "aborting" while Src stays
\* durably frozen.
AbortPublishEpoch ==
    /\ ownerGroup = "Src"
    /\ targetGroup \in Targets
    /\ ~destAlive[targetGroup]
    /\ srcFrozen /\ frozenEpoch = cpEpoch
    /\ migPhase \in {"frozen", "dest_ready"}
    /\ cpEpoch < MaxEpoch
    /\ cpEpoch' = IF BugAbortWithoutEpochBump THEN cpEpoch ELSE cpEpoch + 1
    /\ targetGroup' = "None"
    /\ migPhase' = "aborting"
    /\ UNCHANGED <<ownerGroup, coordCrashes, groupVars, srcVars, migVars, histVars>>

\* Post-freeze Abort Step 2 (Source) — AbortUnfreezeSource:
\* Source commits durable unfreeze + new cpEpoch record in its WAL, clearing
\* frozenAt and resuming writes from F + 1 at cpEpoch.
AbortUnfreezeSource ==
    /\ ownerGroup = "Src"
    /\ targetGroup = "None"
    /\ migPhase = "aborting"
    /\ srcFrozen
    /\ ~srcReclaimed
    /\ groupEpoch' = [groupEpoch EXCEPT !["Src"] = cpEpoch]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT !["Src"] = @ + 1]
    /\ srcFrozen' = FALSE
    /\ frozenAt' = 0
    /\ frozenEpoch' = 0
    /\ migPhase' = "aborted"
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupSeq, groupOps, groupOutbox,
                   everFrozenAt, srcReclaimed, migVars, histVars>>

\* Delayed/in-flight Step 5 PublishEpoch CAS <<t, ep>> from persistent
\* inFlightPubs arrives at CP after an abort cleared targetGroup (e.g. a
\* partitioned zombie Dst reconnects).
\* In the clean protocol, AbortPublishEpoch bumped cpEpoch > ep so ep = cpEpoch
\* is FALSE (fenced!). Under BugAbortWithoutEpochBump, cpEpoch = ep still holds,
\* so the zombie publish succeeds and loses post-abort writes on Src.
ZombiePublish(t, ep) ==
    /\ <<t, ep>> \in inFlightPubs
    /\ ownerGroup = "Src"
    /\ targetGroup = "None"
    /\ ep = cpEpoch
    /\ cpEpoch < MaxEpoch
    /\ ownerGroup' = t
    /\ cpEpoch' = cpEpoch + 1
    /\ targetGroup' = t
    /\ destAlive' = [destAlive EXCEPT ![t] = TRUE]
    /\ migPhase' = "published"
    /\ publishedWithFreeze' = srcFrozen
    /\ publishedFreezeSeq' = IF srcFrozen THEN frozenAt ELSE groupSeq["Src"]
    /\ publishedDestDurable' = destDurableSeq[t]
    /\ UNCHANGED <<coordCrashes, groupVars, srcVars,
                   snapSeq, snapOps, snapOutbox, destSnapInstalled,
                   destDurableSeq, destActive, inFlightPubs, histVars>>

\* Recovery Path 2 — RetargetMigration:
\* After Step 3 Freeze + Dst1 permanent death, switch target directly to Dst2
\* from frozen source at F (inFlightPubs is NOT cleared; targetGroup = "Dst2"
\* fences any prior <<"Dst1", ep>> inFlightPubs entry).
RetargetMigration ==
    /\ ownerGroup = "Src"
    /\ targetGroup = "Dst1"
    /\ ~destAlive["Dst1"]
    /\ destAlive["Dst2"]
    /\ srcFrozen /\ frozenEpoch = cpEpoch
    /\ migPhase \in {"frozen", "dest_ready"}
    /\ targetGroup' = "Dst2"
    /\ migPhase' = "frozen"
    /\ UNCHANGED <<ownerGroup, cpEpoch, coordCrashes, groupVars, srcVars, migVars, histVars>>

\* Install snapshot cut S onto re-targeted Dst2 while source remains frozen at F.
\* Clean protocol stays in "frozen" so Step 4 installs the frozen tail (S, F]
\* and runs VerifyDestDurable; BugRetargetSkipsTail mistakenly marks Dst2
\* "dest_ready" and emits <<"Dst2", cpEpoch>> into inFlightPubs without (S, F].
RetargetInstallSnapshot ==
    /\ ownerGroup = "Src"
    /\ targetGroup = "Dst2"
    /\ destAlive["Dst2"]
    /\ ~destSnapInstalled["Dst2"]
    /\ srcFrozen /\ frozenEpoch = cpEpoch
    /\ migPhase = "frozen"
    /\ destSnapInstalled' = [destSnapInstalled EXCEPT !["Dst2"] = TRUE]
    /\ destDurableSeq' = [destDurableSeq EXCEPT !["Dst2"] = snapSeq]
    /\ groupOps' = [groupOps EXCEPT !["Dst2"] = snapOps]
    /\ groupOutbox' = [groupOutbox EXCEPT !["Dst2"] =
            IF BugLostOutboxIntent THEN {} ELSE snapOutbox]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT !["Dst2"] = @ + 1]
    /\ migPhase' = IF BugRetargetSkipsTail THEN "dest_ready" ELSE "frozen"
    /\ inFlightPubs' = IF BugRetargetSkipsTail
                       THEN inFlightPubs \cup {<<"Dst2", cpEpoch>>}
                       ELSE inFlightPubs
    /\ UNCHANGED <<cpVars, coordCrashes, groupTerm, groupSeq, groupEpoch,
                   srcVars, snapSeq, snapOps, snapOutbox, destAlive, destActive,
                   publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, histVars>>

-----------------------------------------------------------------------------
(* Primary Failovers & Coordinator Crash/Recovery *)

\* Source primary crashes and elects new primary at srcTerm + 1.
\* Allowed in every unreclaimed phase (including "frozen" and "aborting").
\* Correct protocol recovers durable freeze F and all committed records <= F
\* from WAL; BugFreezeLostOnFailover drops the freeze state on failover!
SourceFailover ==
    /\ groupTerm["Src"] < MaxTerm
    /\ ~srcReclaimed
    /\ groupTerm' = [groupTerm EXCEPT !["Src"] = @ + 1]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT !["Src"] = @ + 1]
    /\ IF BugFreezeLostOnFailover /\ srcFrozen
       THEN /\ srcFrozen' = FALSE
            /\ frozenAt' = 0
            /\ frozenEpoch' = 0
       ELSE UNCHANGED <<srcFrozen, frozenAt, frozenEpoch>>
    /\ UNCHANGED <<cpVars, coordVars, groupSeq, groupEpoch, groupOps, groupOutbox,
                   everFrozenAt, srcReclaimed, migVars, histVars>>

\* Destination primary crashes and elects new primary at dstTerm + 1,
\* preserving all durable snapshot/tail/activation state while advancing
\* its physical GroupLSN independently of PartitionSeq.
DestFailover(t) ==
    /\ t \in Targets
    /\ (t = targetGroup \/ t = ownerGroup)
    /\ destAlive[t]
    /\ groupTerm[t] < MaxTerm
    /\ groupTerm' = [groupTerm EXCEPT ![t] = @ + 1]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, coordVars, groupSeq, groupEpoch, groupOps, groupOutbox,
                   srcVars, migVars, histVars>>

\* Coordinator / control-plane worker crashes between any two steps
\* (including "preparing", "frozen", "dest_ready", "published", "active", "aborting").
CoordinatorCrash ==
    /\ coordCrashes < MaxCoordCrashes
    /\ migPhase \notin {"idle", "reclaimed", "aborted", "recovering"}
    /\ coordCrashes' = coordCrashes + 1
    /\ migPhase' = "recovering"
    /\ UNCHANGED <<cpVars, groupVars, srcVars, migVars, histVars>>

\* Coordinator restarts and reconstructs phase strictly from durable state:
\*   - NEVER peeks at a dead destination's destSnapInstalled / destDurableSeq
\*   - NEVER skips VerifyDestDurable straight to "dest_ready"
\*   - ALWAYS recovers to "aborting" if CP cleared targetGroup while Src is
\*     still durably frozen (preventing post-abort crash wedge!)
CoordinatorRecover ==
    /\ migPhase = "recovering"
    /\ migPhase' =
        IF srcReclaimed THEN "reclaimed"
        ELSE IF ownerGroup \in Targets THEN
            IF destActive[ownerGroup] THEN "active" ELSE "published"
        ELSE IF targetGroup = "None" THEN
            IF srcFrozen THEN "aborting"
            ELSE IF cpEpoch > 1 \/ ~destAlive["Dst1"] THEN "aborted"
            ELSE "idle"
        ELSE IF srcFrozen /\ frozenEpoch = cpEpoch THEN
            "frozen"
        ELSE IF ~destAlive[targetGroup] THEN
            "preparing"
        ELSE IF destSnapInstalled[targetGroup] THEN
            "snapshotted"
        ELSE
            "preparing"
    /\ UNCHANGED <<cpVars, coordCrashes, groupVars, srcVars, migVars, histVars>>

\* Quiescent terminal step (only enabled when the partition is unfrozen,
\* writable, and migration reached a terminal outcome with all writes done).
\* Deadlock freedom therefore proves no reachable state can ever wedge!
Done ==
    /\ PartitionWritable
    /\ migPhase \in {"reclaimed", "aborted"}
    /\ Len(committedHistory) = MaxWrites
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation & Specifications *)

ProgressActions ==
    \/ \E t \in Targets : StartMigration(t)
    \/ InstallInitialSnapshot
    \/ StreamTail
    \/ DurableFreeze
    \/ InstallFrozenTailStep
    \/ VerifyDestDurable
    \/ \E t \in Targets : PublishEpoch(t)
    \/ ActivateDest
    \/ ReclaimSource
    \/ CancelPreFreezeMigration
    \/ AbortPublishEpoch
    \/ AbortUnfreezeSource
    \/ RetargetMigration
    \/ RetargetInstallSnapshot
    \/ CoordinatorRecover

Next ==
    \/ ClientWriteSrc
    \/ \E t \in Targets : ClientWriteDest(t)
    \/ \E g \in Groups : AcquireLease(g)
    \/ \E g \in Groups, le \in 1..MaxEpoch : MutateLease(g, le)
    \/ \E t \in Targets : StartMigration(t)
    \/ InstallInitialSnapshot
    \/ StreamTail
    \/ DurableFreeze
    \/ InstallFrozenTailStep
    \/ VerifyDestDurable
    \/ \E t \in Targets : PublishEpoch(t)
    \/ ActivateDest
    \/ ReclaimSource
    \/ \E t \in Targets : DestDeath(t)
    \/ CancelPreFreezeMigration
    \/ AbortPublishEpoch
    \/ AbortUnfreezeSource
    \/ \E t \in Targets, ep \in 1..MaxEpoch : ZombiePublish(t, ep)
    \/ RetargetMigration
    \/ RetargetInstallSnapshot
    \/ SourceFailover
    \/ \E t \in Targets : DestFailover(t)
    \/ CoordinatorCrash
    \/ CoordinatorRecover
    \/ Done

Spec == Init /\ [][Next]_vars

LivenessSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ WF_vars(ProgressActions)

-----------------------------------------------------------------------------
(* Safety Invariants *)

\* At most one group can commit mutations in any OwnershipEpoch, and no stale
\* non-authoritative group ever commits a mutation.
SingleAuthoritativeOwner ==
    /\ \A i, j \in 1..Len(committedHistory) :
        committedHistory[i].epoch = committedHistory[j].epoch =>
            committedHistory[i].group = committedHistory[j].group
    /\ \A i \in 1..Len(committedHistory) :
        /\ committedHistory[i].group = committedHistory[i].authGroup
        /\ committedHistory[i].epoch = committedHistory[i].authEpoch

\* Committed PartitionSeq is strictly monotonic with zero gaps and zero reuse
\* across migration, abort, and re-target (even when dstGroupLSN < srcGroupLSN).
MonotonicPartitionSeq ==
    \A i \in 1..Len(committedHistory) :
        committedHistory[i].seq = i

\* Every committed write <= F (and after cutover/abort) is durably present on
\* the current authoritative owner.
NoLostCommittedWrites ==
    AllCommittedOps \subseteq groupOps[ownerGroup]

\* Every pending durable outbox intent committed <= F (and after cutover/abort)
\* exists on the current authoritative owner upon Step 5/6 cutover.
OutboxIntentsPreserved ==
    AllCommittedOps \subseteq groupOutbox[ownerGroup]

\* Once durably frozen at F in epoch E, source never commits > F in that same
\* epoch E, even across source primary failover or abort.
FreezeDurabilityAcrossFailover ==
    \A i \in 1..Len(committedHistory) :
        LET w == committedHistory[i]
        IN (w.group = "Src" /\ everFrozenAt[w.epoch] >= 0) =>
            w.seq <= everFrozenAt[w.epoch]

\* Control plane never publishes a destination as owner unless source was
\* durably frozen at F and destination was durable through F.
NoPublishBeforeDurable ==
    ownerGroup \in Targets =>
        /\ publishedWithFreeze
        /\ publishedFreezeSeq >= 0
        /\ publishedDestDurable >= publishedFreezeSeq
        /\ destDurableSeq[ownerGroup] >= publishedFreezeSeq

\* No lease mutation carrying epoch /= cpEpoch is ever accepted by any group.
StaleLeaseFenced ==
    \A p \in acceptedLeasePairs : p[1] = p[2]

\* Source data is never reclaimed while source is still owner or before the
\* destination has activated with durable state >= F.
SafeReclaim ==
    srcReclaimed =>
        /\ ownerGroup \in Targets
        /\ destActive[ownerGroup]
        /\ publishedWithFreeze
        /\ publishedFreezeSeq >= 0
        /\ destDurableSeq[ownerGroup] >= publishedFreezeSeq

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Once frozen at Step 3, the partition ALWAYS eventually recovers to an
\* unfrozen writable state (via normal cutover, two-phase AbortMigration,
\* or RetargetMigration).
NoPermanentWedge ==
    [](srcFrozen => <>PartitionWritable)

\* Every migration eventually reaches a clean writable terminal outcome.
EventuallyResolved ==
    <>(PartitionWritable /\ migPhase \in {"reclaimed", "aborted"})

=============================================================================
