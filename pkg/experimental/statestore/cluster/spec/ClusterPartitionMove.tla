------------------------- MODULE ClusterPartitionMove -------------------------
EXTENDS Integers, Sequences, FiniteSets

(*
 * Formal specification of the 7-step live partition migration protocol
 * (Plan 015 Phase 1.1), hardened against multi-hop moves, replication log
 * truncation, delayed control commands, concrete lease handles + redirects,
 * decoupled outbox retirement watermarks, linearizable reads, and dead-
 * published-destination recovery:
 *
 *   1. Multi-hop moves across generalized replication groups (G1, G2, G3),
 *      including G1 -> G2 -> G1 (returning to a former reclaimed owner at a
 *      higher OwnershipEpoch) and G1 -> G2 -> G3.
 *   2. Per-group replicated log with uncommitted write & freeze entries,
 *      quorum commit steps, and failover truncation on groupTerm[g] advance.
 *   3. Persistent delayed network command sets (freezeCmds, unfreezeCmds,
 *      inFlightPubs) checked against local groupEpoch / CP epoch CAS.
 *   4. Concrete lease handles <<leaseID, grantedEpoch>> with grantedEpoch <=
 *      groupEpoch[g] so live in-flight leases survive migration and Step 6
 *      redirect to the new owner while ghost/unissued handles, lagging-group
 *      future-epoch requests, and stale/frozen-owner mutations are rejected.
 *   5. Decoupled outbox pending intents & monotonic durable RetiredThroughOpID
 *      watermark, allowing delivery & retirement after snapshot S before
 *      freeze F without re-delivery or lost unretired intents across cutover.
 *   6. LinearizableRead(g) proving frozen/stale groups never serve stale reads.
 *   7. PublishEpoch(t) without live destination-health peeking, plus
 *      RecoverDeadPublishedDest recovering safely from the retained unreclaimed
 *      frozen source at cpEpoch + 1 (making SafeReclaim non-tautological).
 *   8. Recurring liveness: Every started migration attempt resolves back to
 *      migPhase = "idle" /\ PartitionWritable, and no freeze ever wedges.
 *)

CONSTANTS
    MaxWrites,
    MaxMoves,
    MaxEpoch,
    MaxTerm,
    MaxFailovers,
    MaxDeaths,
    MaxCoordCrashes,
    MaxLeases,
    SrcInitGroupLSN,
    \* Negative control bug switches (all FALSE in clean configs)
    BugSkipFreeze,
    BugFreezeLostOnFailover,
    BugUncommittedFreezeAck,
    BugStreamUncommittedTail,
    BugPublishBeforeDestDurable,
    BugStaleOwnerWrite,
    BugStaleLeaseAccepted,
    BugGhostLeaseAccepted,
    BugSeqResetToGroupLSN,
    BugEarlyReclaim,
    BugAbortWithoutEpochBump,
    BugRetargetSkipsTail,
    BugLostOutboxIntent,
    BugLostOutboxRetire,
    BugLateUnfreeze,
    BugLateFreeze,
    BugStaleReadOnFrozenSource,
    BugUnfencedLateActivate

ASSUME MaxEpoch >= 1 + MaxMoves + MaxDeaths

Groups == {"G1", "G2", "G3"}
MaxGroupLSN == SrcInitGroupLSN + (3 * MaxWrites) + MaxTerm + (3 * MaxMoves) + 6
MaxSeqVal == MaxGroupLSN + MaxWrites
Phases == {
    "idle", "preparing", "snapshotted", "streaming", "freezing",
    "frozen", "dest_ready", "published", "active", "aborting", "recovering"
}
FreezeStates == {"none", "appended", "committed"}
NoWrite == [op |-> 0, seq |-> 0, epoch |-> 0]
AllLeaseHandles == (1..MaxLeases) \X (1..MaxEpoch)

VARIABLES
    \* Control plane durable state
    ownerGroup,             \* Current authoritative replication group
    cpEpoch,                \* OwnershipEpoch published in control plane (starts at 1)
    srcGroup,               \* Durable migration source ("None" when idle)
    targetGroup,            \* Durable migration target ("None" when idle/aborting)
    cpFreezeSent,           \* Durable CP flag: Step 3 FreezeCmd has been issued for current attempt
    cpOwnerActivated,       \* Whether current ownerGroup has acked Step 6 activation

    \* Coordinator volatile state (reconstructed from durable state on crash)
    migPhase,               \* Current migration step / phase
    movesStarted,           \* Bounded count of started migration attempts
    coordCrashes,           \* Bounded count of coordinator crashes
    failoversSoFar,         \* Bounded count of primary failovers across groups
    deathsSoFar,            \* Bounded count of permanent group deaths

    \* Per-group replication, log, and storage state
    groupAlive,             \* [Groups -> BOOLEAN] whether group is alive
    groupActive,            \* [Groups -> BOOLEAN] whether group is locally active owner
    groupReclaimed,         \* [Groups -> BOOLEAN] whether group data has been reclaimed
    groupTerm,              \* [Groups -> 1..MaxTerm] PacificA replication term
    groupGroupLSN,          \* [Groups -> 0..MaxGroupLSN] independent physical WAL LSN
    groupCommittedSeq,      \* [Groups -> 0..MaxSeqVal] highest quorum-committed PartitionSeq
    groupPendingWrite,      \* [Groups -> PendingWriteDomain] uncommitted write in local log
    groupEpoch,             \* [Groups -> 0..MaxEpoch] group's local OwnershipEpoch
    groupOps,               \* [Groups -> SUBSET (1..MaxWrites)] durable committed hot writes
    groupPendingOutbox,     \* [Groups -> SUBSET (1..MaxWrites)] durable unretired outbox intents
    groupRetiredThrough,    \* [Groups -> 0..MaxWrites] durable monotonic RetiredThroughOpID
    groupLeases,            \* [Groups -> SUBSET AllLeaseHandles] durable live lease handles

    \* Per-group freeze state (uncommitted "appended" vs quorum-"committed")
    groupFreezeState,       \* [Groups -> FreezeStates]
    groupFrozenAt,          \* [Groups -> 0..MaxWrites]
    groupFrozenEpoch,       \* [Groups -> 0..MaxEpoch]
    everFrozenAt,           \* Ghost: [1..MaxEpoch -> {-1} \cup (0..MaxWrites)]

    \* Snapshot & destination migration durability state
    snapSeq,                \* Step 1 snapshot cut S
    snapOps,                \* Hot writes captured in snapshot S
    snapPendingOutbox,      \* Unretired outbox intents captured in snapshot S
    snapRetiredThrough,     \* RetiredThroughOpID captured in snapshot S
    snapLeases,             \* Live lease handles captured in snapshot S
    destSnapInstalled,      \* [Groups -> BOOLEAN] snapshot installed for current attempt
    destDurableSeq,         \* [Groups -> 0..MaxWrites] highest durable PartitionSeq on target

    \* Persistent delayed network message channels (never cleared on abort/retarget!)
    freezeCmds,             \* SUBSET (Groups \X (1..MaxEpoch))
    unfreezeCmds,           \* SUBSET (Groups \X (1..MaxEpoch) \X (1..MaxEpoch))
    inFlightPubs,           \* SUBSET (Groups \X (1..MaxEpoch))
    activateCmds,           \* SUBSET (Groups \X (1..MaxEpoch))
    zombiePubRejected,      \* Witness proving delayed ZombiePublish CAS rejection fires

    \* Ghost publish metadata (recorded at CP publish for invariants only)
    publishedWithFreeze,    \* Whether srcGroup had quorum-committed freeze at publish
    publishedFreezeSeq,     \* Freeze seq F at publish (-1 if unpublished)
    publishedDestDurable,   \* Target durable seq at publish
    publishedDestRetired,   \* Target RetiredThroughOpID at publish
    publishedSrcRetired,    \* Source RetiredThroughOpID at publish

    \* Authoritative linearizable history, outbox oracle, leases & read oracle
    nextOp,                 \* Next unique client write ID (1..MaxWrites+1)
    committedHistory,       \* Seq of committed mutation records
    globalRetiredThrough,   \* Highest RetiredThroughOpID ever committed on any owner
    retiredOps,             \* SUBSET (1..MaxWrites): all opIDs ever retired
    doubleDelivered,        \* TRUE if a retired outbox intent was ever re-delivered
    issuedLeases,           \* SUBSET AllLeaseHandles: globally issued concrete leases
    badLeaseOpObserved,     \* TRUE if any unissued/stale/wrong-epoch lease mutation succeeded
    redirectedLeaseMutated, \* Witness that Step 6 cross-epoch lease redirect succeeded
    staleReadObserved       \* TRUE if LinearizableRead ever returned stale state

cpVars == <<ownerGroup, cpEpoch, srcGroup, targetGroup, cpFreezeSent, cpOwnerActivated>>
coordVars == <<migPhase, movesStarted, coordCrashes, failoversSoFar, deathsSoFar>>
groupBaseVars == <<groupAlive, groupActive, groupReclaimed, groupTerm, groupGroupLSN,
                   groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases>>
freezeVars == <<groupFreezeState, groupFrozenAt, groupFrozenEpoch, everFrozenAt>>
snapVars == <<snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
              destSnapInstalled, destDurableSeq>>
netVars == <<freezeCmds, unfreezeCmds, inFlightPubs, activateCmds, zombiePubRejected>>
pubGhostVars == <<publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, publishedDestRetired, publishedSrcRetired>>
oracleVars == <<nextOp, committedHistory, globalRetiredThrough, retiredOps, doubleDelivered,
                issuedLeases, badLeaseOpObserved, redirectedLeaseMutated, staleReadObserved>>

vars == <<ownerGroup, cpEpoch, srcGroup, targetGroup, cpFreezeSent, cpOwnerActivated,
          migPhase, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
          groupAlive, groupActive, groupReclaimed, groupTerm, groupGroupLSN,
          groupCommittedSeq, groupPendingWrite, groupEpoch,
          groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases,
          groupFreezeState, groupFrozenAt, groupFrozenEpoch, everFrozenAt,
          snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
          destSnapInstalled, destDurableSeq,
          freezeCmds, unfreezeCmds, inFlightPubs, activateCmds, zombiePubRejected,
          publishedWithFreeze, publishedFreezeSeq, publishedDestDurable, publishedDestRetired, publishedSrcRetired,
          nextOp, committedHistory, globalRetiredThrough, retiredOps, doubleDelivered,
          issuedLeases, badLeaseOpObserved, redirectedLeaseMutated, staleReadObserved>>

-----------------------------------------------------------------------------
(* Helpers *)

PendingWriteDomain ==
    {NoWrite} \cup [op : 1..MaxWrites, seq : 1..MaxSeqVal, epoch : 1..MaxEpoch]

HistoryRecord ==
    [op : 1..MaxWrites, seq : 1..MaxSeqVal, group : Groups,
     epoch : 1..MaxEpoch, authGroup : Groups, authEpoch : 1..MaxEpoch]

ValidLeaseOp(g, l) ==
    /\ l \in issuedLeases
    /\ l[2] <= groupEpoch[g]
    /\ g = ownerGroup
    /\ groupEpoch[g] = cpEpoch

\* Canonical reset of per-attempt snapshot & ghost-publish fields on return to "idle".
ResetAttemptSnapAndPub ==
    /\ snapSeq' = 0
    /\ snapOps' = {}
    /\ snapPendingOutbox' = {}
    /\ snapRetiredThrough' = 0
    /\ snapLeases' = {}
    /\ destSnapInstalled' = [g \in Groups |-> FALSE]
    /\ publishedWithFreeze' = FALSE
    /\ publishedFreezeSeq' = -1
    /\ publishedDestDurable' = 0
    /\ publishedDestRetired' = 0
    /\ publishedSrcRetired' = 0

AllCommittedOps ==
    { committedHistory[i].op : i \in 1..Len(committedHistory) }

OpsAtSeq(ops, s) ==
    { committedHistory[i].op : i \in
        { j \in 1..Len(committedHistory) :
            committedHistory[j].op \in ops /\ committedHistory[j].seq = s } }

\* Strictly group-local writability check (no global CP peeking!).
\* A group may serve writes/reads/leases only if alive, activated, unreclaimed,
\* holding a valid local epoch, and NOT frozen (unless BugStaleOwnerWrite).
GroupLocallyWritable(g) ==
    /\ groupAlive[g]
    /\ groupActive[g]
    /\ ~groupReclaimed[g]
    /\ groupEpoch[g] > 0
    /\ (groupFreezeState[g] = "none" \/ BugStaleOwnerWrite)

\* Global liveness predicate: authoritative CP owner is alive, active, unfrozen,
\* unreclaimed, and serving at cpEpoch.
PartitionWritable ==
    /\ groupAlive[ownerGroup]
    /\ groupActive[ownerGroup]
    /\ ~groupReclaimed[ownerGroup]
    /\ groupEpoch[ownerGroup] = cpEpoch
    /\ groupFreezeState[ownerGroup] = "none"

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ ownerGroup \in Groups
    /\ cpEpoch \in 1..MaxEpoch
    /\ srcGroup \in {"None"} \cup Groups
    /\ targetGroup \in {"None"} \cup Groups
    /\ cpFreezeSent \in BOOLEAN
    /\ cpOwnerActivated \in BOOLEAN
    /\ migPhase \in Phases
    /\ movesStarted \in 0..MaxMoves
    /\ coordCrashes \in 0..MaxCoordCrashes
    /\ failoversSoFar \in 0..MaxFailovers
    /\ deathsSoFar \in 0..MaxDeaths
    /\ groupAlive \in [Groups -> BOOLEAN]
    /\ groupActive \in [Groups -> BOOLEAN]
    /\ groupReclaimed \in [Groups -> BOOLEAN]
    /\ groupTerm \in [Groups -> 1..MaxTerm]
    /\ groupGroupLSN \in [Groups -> 0..MaxGroupLSN]
    /\ groupCommittedSeq \in [Groups -> 0..MaxSeqVal]
    /\ groupPendingWrite \in [Groups -> PendingWriteDomain]
    /\ groupEpoch \in [Groups -> 0..MaxEpoch]
    /\ groupOps \in [Groups -> SUBSET (1..MaxWrites)]
    /\ groupPendingOutbox \in [Groups -> SUBSET (1..MaxWrites)]
    /\ groupRetiredThrough \in [Groups -> 0..MaxWrites]
    /\ groupLeases \in [Groups -> SUBSET AllLeaseHandles]
    /\ groupFreezeState \in [Groups -> FreezeStates]
    /\ groupFrozenAt \in [Groups -> 0..MaxWrites]
    /\ groupFrozenEpoch \in [Groups -> 0..MaxEpoch]
    /\ everFrozenAt \in [1..MaxEpoch -> {-1} \cup (0..MaxWrites)]
    /\ snapSeq \in 0..MaxWrites
    /\ snapOps \subseteq 1..MaxWrites
    /\ snapPendingOutbox \subseteq 1..MaxWrites
    /\ snapRetiredThrough \in 0..MaxWrites
    /\ snapLeases \subseteq AllLeaseHandles
    /\ destSnapInstalled \in [Groups -> BOOLEAN]
    /\ destDurableSeq \in [Groups -> 0..MaxWrites]
    /\ freezeCmds \subseteq (Groups \X (1..MaxEpoch))
    /\ unfreezeCmds \subseteq (Groups \X (1..MaxEpoch) \X (1..MaxEpoch))
    /\ inFlightPubs \subseteq (Groups \X (1..MaxEpoch))
    /\ activateCmds \subseteq (Groups \X (1..MaxEpoch))
    /\ zombiePubRejected \in BOOLEAN
    /\ publishedWithFreeze \in BOOLEAN
    /\ publishedFreezeSeq \in {-1} \cup (0..MaxWrites)
    /\ publishedDestDurable \in 0..MaxWrites
    /\ publishedDestRetired \in 0..MaxWrites
    /\ publishedSrcRetired \in 0..MaxWrites
    /\ nextOp \in 1..(MaxWrites + 1)
    /\ Len(committedHistory) <= MaxWrites
    /\ \A i \in 1..Len(committedHistory) : committedHistory[i] \in HistoryRecord
    /\ globalRetiredThrough \in 0..MaxWrites
    /\ retiredOps \subseteq 1..MaxWrites
    /\ doubleDelivered \in BOOLEAN
    /\ issuedLeases \subseteq AllLeaseHandles
    /\ badLeaseOpObserved \in BOOLEAN
    /\ redirectedLeaseMutated \in BOOLEAN
    /\ staleReadObserved \in BOOLEAN

Init ==
    /\ ownerGroup = "G1"
    /\ cpEpoch = 1
    /\ srcGroup = "None"
    /\ targetGroup = "None"
    /\ cpFreezeSent = FALSE
    /\ cpOwnerActivated = TRUE
    /\ migPhase = "idle"
    /\ movesStarted = 0
    /\ coordCrashes = 0
    /\ failoversSoFar = 0
    /\ deathsSoFar = 0
    /\ groupAlive = [g \in Groups |-> TRUE]
    /\ groupActive = [g \in Groups |-> g = "G1"]
    /\ groupReclaimed = [g \in Groups |-> FALSE]
    /\ groupTerm = [g \in Groups |-> 1]
    /\ groupGroupLSN = [g \in Groups |-> IF g = "G1" THEN SrcInitGroupLSN ELSE 0]
    /\ groupCommittedSeq = [g \in Groups |-> 0]
    /\ groupPendingWrite = [g \in Groups |-> NoWrite]
    /\ groupEpoch = [g \in Groups |-> IF g = "G1" THEN 1 ELSE 0]
    /\ groupOps = [g \in Groups |-> {}]
    /\ groupPendingOutbox = [g \in Groups |-> {}]
    /\ groupRetiredThrough = [g \in Groups |-> 0]
    /\ groupLeases = [g \in Groups |-> {}]
    /\ groupFreezeState = [g \in Groups |-> "none"]
    /\ groupFrozenAt = [g \in Groups |-> 0]
    /\ groupFrozenEpoch = [g \in Groups |-> 0]
    /\ everFrozenAt = [e \in 1..MaxEpoch |-> -1]
    /\ snapSeq = 0
    /\ snapOps = {}
    /\ snapPendingOutbox = {}
    /\ snapRetiredThrough = 0
    /\ snapLeases = {}
    /\ destSnapInstalled = [g \in Groups |-> FALSE]
    /\ destDurableSeq = [g \in Groups |-> 0]
    /\ freezeCmds = {}
    /\ unfreezeCmds = {}
    /\ inFlightPubs = {}
    /\ activateCmds = {}
    /\ zombiePubRejected = FALSE
    /\ publishedWithFreeze = FALSE
    /\ publishedFreezeSeq = -1
    /\ publishedDestDurable = 0
    /\ publishedDestRetired = 0
    /\ publishedSrcRetired = 0
    /\ nextOp = 1
    /\ committedHistory = <<>>
    /\ globalRetiredThrough = 0
    /\ retiredOps = {}
    /\ doubleDelivered = FALSE
    /\ issuedLeases = {}
    /\ badLeaseOpObserved = FALSE
    /\ redirectedLeaseMutated = FALSE
    /\ staleReadObserved = FALSE

-----------------------------------------------------------------------------
(* Client Writes (Append + Quorum Commit), Linearizable Reads, Outbox & Leases *)

\* Append an uncommitted write to group g's local log. Guarded strictly by
\* group-local state; can be truncated by GroupFailover(g) before CommitGroupWrite(g).
AppendWrite(g) ==
    /\ g \in Groups
    /\ GroupLocallyWritable(g)
    /\ groupPendingWrite[g] = NoWrite
    /\ nextOp <= MaxWrites
    /\ LET w == [op |-> nextOp, seq |-> groupCommittedSeq[g] + 1, epoch |-> groupEpoch[g]]
       IN /\ groupPendingWrite' = [groupPendingWrite EXCEPT ![g] = w]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![g] = @ + 1]
          /\ nextOp' = nextOp + 1
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupEpoch, groupOps,
                   groupPendingOutbox, groupRetiredThrough, groupLeases,
                   freezeVars, snapVars, netVars, pubGhostVars,
                   committedHistory, globalRetiredThrough, retiredOps, doubleDelivered,
                   issuedLeases, badLeaseOpObserved, redirectedLeaseMutated, staleReadObserved>>

\* Quorum-commit the pending write on group g, linearizing it into
\* committedHistory and creating a pending durable outbox intent.
CommitGroupWrite(g) ==
    /\ g \in Groups
    /\ groupAlive[g]
    /\ groupPendingWrite[g] # NoWrite
    /\ LET w == groupPendingWrite[g]
           rec == [op |-> w.op, seq |-> w.seq, group |-> g,
                   epoch |-> w.epoch, authGroup |-> ownerGroup, authEpoch |-> cpEpoch]
       IN /\ groupPendingWrite' = [groupPendingWrite EXCEPT ![g] = NoWrite]
          /\ groupCommittedSeq' = [groupCommittedSeq EXCEPT ![g] = w.seq]
          /\ groupOps' = [groupOps EXCEPT ![g] = @ \cup {w.op}]
          /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![g] = @ \cup {w.op}]
          /\ committedHistory' = Append(committedHistory, rec)
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupGroupLSN, groupEpoch, groupRetiredThrough, groupLeases,
                   freezeVars, snapVars, netVars, pubGhostVars,
                   nextOp, globalRetiredThrough, retiredOps, doubleDelivered,
                   issuedLeases, badLeaseOpObserved, redirectedLeaseMutated, staleReadObserved>>

\* Deliver and durably retire the next pending outbox intent on group g,
\* advancing durable RetiredThroughOpID monotonically. Allowed before snapshot,
\* between snapshot S and freeze F, and after cutover/abort.
DeliverAndRetireOutbox(g) ==
    /\ g \in Groups
    /\ GroupLocallyWritable(g)
    /\ \E op \in groupPendingOutbox[g] :
        /\ op > groupRetiredThrough[g]
        /\ \A o \in groupPendingOutbox[g] : op <= o
        /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![g] = @ \ {op}]
        /\ groupRetiredThrough' = [groupRetiredThrough EXCEPT ![g] = op]
        /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![g] = @ + 1]
        /\ doubleDelivered' = (doubleDelivered \/ (op \in retiredOps))
        /\ retiredOps' = retiredOps \cup {op}
        /\ globalRetiredThrough' = IF op > globalRetiredThrough THEN op ELSE globalRetiredThrough
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupOps, groupLeases, freezeVars, snapVars, netVars, pubGhostVars,
                   nextOp, committedHistory, issuedLeases, badLeaseOpObserved,
                   redirectedLeaseMutated, staleReadObserved>>

\* Acquire a concrete lease handle <<leaseID, grantedEpoch>> on group g.
AcquireLease(g) ==
    /\ g \in Groups
    /\ GroupLocallyWritable(g)
    /\ Cardinality(issuedLeases) < MaxLeases
    /\ LET lid == Cardinality(issuedLeases) + 1
           h == <<lid, groupEpoch[g]>>
       IN /\ issuedLeases' = issuedLeases \cup {h}
          /\ groupLeases' = [groupLeases EXCEPT ![g] = @ \cup {h}]
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupGroupLSN, groupCommittedSeq, groupPendingWrite,
                   groupEpoch, groupOps, groupPendingOutbox, groupRetiredThrough,
                   freezeVars, snapVars, netVars, pubGhostVars,
                   nextOp, committedHistory, globalRetiredThrough, retiredOps,
                   doubleDelivered, badLeaseOpObserved, redirectedLeaseMutated, staleReadObserved>>

\* Mutate / ACK concrete lease handle `l = <<lid, grantedEpoch>>` on group `g`.
\* Clean protocol requires:
\*   - g is locally writable (alive, active, unfrozen, unreclaimed),
\*   - l \in groupLeases[g] (must be a live issued lease present in durable state;
\*     unissued/ghost handles are rejected),
\*   - l[2] <= groupEpoch[g] (granted in <= current epoch; allows Step 6
\*     redirect of live leases across healthy migration & abort while rejecting
\*     future-epoch requests on lagging groups as FutureEpochRedirect).
MutateLease(g, l) ==
    /\ g \in Groups
    /\ l \in AllLeaseHandles
    /\ groupAlive[g]
    /\ ~groupReclaimed[g]
    /\ groupEpoch[g] > 0
    /\ \/ (GroupLocallyWritable(g) /\ l \in groupLeases[g] /\ l[2] <= groupEpoch[g])
       \/ (BugStaleLeaseAccepted /\ groupActive[g] /\ l \in groupLeases[g] /\ l[2] <= groupEpoch[g])
       \/ (BugGhostLeaseAccepted /\ GroupLocallyWritable(g) /\ l \notin issuedLeases /\ l[2] <= groupEpoch[g])
    /\ IF ~ValidLeaseOp(g, l)
       THEN /\ ~badLeaseOpObserved
            /\ badLeaseOpObserved' = TRUE
            /\ UNCHANGED redirectedLeaseMutated
       ELSE /\ l[2] < groupEpoch[g]
            /\ ~redirectedLeaseMutated
            /\ redirectedLeaseMutated' = TRUE
            /\ UNCHANGED badLeaseOpObserved
    /\ UNCHANGED <<cpVars, coordVars, groupBaseVars, freezeVars, snapVars,
                   netVars, pubGhostVars, nextOp, committedHistory,
                   globalRetiredThrough, retiredOps, doubleDelivered,
                   issuedLeases, staleReadObserved>>

\* Linearizable read served by group g.
\* Clean protocol requires GroupLocallyWritable(g) (frozen source cannot serve
\* reads!). BugStaleReadOnFrozenSource allows a frozen unreclaimed source to
\* serve a read. Only records state transition if the read is stale (avoiding
\* no-op state bloat while exhaustively checking freshness at every state!).
LinearizableRead(g) ==
    /\ g \in Groups
    /\ groupAlive[g]
    /\ ~groupReclaimed[g]
    /\ \/ GroupLocallyWritable(g)
       \/ (BugStaleReadOnFrozenSource /\ groupFreezeState[g] = "committed")
    /\ ~(AllCommittedOps \subseteq groupOps[g])
    /\ ~staleReadObserved
    /\ staleReadObserved' = TRUE
    /\ UNCHANGED <<cpVars, coordVars, groupBaseVars, freezeVars, snapVars,
                   netVars, pubGhostVars, nextOp, committedHistory,
                   globalRetiredThrough, retiredOps, doubleDelivered,
                   issuedLeases, badLeaseOpObserved, redirectedLeaseMutated>>

-----------------------------------------------------------------------------
(* 7-Step Live Partition Migration Protocol (Multi-Hop, Async Commands) *)

\* Step 1a — StartMigration:
\* CP durably registers migration intent from current ownerGroup to alive target t.
\* Symmetry break on first move (movesStarted = 0 => t = "G2"); subsequent moves
\* may target ANY alive non-owner group (including returning to former owner G1!).
StartMigration(t) ==
    /\ migPhase = "idle"
    /\ srcGroup = "None"
    /\ targetGroup = "None"
    /\ movesStarted < MaxMoves
    /\ cpEpoch < MaxEpoch
    /\ PartitionWritable
    /\ t \in Groups \ {ownerGroup}
    /\ groupAlive[t]
    /\ (movesStarted > 0 \/ t = "G2")
    /\ srcGroup' = ownerGroup
    /\ targetGroup' = t
    /\ migPhase' = "preparing"
    /\ movesStarted' = movesStarted + 1
    /\ destSnapInstalled' = [destSnapInstalled EXCEPT ![t] = FALSE]
    /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = 0]
    /\ UNCHANGED <<ownerGroup, cpEpoch, cpFreezeSent, cpOwnerActivated, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars,
                   snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
                   netVars, pubGhostVars, oracleVars>>

\* Step 1b — InstallInitialSnapshot:
\* Source captures consistent snapshot at committed PartitionSeq = S (including
\* hot writes, pending outbox intents, RetiredThroughOpID, and live leases) and
\* durably installs it on targetGroup (clearing reclaimed flag if reusing group).
InstallInitialSnapshot ==
    /\ migPhase = "preparing"
    /\ srcGroup \in Groups
    /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ groupFreezeState[srcGroup] = "none"
    /\ LET s == srcGroup
           t == targetGroup
       IN /\ groupAlive[s] /\ groupAlive[t]
          /\ ~destSnapInstalled[t]
          /\ LET cut == groupCommittedSeq[s]
                 ops == groupOps[s]
                 ob == groupPendingOutbox[s]
                 ret == groupRetiredThrough[s]
                 ls == groupLeases[s]
             IN /\ migPhase' = "snapshotted"
                /\ snapSeq' = cut
                /\ snapOps' = ops
                /\ snapPendingOutbox' = ob
                /\ snapRetiredThrough' = ret
                /\ snapLeases' = ls
                /\ destSnapInstalled' = [destSnapInstalled EXCEPT ![t] = TRUE]
                /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = cut]
                /\ groupReclaimed' = [groupReclaimed EXCEPT ![t] = FALSE]
                /\ groupOps' = [groupOps EXCEPT ![t] = ops]
                /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                        IF BugLostOutboxIntent THEN {} ELSE ob]
                /\ groupRetiredThrough' = [groupRetiredThrough EXCEPT ![t] =
                        IF BugLostOutboxRetire THEN 0 ELSE ret]
                /\ groupLeases' = [groupLeases EXCEPT ![t] = ls]
                /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupAlive, groupActive, groupTerm, groupCommittedSeq,
                   groupPendingWrite, groupEpoch, freezeVars, netVars, pubGhostVars, oracleVars>>

\* Step 2 — StreamTail:
\* Source streams next contiguous committed mutation (S, committedSeq] to target.
\* BugStreamUncommittedTail mistakenly streams uncommitted groupPendingWrite[src]
\* before quorum commit, allowing failover truncation to leave phantom data on target.
StreamTail ==
    /\ migPhase \in {"snapshotted", "streaming"}
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ LET s == srcGroup
           t == targetGroup
       IN /\ groupAlive[s] /\ groupAlive[t]
          /\ destSnapInstalled[t]
          /\ \/ /\ destDurableSeq[t] < groupCommittedSeq[s]
                /\ LET nextSeq == destDurableSeq[t] + 1
                       newOps == OpsAtSeq(groupOps[s], nextSeq)
                       newOb == newOps \cap groupPendingOutbox[s]
                   IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = nextSeq]
                      /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup newOps]
                      /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                              IF BugLostOutboxIntent THEN @ ELSE @ \cup newOb]
                      /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
                      /\ migPhase' = "streaming"
             \/ /\ BugStreamUncommittedTail
                /\ groupPendingWrite[s] # NoWrite
                /\ destDurableSeq[t] = groupCommittedSeq[s]
                /\ LET w == groupPendingWrite[s]
                   IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = w.seq]
                      /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup {w.op}]
                      /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                              IF BugLostOutboxIntent THEN @ ELSE @ \cup {w.op}]
                      /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
                      /\ migPhase' = "streaming"
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupAlive, groupActive, groupReclaimed, groupTerm,
                   groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupRetiredThrough, groupLeases, freezeVars,
                   snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
                   destSnapInstalled, netVars, pubGhostVars, oracleVars>>

\* Sync outbox retirement watermark (post-snapshot retirements) and live leases
\* from source to target during Step 2 / Step 4.
SyncTailMetadata ==
    /\ migPhase \in {"snapshotted", "streaming", "frozen"}
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ LET s == srcGroup
           t == targetGroup
       IN /\ groupAlive[s] /\ groupAlive[t]
          /\ destSnapInstalled[t]
          /\ ( (~BugLostOutboxRetire /\ groupRetiredThrough[t] < groupRetiredThrough[s])
             \/ ~(groupLeases[s] \subseteq groupLeases[t]) )
          /\ groupRetiredThrough' = [groupRetiredThrough EXCEPT ![t] =
                IF BugLostOutboxRetire THEN @ ELSE groupRetiredThrough[s]]
          /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                IF BugLostOutboxRetire THEN @
                ELSE { op \in @ : op > groupRetiredThrough[s] }]
          /\ groupLeases' = [groupLeases EXCEPT ![t] = @ \cup groupLeases[s]]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupPendingWrite, groupEpoch, groupOps,
                   freezeVars, snapVars, netVars, pubGhostVars, oracleVars>>

\* Step 3a — SendFreezeCmd:
\* CP durably marks cpFreezeSent' = TRUE and enqueues persistent FreezeCmd
\* <<srcGroup, cpEpoch>> onto network. Once cpFreezeSent = TRUE, pre-freeze
\* cancellation at the same epoch is forbidden (must complete freeze + epoch-
\* bumped abort so an in-flight FreezeCmd can never wedge the owner later!).
SendFreezeCmd ==
    /\ migPhase \in {"snapshotted", "streaming", "freezing"}
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ (groupAlive[targetGroup] \/ cpFreezeSent)
    /\ (migPhase # "freezing" \/ <<srcGroup, cpEpoch>> \notin freezeCmds)
    /\ cpFreezeSent' = TRUE
    /\ freezeCmds' = freezeCmds \cup {<<srcGroup, cpEpoch>>}
    /\ migPhase' = "freezing"
    /\ UNCHANGED <<ownerGroup, cpEpoch, srcGroup, targetGroup, cpOwnerActivated,
                   movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars,
                   unfreezeCmds, inFlightPubs, activateCmds, zombiePubRejected, pubGhostVars, oracleVars>>

\* Step 3b — DeliverFreezeCmd(g, expEpoch):
\* Asynchronous network delivery of persistent FreezeCmd to group g.
\* Clean group checks expEpoch = groupEpoch[g] (ignoring stale/delayed freeze
\* commands from prior epochs). Appends an UNCOMMITTED freeze entry to g's log.
\* BugLateFreeze ignores expEpoch = groupEpoch[g], allowing stale delayed freeze
\* commands to wedge an active owner at a newer epoch!
DeliverFreezeCmd(g, expEpoch) ==
    /\ <<g, expEpoch>> \in freezeCmds
    /\ groupAlive[g]
    /\ groupActive[g]
    /\ ~groupReclaimed[g]
    /\ groupFreezeState[g] = "none"
    /\ groupPendingWrite[g] = NoWrite
    /\ (expEpoch = groupEpoch[g] \/ BugLateFreeze)
    /\ groupFreezeState' = [groupFreezeState EXCEPT ![g] = "appended"]
    /\ groupFrozenAt' = [groupFrozenAt EXCEPT ![g] = groupCommittedSeq[g]]
    /\ groupFrozenEpoch' = [groupFrozenEpoch EXCEPT ![g] = groupEpoch[g]]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![g] = @ + 1]
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases,
                   everFrozenAt, snapVars, netVars, pubGhostVars, oracleVars>>

\* Step 3c — CommitFreeze(g):
\* Quorum-commit the appended freeze record on group g (now survives failover!).
CommitFreeze(g) ==
    /\ g \in Groups
    /\ groupAlive[g]
    /\ groupFreezeState[g] = "appended"
    /\ groupFreezeState' = [groupFreezeState EXCEPT ![g] = "committed"]
    /\ everFrozenAt' = [everFrozenAt EXCEPT ![groupFrozenEpoch[g]] = groupFrozenAt[g]]
    /\ UNCHANGED <<cpVars, coordVars, groupBaseVars, groupFrozenAt, groupFrozenEpoch,
                   snapVars, netVars, pubGhostVars, oracleVars>>

\* Step 3d — ObserveFreeze:
\* Coordinator observes durable quorum-committed freeze on srcGroup at cpEpoch.
\* BugUncommittedFreezeAck treats an appended-but-uncommitted freeze as durable!
ObserveFreeze ==
    /\ migPhase \in {"snapshotted", "streaming", "freezing"}
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ groupAlive[srcGroup]
    /\ groupFrozenEpoch[srcGroup] = cpEpoch
    /\ \/ groupFreezeState[srcGroup] = "committed"
       \/ (BugUncommittedFreezeAck /\ groupFreezeState[srcGroup] = "appended")
    /\ everFrozenAt' =
        IF BugUncommittedFreezeAck /\ everFrozenAt[cpEpoch] < 0
        THEN [everFrozenAt EXCEPT ![cpEpoch] = groupFrozenAt[srcGroup]]
        ELSE everFrozenAt
    /\ migPhase' = "frozen"
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, groupFreezeState, groupFrozenAt, groupFrozenEpoch,
                   snapVars, netVars, pubGhostVars, oracleVars>>

\* Step 4a — InstallFrozenTailStep:
\* Target durably installs remaining contiguous frozen tail mutations up to F.
InstallFrozenTailStep ==
    /\ migPhase = "frozen"
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ LET s == srcGroup
           t == targetGroup
       IN /\ groupAlive[s] /\ groupAlive[t]
          /\ destSnapInstalled[t]
          /\ (groupFreezeState[s] = "committed" \/ BugUncommittedFreezeAck)
          /\ destDurableSeq[t] < groupFrozenAt[s]
          /\ LET nextSeq == destDurableSeq[t] + 1
                 newOps == OpsAtSeq(groupOps[s], nextSeq)
                 newOb == newOps \cap groupPendingOutbox[s]
             IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = nextSeq]
                /\ groupOps' = [groupOps EXCEPT ![t] = @ \cup newOps]
                /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                        IF BugLostOutboxIntent THEN @ ELSE @ \cup newOb]
                /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupRetiredThrough, groupLeases, freezeVars,
                   snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
                   destSnapInstalled, netVars, pubGhostVars, oracleVars>>

\* Step 4b — VerifyDestDurable:
\* Coordinator verifies target is durable through F, has synced RetiredThroughOpID
\* and live leases, and emits persistent PublishEpoch CAS <<t, cpEpoch>>.
VerifyDestDurable ==
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ LET s == srcGroup
           t == targetGroup
       IN /\ groupAlive[s] /\ groupAlive[t]
          /\ destSnapInstalled[t]
          /\ groupLeases[s] \subseteq groupLeases[t]
          /\ (groupRetiredThrough[t] = groupRetiredThrough[s] \/ BugLostOutboxRetire)
          /\ \/ /\ migPhase = "frozen"
                /\ (groupFreezeState[s] = "committed" \/ BugUncommittedFreezeAck)
                /\ groupFrozenEpoch[s] = cpEpoch
                /\ destDurableSeq[t] = groupFrozenAt[s]
             \/ /\ BugSkipFreeze
                /\ migPhase \in {"snapshotted", "streaming"}
                /\ destDurableSeq[t] = groupCommittedSeq[s]
             \/ /\ BugPublishBeforeDestDurable
                /\ migPhase = "frozen"
                /\ groupFreezeState[s] = "committed"
                /\ groupFrozenEpoch[s] = cpEpoch
                /\ destDurableSeq[t] < groupFrozenAt[s]
          /\ migPhase' = "dest_ready"
          /\ inFlightPubs' = inFlightPubs \cup {<<t, cpEpoch>>}
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars,
                   freezeCmds, unfreezeCmds, activateCmds, zombiePubRejected, pubGhostVars, oracleVars>>

\* Step 5 — PublishEpoch(t):
\* Control plane atomically publishes (ownerGroup' = t, cpEpoch' = cpEpoch + 1)
\* strictly on CP state + Step 4 prepared command <<t, cpEpoch>> \in inFlightPubs.
\* NEVER peeks at live destination health (groupAlive[t]) or live Src/Dst state!
\* If t concurrently died before Step 6 ActivateDest, RecoverDeadPublishedDest
\* recovers cleanly from the retained unreclaimed frozen srcGroup!
PublishEpoch(t) ==
    /\ t \in Groups
    /\ srcGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ targetGroup = t
    /\ migPhase = "dest_ready"
    /\ <<t, cpEpoch>> \in inFlightPubs
    /\ cpEpoch < MaxEpoch
    /\ ownerGroup' = t
    /\ cpEpoch' = cpEpoch + 1
    /\ cpOwnerActivated' = FALSE
    /\ migPhase' = "published"
    /\ activateCmds' = activateCmds \cup {<<t, cpEpoch + 1>>}
    \* Ghost snapshot of actual Src/Dst state at publish instant (for invariants only)
    /\ publishedWithFreeze' = (groupFreezeState[srcGroup] = "committed")
    /\ publishedFreezeSeq' =
        IF groupFreezeState[srcGroup] = "committed"
        THEN groupFrozenAt[srcGroup]
        ELSE groupCommittedSeq[srcGroup]
    /\ publishedDestDurable' = destDurableSeq[t]
    /\ publishedDestRetired' = groupRetiredThrough[t]
    /\ publishedSrcRetired' = groupRetiredThrough[srcGroup]
    /\ UNCHANGED <<srcGroup, targetGroup, cpFreezeSent, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars,
                   freezeCmds, unfreezeCmds, inFlightPubs, zombiePubRejected, oracleVars>>

\* Step 6 — ActivateDest(t, ep):
\* Asynchronous delivery of persistent ActivateCmd <<t, ep>> \in activateCmds.
\* Hard-fencing contract: before activating and accepting writes, target t MUST
\* validate (ep = cpEpoch /\ ownerGroup = t) against CP (CP-fenced epoch lease
\* check). This guarantees a partitioned destination holding a stale <<t, ep>>
\* command cannot activate after RecoverDeadPublishedDest bumps cpEpoch > ep.
\* Under BugUnfencedLateActivate, a reconnected destination skips the CP epoch
\* check on a stale <<t, ep>> (ep < cpEpoch), causing split-brain writes!
ActivateDest(t, ep) ==
    /\ <<t, ep>> \in activateCmds
    /\ ~groupActive[t]
    /\ \/ /\ migPhase = "published"
          /\ srcGroup \in Groups
          /\ ownerGroup = t
          /\ ~cpOwnerActivated
          /\ ep = cpEpoch
          /\ groupAlive[t]
          /\ groupActive' = [groupActive EXCEPT ![t] = TRUE]
          /\ groupEpoch' = [groupEpoch EXCEPT ![t] = ep]
          /\ groupCommittedSeq' = [groupCommittedSeq EXCEPT ![t] =
                IF BugSeqResetToGroupLSN THEN groupGroupLSN[t] ELSE destDurableSeq[t]]
          /\ cpOwnerActivated' = TRUE
          /\ migPhase' = "active"
          /\ UNCHANGED groupAlive
       \/ /\ BugUnfencedLateActivate
          /\ ep < cpEpoch
          /\ groupAlive' = [groupAlive EXCEPT ![t] = TRUE]
          /\ groupActive' = [groupActive EXCEPT ![t] = TRUE]
          /\ groupEpoch' = [groupEpoch EXCEPT ![t] = ep]
          /\ groupCommittedSeq' = [groupCommittedSeq EXCEPT ![t] = destDurableSeq[t]]
          /\ UNCHANGED <<cpOwnerActivated, migPhase>>
    /\ UNCHANGED <<ownerGroup, cpEpoch, srcGroup, targetGroup, cpFreezeSent,
                   movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupReclaimed, groupTerm, groupGroupLSN,
                   groupPendingWrite, groupOps, groupPendingOutbox,
                   groupRetiredThrough, groupLeases, freezeVars, snapVars,
                   netVars, pubGhostVars, oracleVars>>

\* Step 7 — ReclaimSource:
\* Reclaim old srcGroup data ONLY after Step 5 publish AND Step 6 destination
\* activation ack (cpOwnerActivated = TRUE). Returns migPhase to "idle" so
\* multi-hop moves can proceed cleanly!
ReclaimSource ==
    /\ srcGroup \in Groups
    /\ ~groupReclaimed[srcGroup]
    /\ \/ (migPhase = "active" /\ ownerGroup # srcGroup /\ cpOwnerActivated)
       \/ (BugEarlyReclaim /\ migPhase \in {"frozen", "dest_ready", "published"})
    /\ LET s == srcGroup
       IN /\ groupReclaimed' = [groupReclaimed EXCEPT ![s] = TRUE]
          /\ groupActive' = [groupActive EXCEPT ![s] = FALSE]
          /\ groupPendingWrite' = [groupPendingWrite EXCEPT ![s] = NoWrite]
          /\ groupOps' = [groupOps EXCEPT ![s] = {}]
          /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![s] = {}]
          /\ groupRetiredThrough' = [groupRetiredThrough EXCEPT ![s] = 0]
          /\ groupLeases' = [groupLeases EXCEPT ![s] = {}]
          /\ groupFreezeState' = [groupFreezeState EXCEPT ![s] = "none"]
          /\ groupFrozenAt' = [groupFrozenAt EXCEPT ![s] = 0]
          /\ groupFrozenEpoch' = [groupFrozenEpoch EXCEPT ![s] = 0]
          /\ IF migPhase = "active"
             THEN /\ srcGroup' = "None"
                  /\ targetGroup' = "None"
                  /\ cpFreezeSent' = FALSE
                  /\ migPhase' = "idle"
                  /\ ResetAttemptSnapAndPub
                  /\ UNCHANGED destDurableSeq
             ELSE UNCHANGED <<srcGroup, targetGroup, cpFreezeSent, migPhase, snapVars, pubGhostVars>>
    /\ UNCHANGED <<ownerGroup, cpEpoch, cpOwnerActivated, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupAlive, groupTerm, groupGroupLSN, groupCommittedSeq, groupEpoch,
                   everFrozenAt, netVars, oracleVars>>

-----------------------------------------------------------------------------
(* Destination Permanent Death & Recovery Paths *)

\* Permanent destination group death at ANY point from Step 1a through Step 5
\* (including AFTER PublishEpoch BEFORE Step 6 ActivateDest!).
GroupDeath(t) ==
    /\ t \in Groups
    /\ deathsSoFar < MaxDeaths
    /\ groupAlive[t]
    /\ srcGroup \in Groups
    /\ t # srcGroup
    /\ \/ (ownerGroup = srcGroup /\ targetGroup = t /\
           migPhase \in {"preparing", "snapshotted", "streaming", "freezing", "frozen", "dest_ready"})
       \/ (ownerGroup = t /\ ~cpOwnerActivated /\ migPhase = "published")
    /\ groupAlive' = [groupAlive EXCEPT ![t] = FALSE]
    /\ deathsSoFar' = deathsSoFar + 1
    /\ UNCHANGED <<cpVars, migPhase, movesStarted, coordCrashes, failoversSoFar,
                   groupActive, groupReclaimed, groupTerm, groupGroupLSN,
                   groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases,
                   freezeVars, snapVars, netVars, pubGhostVars, oracleVars>>

\* Pre-freeze destination death recovery:
\* Only allowed BEFORE cpFreezeSent (no FreezeCmd for cpEpoch was ever emitted),
\* so CP safely cancels migration at the same cpEpoch and returns to "idle".
CancelPreFreezeMigration ==
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ ~groupAlive[targetGroup]
    /\ ~cpFreezeSent
    /\ groupFreezeState[srcGroup] = "none"
    /\ migPhase \in {"preparing", "snapshotted", "streaming"}
    /\ srcGroup' = "None"
    /\ targetGroup' = "None"
    /\ migPhase' = "idle"
    /\ ResetAttemptSnapAndPub
    /\ UNCHANGED <<ownerGroup, cpEpoch, cpFreezeSent, cpOwnerActivated, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, destDurableSeq, netVars, oracleVars>>

\* Post-freeze Abort Step 1 (Control Plane) — AbortPublishEpoch:
\* Destination died after Step 3 Freeze before Step 5 Publish.
\* CP bumps cpEpoch (unless BugAbortWithoutEpochBump), clears targetGroup,
\* enters "aborting", and enqueues persistent UnfreezeCmd <<src, oldEp, newEp>>.
AbortPublishEpoch ==
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ ~groupAlive[targetGroup]
    /\ groupFreezeState[srcGroup] = "committed"
    /\ groupFrozenEpoch[srcGroup] = cpEpoch
    /\ migPhase \in {"freezing", "frozen", "dest_ready"}
    /\ cpEpoch < MaxEpoch
    /\ LET nextEp == IF BugAbortWithoutEpochBump THEN cpEpoch ELSE cpEpoch + 1
       IN /\ cpEpoch' = nextEp
          /\ targetGroup' = "None"
          /\ migPhase' = "aborting"
          /\ unfreezeCmds' = unfreezeCmds \cup {<<srcGroup, cpEpoch, nextEp>>}
    /\ UNCHANGED <<ownerGroup, srcGroup, cpFreezeSent, cpOwnerActivated, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars,
                   freezeCmds, inFlightPubs, activateCmds, zombiePubRejected, pubGhostVars, oracleVars>>

\* Post-publish-before-activation dead-destination recovery:
\* PublishEpoch(t) won the race against destination death (or t died after
\* Step 5 before Step 6 ActivateDest). Because Step 7 ReclaimSource is forbidden
\* before cpOwnerActivated, srcGroup STILL durably holds the frozen cut at F!
\* CP fences dead t by publishing cpEpoch' = cpEpoch + 1 back to srcGroup and
\* enqueuing persistent UnfreezeCmd <<srcGroup, frozenEpoch, cpEpoch + 1>>.
RecoverDeadPublishedDest ==
    /\ migPhase = "published"
    /\ srcGroup \in Groups
    /\ ownerGroup \in Groups \ {srcGroup}
    /\ ~cpOwnerActivated
    /\ ~groupAlive[ownerGroup]
    /\ ~groupReclaimed[srcGroup]
    /\ groupAlive[srcGroup]
    /\ groupFreezeState[srcGroup] = "committed"
    /\ cpEpoch < MaxEpoch
    /\ LET nextEp == cpEpoch + 1
       IN /\ ownerGroup' = srcGroup
          /\ cpEpoch' = nextEp
          /\ targetGroup' = "None"
          /\ cpOwnerActivated' = TRUE
          /\ migPhase' = "aborting"
          /\ unfreezeCmds' = unfreezeCmds \cup
                {<<srcGroup, groupFrozenEpoch[srcGroup], nextEp>>}
    /\ UNCHANGED <<srcGroup, cpFreezeSent, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars,
                   freezeCmds, inFlightPubs, activateCmds, zombiePubRejected, pubGhostVars, oracleVars>>

\* Asynchronous network delivery of persistent UnfreezeCmd <<g, expEp, newEp>>.
\* Clean group checks expEp = groupEpoch[g] (ignoring stale/delayed unfreeze
\* commands from earlier aborted attempts!).
\* BugLateUnfreeze ignores expEp = groupEpoch[g], unfreezing g during a newer
\* epoch's freeze!
DeliverUnfreezeCmd(g, expEp, newEp) ==
    /\ <<g, expEp, newEp>> \in unfreezeCmds
    /\ groupAlive[g]
    /\ ~groupReclaimed[g]
    /\ groupFreezeState[g] = "committed"
    /\ (expEp = groupEpoch[g] \/ BugLateUnfreeze)
    /\ groupEpoch' = [groupEpoch EXCEPT ![g] = IF newEp > @ THEN newEp ELSE @]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![g] = @ + 1]
    /\ groupFreezeState' = [groupFreezeState EXCEPT ![g] = "none"]
    /\ groupFrozenAt' = [groupFrozenAt EXCEPT ![g] = 0]
    /\ groupFrozenEpoch' = [groupFrozenEpoch EXCEPT ![g] = 0]
    /\ UNCHANGED <<cpVars, coordVars, groupAlive, groupActive, groupReclaimed,
                   groupTerm, groupCommittedSeq, groupPendingWrite,
                   groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases,
                   everFrozenAt, snapVars, netVars, pubGhostVars, oracleVars>>

\* Coordinator finishes abort/recovery once srcGroup is unfrozen at cpEpoch,
\* returning cleanly to migPhase = "idle".
CompleteAbort ==
    /\ migPhase = "aborting"
    /\ srcGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ targetGroup = "None"
    /\ groupFreezeState[srcGroup] = "none"
    /\ groupEpoch[srcGroup] = cpEpoch
    /\ srcGroup' = "None"
    /\ cpFreezeSent' = FALSE
    /\ migPhase' = "idle"
    /\ ResetAttemptSnapAndPub
    /\ UNCHANGED <<ownerGroup, cpEpoch, targetGroup, cpOwnerActivated,
                   movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, destDurableSeq, netVars, oracleVars>>

\* Delayed/zombie Step 5 PublishEpoch CAS <<t, ep>> from persistent inFlightPubs
\* arrives at CP after an abort or retarget superseded it.
\*   - Clean protocol: ep < cpEpoch (or targetGroup /= "None") => CP CAS REJECTS
\*     the zombie publish cleanly (setting witness zombiePubRejected' = TRUE).
\*   - BugAbortWithoutEpochBump: cpEpoch was NOT bumped on abort, so ep = cpEpoch
\*     STILL MATCHES after targetGroup cleared => zombie publish mistakenly
\*     commits, switching ownership to stale target and losing post-abort writes!
ZombiePublish(t, ep) ==
    /\ <<t, ep>> \in inFlightPubs
    /\ (targetGroup # t \/ migPhase \in {"aborting", "idle"})
    /\ IF ep = cpEpoch /\ ownerGroup # t /\ targetGroup = "None" /\ cpEpoch < MaxEpoch
       THEN /\ srcGroup' = ownerGroup
            /\ ownerGroup' = t
            /\ cpEpoch' = cpEpoch + 1
            /\ targetGroup' = t
            /\ cpOwnerActivated' = FALSE
            /\ groupAlive' = [groupAlive EXCEPT ![t] = TRUE]
            /\ migPhase' = "published"
            /\ activateCmds' = activateCmds \cup {<<t, cpEpoch + 1>>}
            /\ publishedWithFreeze' = (groupFreezeState[ownerGroup] = "committed")
            /\ publishedFreezeSeq' =
                IF groupFreezeState[ownerGroup] = "committed"
                THEN groupFrozenAt[ownerGroup]
                ELSE groupCommittedSeq[ownerGroup]
            /\ publishedDestDurable' = destDurableSeq[t]
            /\ publishedDestRetired' = groupRetiredThrough[t]
            /\ publishedSrcRetired' = groupRetiredThrough[ownerGroup]
            /\ UNCHANGED <<cpFreezeSent, zombiePubRejected>>
       ELSE /\ ~zombiePubRejected
            /\ zombiePubRejected' = TRUE
            /\ UNCHANGED <<cpVars, migPhase, groupAlive, activateCmds, pubGhostVars>>
    /\ UNCHANGED <<movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupActive, groupReclaimed, groupTerm, groupGroupLSN,
                   groupCommittedSeq, groupPendingWrite, groupEpoch,
                   groupOps, groupPendingOutbox, groupRetiredThrough, groupLeases,
                   freezeVars, snapVars, freezeCmds, unfreezeCmds, inFlightPubs, oracleVars>>

\* Recovery Path 2 — RetargetMigration:
\* After Step 3 Freeze + target death, switch target directly to another alive
\* group `t2` from the retained frozen source at F (inFlightPubs is persistent;
\* targetGroup = t2 fences prior <<oldTarget, ep>>).
RetargetMigration(t2) ==
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ ~groupAlive[targetGroup]
    /\ t2 \in Groups \ {srcGroup, targetGroup}
    /\ groupAlive[t2]
    /\ groupFreezeState[srcGroup] = "committed"
    /\ groupFrozenEpoch[srcGroup] = cpEpoch
    /\ migPhase \in {"frozen", "dest_ready"}
    /\ targetGroup' = t2
    /\ migPhase' = "frozen"
    /\ destSnapInstalled' = [destSnapInstalled EXCEPT ![t2] = FALSE]
    /\ destDurableSeq' = [destDurableSeq EXCEPT ![t2] = 0]
    /\ UNCHANGED <<ownerGroup, cpEpoch, srcGroup, cpFreezeSent, cpOwnerActivated,
                   movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars,
                   snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
                   netVars, pubGhostVars, oracleVars>>

\* Install snapshot cut S onto re-targeted targetGroup while source stays frozen at F.
\* Clean protocol stays in "frozen" so Step 4 installs the frozen tail (S, F]
\* and syncs outbox retirements/leases; BugRetargetSkipsTail jumps straight to
\* "dest_ready" and emits <<targetGroup, cpEpoch>> without (S, F].
RetargetInstallSnapshot ==
    /\ migPhase = "frozen"
    /\ srcGroup \in Groups /\ targetGroup \in Groups
    /\ ownerGroup = srcGroup
    /\ LET t == targetGroup
       IN /\ groupAlive[t]
          /\ ~destSnapInstalled[t]
          /\ groupFreezeState[srcGroup] = "committed"
          /\ groupFrozenEpoch[srcGroup] = cpEpoch
          /\ destSnapInstalled' = [destSnapInstalled EXCEPT ![t] = TRUE]
          /\ destDurableSeq' = [destDurableSeq EXCEPT ![t] = snapSeq]
          /\ groupReclaimed' = [groupReclaimed EXCEPT ![t] = FALSE]
          /\ groupOps' = [groupOps EXCEPT ![t] = snapOps]
          /\ groupPendingOutbox' = [groupPendingOutbox EXCEPT ![t] =
                IF BugLostOutboxIntent THEN {} ELSE snapPendingOutbox]
          /\ groupRetiredThrough' = [groupRetiredThrough EXCEPT ![t] =
                IF BugLostOutboxRetire THEN 0 ELSE snapRetiredThrough]
          /\ groupLeases' = [groupLeases EXCEPT ![t] = snapLeases]
          /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![t] = @ + 1]
          /\ migPhase' = IF BugRetargetSkipsTail THEN "dest_ready" ELSE "frozen"
          /\ inFlightPubs' = IF BugRetargetSkipsTail
                             THEN inFlightPubs \cup {<<t, cpEpoch>>}
                             ELSE inFlightPubs
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupAlive, groupActive, groupTerm, groupCommittedSeq,
                   groupPendingWrite, groupEpoch, freezeVars,
                   snapSeq, snapOps, snapPendingOutbox, snapRetiredThrough, snapLeases,
                   freezeCmds, unfreezeCmds, activateCmds, zombiePubRejected, pubGhostVars, oracleVars>>

-----------------------------------------------------------------------------
(* Group Primary Failover (With Uncommitted Log Truncation) & Coord Crash *)

\* Group primary failover at groupTerm[g] + 1:
\*   - Truncates any uncommitted write (groupPendingWrite[g])
\*   - Truncates any uncommitted freeze (groupFreezeState[g] = "appended")
\*   - Preserves quorum-committed freeze (unless BugFreezeLostOnFailover!)
\*   - Advances physical groupGroupLSN[g] (term barrier) without touching PartitionSeq
GroupFailover(g) ==
    /\ g \in Groups
    /\ groupAlive[g]
    /\ ~groupReclaimed[g]
    /\ (g = ownerGroup \/ g = srcGroup \/ g = targetGroup)
    /\ groupTerm[g] < MaxTerm
    /\ failoversSoFar < MaxFailovers
    /\ failoversSoFar' = failoversSoFar + 1
    /\ groupTerm' = [groupTerm EXCEPT ![g] = @ + 1]
    /\ groupGroupLSN' = [groupGroupLSN EXCEPT ![g] = @ + 1]
    /\ groupPendingWrite' = [groupPendingWrite EXCEPT ![g] = NoWrite]
    /\ IF groupFreezeState[g] = "appended" \/ (BugFreezeLostOnFailover /\ groupFreezeState[g] = "committed")
       THEN /\ groupFreezeState' = [groupFreezeState EXCEPT ![g] = "none"]
            /\ groupFrozenAt' = [groupFrozenAt EXCEPT ![g] = 0]
            /\ groupFrozenEpoch' = [groupFrozenEpoch EXCEPT ![g] = 0]
       ELSE UNCHANGED <<groupFreezeState, groupFrozenAt, groupFrozenEpoch>>
    /\ UNCHANGED <<cpVars, migPhase, movesStarted, coordCrashes, deathsSoFar,
                   groupAlive, groupActive, groupReclaimed,
                   groupCommittedSeq, groupEpoch, groupOps, groupPendingOutbox,
                   groupRetiredThrough, groupLeases, everFrozenAt,
                   snapVars, netVars, pubGhostVars, oracleVars>>

\* Coordinator crashes between any two active migration steps.
CoordinatorCrash ==
    /\ coordCrashes < MaxCoordCrashes
    /\ migPhase \notin {"idle", "recovering"}
    /\ coordCrashes' = coordCrashes + 1
    /\ migPhase' = "recovering"
    /\ UNCHANGED <<cpVars, movesStarted, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars, netVars, pubGhostVars, oracleVars>>

\* Coordinator recovers strictly from durable CP + alive source/target state:
\*   - NEVER peeks at a dead destination's destSnapInstalled / destDurableSeq / groupActive
\*   - NEVER skips VerifyDestDurable straight to "dest_ready"
\*   - ALWAYS recovers to "aborting" when targetGroup = "None" /\ srcGroup # "None"
CoordinatorRecover ==
    /\ migPhase = "recovering"
    /\ migPhase' =
        IF srcGroup = "None" THEN "idle"
        ELSE IF ownerGroup # srcGroup THEN
            IF cpOwnerActivated THEN "active" ELSE "published"
        ELSE IF targetGroup = "None" THEN
            "aborting"
        ELSE IF groupFreezeState[srcGroup] = "committed" /\ groupFrozenEpoch[srcGroup] = cpEpoch THEN
            "frozen"
        ELSE IF cpFreezeSent THEN
            "freezing"
        ELSE IF ~groupAlive[targetGroup] THEN
            "preparing"
        ELSE IF destSnapInstalled[targetGroup] THEN
            "snapshotted"
        ELSE
            "preparing"
    /\ UNCHANGED <<cpVars, movesStarted, coordCrashes, failoversSoFar, deathsSoFar,
                   groupBaseVars, freezeVars, snapVars, netVars, pubGhostVars, oracleVars>>

\* Quiescent terminal step (only enabled when idle, writable, and no uncommitted
\* writes or freezes remain). Deadlock freedom guarantees no wedged states!
Done ==
    /\ migPhase = "idle"
    /\ PartitionWritable
    /\ \A g \in Groups : groupPendingWrite[g] = NoWrite /\ groupFreezeState[g] = "none"
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation & Specifications *)

ProgressActions ==
    \/ \E g \in Groups : CommitGroupWrite(g)
    \/ InstallInitialSnapshot
    \/ StreamTail
    \/ SyncTailMetadata
    \/ SendFreezeCmd
    \/ \E g \in Groups, ep \in 1..MaxEpoch : DeliverFreezeCmd(g, ep)
    \/ \E g \in Groups : CommitFreeze(g)
    \/ ObserveFreeze
    \/ InstallFrozenTailStep
    \/ VerifyDestDurable
    \/ \E t \in Groups : PublishEpoch(t)
    \/ \E t \in Groups, ep \in 1..MaxEpoch : ActivateDest(t, ep)
    \/ ReclaimSource
    \/ CancelPreFreezeMigration
    \/ AbortPublishEpoch
    \/ RecoverDeadPublishedDest
    \/ \E g \in Groups, ep1 \in 1..MaxEpoch, ep2 \in 1..MaxEpoch : DeliverUnfreezeCmd(g, ep1, ep2)
    \/ CompleteAbort
    \/ \E t2 \in Groups : RetargetMigration(t2)
    \/ RetargetInstallSnapshot
    \/ CoordinatorRecover

Next ==
    \/ \E g \in Groups : AppendWrite(g)
    \/ \E g \in Groups : CommitGroupWrite(g)
    \/ \E g \in Groups : DeliverAndRetireOutbox(g)
    \/ \E g \in Groups : AcquireLease(g)
    \/ \E g \in Groups, l \in AllLeaseHandles : MutateLease(g, l)
    \/ \E g \in Groups : LinearizableRead(g)
    \/ \E t \in Groups : StartMigration(t)
    \/ InstallInitialSnapshot
    \/ StreamTail
    \/ SyncTailMetadata
    \/ SendFreezeCmd
    \/ \E g \in Groups, ep \in 1..MaxEpoch : DeliverFreezeCmd(g, ep)
    \/ \E g \in Groups : CommitFreeze(g)
    \/ ObserveFreeze
    \/ InstallFrozenTailStep
    \/ VerifyDestDurable
    \/ \E t \in Groups : PublishEpoch(t)
    \/ \E t \in Groups, ep \in 1..MaxEpoch : ActivateDest(t, ep)
    \/ ReclaimSource
    \/ \E t \in Groups : GroupDeath(t)
    \/ CancelPreFreezeMigration
    \/ AbortPublishEpoch
    \/ RecoverDeadPublishedDest
    \/ \E g \in Groups, ep1 \in 1..MaxEpoch, ep2 \in 1..MaxEpoch : DeliverUnfreezeCmd(g, ep1, ep2)
    \/ CompleteAbort
    \/ \E t \in Groups, ep \in 1..MaxEpoch : ZombiePublish(t, ep)
    \/ \E t2 \in Groups : RetargetMigration(t2)
    \/ RetargetInstallSnapshot
    \/ \E g \in Groups : GroupFailover(g)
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
\* across multi-hop moves, failovers, aborts, and retargets (even when GroupLSN
\* is smaller or larger than PartitionSeq).
MonotonicPartitionSeq ==
    \A i \in 1..Len(committedHistory) :
        committedHistory[i].seq = i

\* Every committed write is durably present on the current authoritative owner.
NoLostCommittedWrites ==
    AllCommittedOps \subseteq groupOps[ownerGroup]

\* No group ever durably stores phantom uncommitted/truncated writes!
CommittedHistoryPreserved ==
    \A g \in Groups : groupOps[g] \subseteq AllCommittedOps

\* Outbox safety:
\*   1. Every committed unretired intent remains in ownerGroup's pending outbox.
OutboxNoLostIntent ==
    (AllCommittedOps \ retiredOps) \subseteq groupPendingOutbox[ownerGroup]

\* Backward-compatible alias for OutboxNoLostIntent.
OutboxIntentsPreserved == OutboxNoLostIntent

\*   2. Durable RetiredThroughOpID watermark never regresses across migration.
OutboxRetiredMonotonic ==
    groupRetiredThrough[ownerGroup] = globalRetiredThrough

\*   3. Retired intents are never re-delivered after migration.
NoDoubleDeliveryAfterRetire ==
    ~doubleDelivered

\* Once a durable freeze at F is committed in epoch E, no group ever commits
\* > F in that same epoch E, even across primary failover or delayed unfreeze.
FreezeDurabilityAcrossFailover ==
    \A i \in 1..Len(committedHistory) :
        LET w == committedHistory[i]
        IN everFrozenAt[w.epoch] >= 0 => w.seq <= everFrozenAt[w.epoch]

\* Control plane never publishes a new owner unless source had a quorum-committed
\* freeze at F and destination was durable through F and synced RetiredThroughOpID.
NoPublishBeforeDurable ==
    (srcGroup \in Groups /\ ownerGroup # srcGroup) =>
        /\ publishedWithFreeze
        /\ publishedFreezeSeq >= 0
        /\ publishedDestDurable >= publishedFreezeSeq
        /\ destDurableSeq[ownerGroup] >= publishedFreezeSeq
        /\ publishedDestRetired = publishedSrcRetired

\* Every accepted lease mutation must be for a genuine issued handle, at
\* grantedEpoch <= groupEpoch, on the current authoritative owner at cpEpoch.
StaleLeaseFenced ==
    ~badLeaseOpObserved

\* Linearizable reads always observe all committed writes (frozen/stale sources
\* never serve stale reads).
LinearizableReadsFresh ==
    ~staleReadObserved

\* At every reachable state (including while a newly published owner is dead
\* prior to activation), at least one alive, unreclaimed group durably holds
\* all committed writes, all unretired outbox intents, and globalRetiredThrough.
SurvivingDurableCopy ==
    \E g \in Groups :
        /\ groupAlive[g]
        /\ ~groupReclaimed[g]
        /\ AllCommittedOps \subseteq groupOps[g]
        /\ (AllCommittedOps \ retiredOps) \subseteq groupPendingOutbox[g]
        /\ groupRetiredThrough[g] = globalRetiredThrough

\* Old source data is never reclaimed while source is still owner or before the
\* new owner has activated with durable state >= F (protecting dead-published-dest
\* rollback recovery!).
SafeReclaim ==
    (srcGroup \in Groups /\ groupReclaimed[srcGroup]) =>
        /\ ownerGroup # srcGroup
        /\ cpOwnerActivated
        /\ groupActive[ownerGroup]
        /\ publishedWithFreeze
        /\ publishedFreezeSeq >= 0
        /\ destDurableSeq[ownerGroup] >= publishedFreezeSeq

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Whenever any group enters a freeze state, the partition ALWAYS eventually
\* returns to an unfrozen, alive, writable state (via normal cutover, abort,
\* dead-published-dest recovery, or retarget).
NoPermanentWedge ==
    []((\E g \in Groups : groupFreezeState[g] # "none") => <>PartitionWritable)

\* EVERY started migration attempt (initial, canceled, aborted, recovered,
\* retargeted, or multi-hop) eventually resolves back to idle & writable!
EventuallyResolved ==
    [](migPhase # "idle" => <>(migPhase = "idle" /\ PartitionWritable))

=============================================================================
