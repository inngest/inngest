---------------------------- MODULE OutboxOutcome ----------------------------
EXTENDS Integers, Sequences, FiniteSets

(*
 * Formal specification of the cross-partition durable outbox protocol for
 * (SourcePartitionID, SourceOperationID, DestinationPartitionID):
 *
 *   1. Replicated SourceOperationID == PartitionSeq:
 *      Every committed outbox intent on source partition sp derives its opID
 *      directly from sp's monotonic committed PartitionSeq (srcSeq[sp][g]),
 *      never from a primary-local counter that could reset on failover or move.
 *   2. Source durable outbox & anchor lifecycle:
 *      - srcPending[sp][g]: opID -> [src, dest, anchor, state \in {"Pending"}]
 *      - srcAnchorState[sp][g][a]: "Absent" | "PendingEnqueue" | "Committed" | "Aborted"
 *        paired with guard opID srcAnchorOp[sp][g][a] and committed flag
 *        srcAnchorWasCommitted[sp][g][a].
 *      - Anchor reuse: a Committed anchor may stage a fresh intent op2 with a
 *        new guard srcAnchorOp = op2; guarded SrcAbortPending checks both
 *        PendingEnqueue and srcAnchorOp = op so a late abort for op1 cannot
 *        abort a or clear op2's guard.
 *      - Implicit commit via FirstAnchorMutation (strictly after Dst accepted op)
 *        atomically clears PendingEnqueue and resolves the attached intent.
 *      - Single-WAL-record guarded SrcAbortPending handles both rejection
 *        replies and racing abort commands via the same PendingEnqueue + opID guard.
 *      - Durable contiguous source resolution watermark srcAckedThrough[sp][g]
 *        plus sparse out-of-order resolved set srcResolvedSparse[sp][g].
 *   3. Multi-source destination durable dedup state (independent of seenRing):
 *      - dstSeq[g]: monotonic destination PartitionSeq.
 *      - dstRetiredThrough[g][sp]: monotonic durable RetiredThroughOpID per
 *        source partition sp \in SrcParts.
 *      - dstOutcomes[g][sp]: sparse durable outcome table per source partition
 *        strictly for opID > dstRetiredThrough[g][sp].
 *      - dstAppliedOps: logical side-effect oracle keyed by <<sp, op>>.
 *   4. Real 7-step live partition migration for both Src and Dst:
 *      StartMigration ("preparing") -> InstallSnap ("snapshotted") ->
 *      StreamTail ("streaming") -> SendFreezeCmd ("freezing") ->
 *      DeliverFreezeCmd (appended at FrozenTerm = term) ->
 *      CommitFreeze (requires FrozenTerm = term; failover fences uncommitted freeze) ->
 *      ObserveFreeze ("frozen") -> VerifyDestDurable ("dest_ready") ->
 *      PublishOwner ("published") -> ActivateDest ->
 *      AckActivated ("active"; refuses serving before ack) -> ReclaimSource ("idle").
 *   5. Unreliable network channels (deliverMsgs, everDelivered, replyMsgs,
 *      retireMsgs, abortCmds) with reordering, retries, duplication, drops,
 *      delayed post-retirement duplicates, out-of-order delivery, rejection,
 *      and primary failover between any steps.
 *)

CONSTANTS
    SrcParts,
    MaxOps,
    MaxSrcMoves,
    MaxDstMoves,
    MaxTotalMoves,
    MaxFailovers,
    MaxDrops,
    \* Negative control bug switches (all FALSE in clean configs)
    BugPrematureRetire,
    BugDoubleDeliverPostRetire,
    BugUncheckedAbortAfterCommit,
    BugLostOutcomeOnDestMove,
    BugLostIntentOnSrcMove,
    BugSparseBypass

ASSUME SrcParts # {}
ASSUME MaxOps >= 1
ASSUME MaxSrcMoves >= 0
ASSUME MaxDstMoves >= 0
ASSUME MaxTotalMoves >= 0
ASSUME MaxFailovers >= 0
ASSUME MaxDrops >= 0

SrcGroups == {"S1", "S2"}
DstGroups == {"D1", "D2"}
Anchors == 1..MaxOps

\* Per-op Src commits: CommitIntent (1) + 1-WAL-record resolution (1).
MaxSrcSeq == 2 * MaxOps
\* Per-op Dst commits across all SrcParts: Outcome (1) + Retire (1), +1 headroom.
MaxDstSeq == Cardinality(SrcParts) * (2 * MaxOps) + 1

MaxSrcEpoch == 1 + MaxSrcMoves
MaxDstEpoch == 1 + MaxDstMoves
MaxTerm == 1 + MaxFailovers

MigPhases == {
    "idle", "preparing", "snapshotted", "streaming",
    "freezing", "frozen", "dest_ready", "published", "active"
}
FreezeStates == {"none", "appended", "committed"}
AnchorStates == {"Absent", "PendingEnqueue", "Committed", "Aborted"}
PendingStates == {"Pending"}
Outcomes == {"Accepted", "Rejected"}

-----------------------------------------------------------------------------
(* Pure Helpers *)

EmptyFn == [x \in {} |-> 0]

FnPut(f, k, v) ==
    [x \in (DOMAIN f) \cup {k} |-> IF x = k THEN v ELSE f[x]]

FnDel(f, k) ==
    [x \in (DOMAIN f) \ {k} |-> f[x]]

FnPruneLeq(f, w) ==
    [x \in { k \in DOMAIN f : k > w } |-> f[x]]

MaxVal(a, b) == IF a >= b THEN a ELSE b

MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y
MinSet(S) == CHOOSE x \in S : \A y \in S : x <= y

OtherSrcGroup(g) == IF g = "S1" THEN "S2" ELSE "S1"
OtherDstGroup(g) == IF g = "D1" THEN "D2" ELSE "D1"

\* Advance durable contiguous source-side resolution watermark without passing
\* a still-pending intent, while bridging non-outbox PartitionSeq gaps.
\* BugSparseBypass drops the r < MinSet(pendingOps) bound so sparse resolved
\* ops above a pending op jump srcAckedThrough past the unresolved op.
NewAckedThrough(oldAcked, resolvedSet, pendingOps) ==
    LET eligible == IF pendingOps = {} \/ BugSparseBypass
                    THEN resolvedSet
                    ELSE { r \in resolvedSet : r < MinSet(pendingOps) }
    IN MaxSet({oldAcked} \cup eligible)

NewResolvedSparse(newAcked, resolvedSet) ==
    { r \in resolvedSet : r > newAcked }

PendingEntryDomain ==
    [src : SrcParts, dest : {"Dst"}, anchor : Anchors, state : PendingStates]

SrcHistoryEntry ==
    [kind : {"CommitIntent", "ResolveAccepted", "FirstAnchorMutation", "AbortPending"},
     op : 1..MaxSrcSeq, anchor : Anchors]

DstHistoryEntry ==
    [kind : {"Outcome"}, sp : SrcParts, op : 1..MaxSrcSeq, outcome : Outcomes]
    \cup [kind : {"Retire"}, sp : SrcParts, through : 1..MaxSrcSeq]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    \* Source partitions control-plane & 7-step migration state (indexed by sp \in SrcParts)
    srcOwner,               \* [SrcParts -> SrcGroups]
    srcCpEpoch,             \* [SrcParts -> 1..MaxSrcEpoch]
    srcCpOwnerActivated,    \* [SrcParts -> BOOLEAN]
    srcMigPhase,            \* [SrcParts -> MigPhases]
    srcMigFrom,             \* [SrcParts -> {"None"} \cup SrcGroups]
    srcMigTo,               \* [SrcParts -> {"None"} \cup SrcGroups]
    srcMovesStarted,        \* Bounded total count of started Src migrations

    \* Source per-partition, per-group durable & replication state
    srcActive,              \* [SrcParts -> [SrcGroups -> BOOLEAN]]
    srcReclaimed,           \* [SrcParts -> [SrcGroups -> BOOLEAN]]
    srcTerm,                \* [SrcParts -> [SrcGroups -> 1..MaxTerm]]
    srcEpoch,               \* [SrcParts -> [SrcGroups -> 0..MaxSrcEpoch]]
    srcAckedEpoch,          \* [SrcParts -> [SrcGroups -> 0..MaxSrcEpoch]]
    srcFreezeState,         \* [SrcParts -> [SrcGroups -> FreezeStates]]
    srcFrozenAt,            \* [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    srcFrozenTerm,          \* [SrcParts -> [SrcGroups -> 0..MaxTerm]]
    srcSeq,                 \* [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    srcSnapSeq,             \* [SrcParts -> 0..MaxSrcSeq]
    srcDestDurableSeq,      \* [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    srcPending,             \* [SrcParts -> [SrcGroups -> [opID -> PendingEntryDomain]]]
    srcAnchorState,         \* [SrcParts -> [SrcGroups -> [Anchors -> AnchorStates]]]
    srcAnchorOp,            \* [SrcParts -> [SrcGroups -> [Anchors -> 0..MaxSrcSeq]]]
    srcAnchorWasCommitted,  \* [SrcParts -> [SrcGroups -> [Anchors -> BOOLEAN]]]
    srcAckedThrough,        \* [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    srcResolvedSparse,      \* [SrcParts -> [SrcGroups -> SUBSET (1..MaxSrcSeq)]]
    srcTailLog,             \* [SrcParts -> Seq(SrcHistoryEntry)]

    \* Destination partition control-plane & 7-step migration state
    dstOwner,               \* Current authoritative Dst group
    dstCpEpoch,             \* Dst OwnershipEpoch in CP (starts at 1)
    dstCpOwnerActivated,    \* Whether dstOwner has acked Step 6 activation
    dstMigPhase,            \* Dst migration phase
    dstMigFrom,             \* Source group of active Dst migration ("None" when idle)
    dstMigTo,               \* Target group of active Dst migration ("None" when idle)
    dstMovesStarted,        \* Bounded count of started Dst migrations

    \* Destination per-group durable & replication state (indexed per sp \in SrcParts)
    dstActive,              \* [DstGroups -> BOOLEAN]
    dstReclaimed,           \* [DstGroups -> BOOLEAN]
    dstTerm,                \* [DstGroups -> 1..MaxTerm]
    dstEpoch,               \* [DstGroups -> 0..MaxDstEpoch]
    dstAckedEpoch,          \* [DstGroups -> 0..MaxDstEpoch]
    dstFreezeState,         \* [DstGroups -> FreezeStates]
    dstFrozenAt,            \* [DstGroups -> 0..MaxDstSeq]
    dstFrozenTerm,          \* [DstGroups -> 0..MaxTerm]
    dstSeq,                 \* [DstGroups -> 0..MaxDstSeq]
    dstSnapSeq,             \* Snapshot cut S for active Dst migration (0 when idle)
    dstDestDurableSeq,      \* [DstGroups -> 0..MaxDstSeq]
    dstRetiredThrough,      \* [DstGroups -> [SrcParts -> 0..MaxSrcSeq]]
    dstOutcomes,            \* [DstGroups -> [SrcParts -> [opID -> Outcomes]]]
    dstTailLog,             \* Committed Dst WAL tail (S, F] for active Dst migration

    \* Unreliable network channels
    deliverMsgs,            \* SUBSET (SrcParts \X (1..MaxSrcSeq))
    everDelivered,          \* SUBSET (SrcParts \X (1..MaxSrcSeq))
    replyMsgs,              \* SUBSET (SrcParts \X (1..MaxSrcSeq) \X Outcomes)
    retireMsgs,             \* SUBSET (SrcParts \X (1..MaxSrcSeq))
    abortCmds,              \* SUBSET (SrcParts \X (1..MaxSrcSeq))

    \* Fault counters & oracles
    opsStarted,             \* [SrcParts -> 0..MaxOps] committed intents per source
    nextAnchor,             \* [SrcParts -> 1..(MaxOps + 1)] next unused anchor per source
    failoversSoFar,         \* Bounded count of primary failovers across Src & Dst
    dropsSoFar,             \* Bounded count of network message drops
    opAnchor,               \* [SrcParts -> [opID -> Anchors]] immutable anchor per opID
    allCommittedIntents,    \* [SrcParts -> SUBSET (1..MaxSrcSeq)]
    globalSrcSeq,           \* [SrcParts -> 0..MaxSrcSeq]
    globalDstSeq,           \* 0..MaxDstSeq
    globalSrcResolved,      \* [SrcParts -> SUBSET (1..MaxSrcSeq)]
    globalSrcAckedThrough,  \* [SrcParts -> 0..MaxSrcSeq]
    everImplicitlyCommitted,\* [SrcParts -> SUBSET (1..MaxSrcSeq)] opIDs implicitly committed
    racingAbortIssued,      \* [SrcParts -> BOOLEAN] at most one racing abortCmd per source
    abortedAfterCommit,     \* TRUE if AbortPending ever overwrote Committed -> Aborted
    dstAppliedOps,          \* SUBSET (SrcParts \X (1..MaxSrcSeq)) logical side effects
    doubleApplied,          \* TRUE if any <<sp, opID>> was ever applied more than once
    globalDstOutcomes,      \* [SrcParts -> [opID -> Outcomes]]
    globalDstRetiredThrough,\* [SrcParts -> 0..MaxSrcSeq]
    servedBeforeAck         \* TRUE if any group ever served before OwnerActivated

srcCpVars == <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigPhase,
               srcMigFrom, srcMigTo, srcMovesStarted>>
srcGroupVars == <<srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                  srcFreezeState, srcFrozenAt, srcFrozenTerm,
                  srcSeq, srcSnapSeq, srcDestDurableSeq,
                  srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                  srcAckedThrough, srcResolvedSparse, srcTailLog>>
dstCpVars == <<dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigPhase,
               dstMigFrom, dstMigTo, dstMovesStarted>>
dstGroupVars == <<dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                  dstFreezeState, dstFrozenAt, dstFrozenTerm,
                  dstSeq, dstSnapSeq, dstDestDurableSeq,
                  dstRetiredThrough, dstOutcomes, dstTailLog>>
netVars == <<deliverMsgs, everDelivered, replyMsgs, retireMsgs, abortCmds>>
oracleVars == <<opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                allCommittedIntents, globalSrcSeq, globalDstSeq,
                globalSrcResolved, globalSrcAckedThrough,
                everImplicitlyCommitted, racingAbortIssued,
                abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                globalDstRetiredThrough, servedBeforeAck>>

vars == <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigPhase,
          srcMigFrom, srcMigTo, srcMovesStarted,
          srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
          srcFreezeState, srcFrozenAt, srcFrozenTerm,
          srcSeq, srcSnapSeq, srcDestDurableSeq,
          srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
          srcAckedThrough, srcResolvedSparse, srcTailLog,
          dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigPhase,
          dstMigFrom, dstMigTo, dstMovesStarted,
          dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
          dstFreezeState, dstFrozenAt, dstFrozenTerm,
          dstSeq, dstSnapSeq, dstDestDurableSeq,
          dstRetiredThrough, dstOutcomes, dstTailLog,
          deliverMsgs, everDelivered, replyMsgs, retireMsgs, abortCmds,
          opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
          allCommittedIntents, globalSrcSeq, globalDstSeq,
          globalSrcResolved, globalSrcAckedThrough,
          everImplicitlyCommitted, racingAbortIssued,
          abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
          globalDstRetiredThrough, servedBeforeAck>>

-----------------------------------------------------------------------------
(* Freeze & Writability Predicates *)

\* A deposed primary's uncommitted freeze (FrozenTerm < term) is fenced by term
\* on primary failover and does NOT freeze the new primary.
SrcEffectivelyFrozen(sp, g) ==
    \/ srcFreezeState[sp][g] = "committed"
    \/ (srcFreezeState[sp][g] = "appended" /\ srcFrozenTerm[sp][g] = srcTerm[sp][g])

DstEffectivelyFrozen(g) ==
    \/ dstFreezeState[g] = "committed"
    \/ (dstFreezeState[g] = "appended" /\ dstFrozenTerm[g] = dstTerm[g])

\* Strictly group-local serving check: refuses serving when frozen, reclaimed,
\* inactive, or before OwnerActivated (epoch > ackedEpoch).
SrcLocallyWritable(sp, g) ==
    /\ srcActive[sp][g]
    /\ ~srcReclaimed[sp][g]
    /\ srcEpoch[sp][g] > 0
    /\ srcEpoch[sp][g] <= srcAckedEpoch[sp][g]
    /\ ~SrcEffectivelyFrozen(sp, g)

DstLocallyWritable(g) ==
    /\ dstActive[g]
    /\ ~dstReclaimed[g]
    /\ dstEpoch[g] > 0
    /\ dstEpoch[g] <= dstAckedEpoch[g]
    /\ ~DstEffectivelyFrozen(g)

SrcPartitionWritable(sp) ==
    /\ srcActive[sp][srcOwner[sp]]
    /\ ~srcReclaimed[sp][srcOwner[sp]]
    /\ srcCpOwnerActivated[sp]
    /\ srcEpoch[sp][srcOwner[sp]] = srcCpEpoch[sp]
    /\ srcEpoch[sp][srcOwner[sp]] <= srcAckedEpoch[sp][srcOwner[sp]]
    /\ ~SrcEffectivelyFrozen(sp, srcOwner[sp])

DstPartitionWritable ==
    /\ dstActive[dstOwner]
    /\ ~dstReclaimed[dstOwner]
    /\ dstCpOwnerActivated
    /\ dstEpoch[dstOwner] = dstCpEpoch
    /\ dstEpoch[dstOwner] <= dstAckedEpoch[dstOwner]
    /\ ~DstEffectivelyFrozen(dstOwner)

\* Migration phases during which committed mutations append to the active tail log (S, F].
SrcTailCaptureActive(sp) ==
    srcMigPhase[sp] \in {"snapshotted", "streaming", "freezing"}

DstTailCaptureActive ==
    dstMigPhase \in {"snapshotted", "streaming", "freezing"}

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ srcOwner \in [SrcParts -> SrcGroups]
    /\ srcCpEpoch \in [SrcParts -> 1..MaxSrcEpoch]
    /\ srcCpOwnerActivated \in [SrcParts -> BOOLEAN]
    /\ srcMigPhase \in [SrcParts -> MigPhases]
    /\ srcMigFrom \in [SrcParts -> {"None"} \cup SrcGroups]
    /\ srcMigTo \in [SrcParts -> {"None"} \cup SrcGroups]
    /\ srcMovesStarted \in 0..MaxSrcMoves
    /\ srcActive \in [SrcParts -> [SrcGroups -> BOOLEAN]]
    /\ srcReclaimed \in [SrcParts -> [SrcGroups -> BOOLEAN]]
    /\ srcTerm \in [SrcParts -> [SrcGroups -> 1..MaxTerm]]
    /\ srcEpoch \in [SrcParts -> [SrcGroups -> 0..MaxSrcEpoch]]
    /\ srcAckedEpoch \in [SrcParts -> [SrcGroups -> 0..MaxSrcEpoch]]
    /\ srcFreezeState \in [SrcParts -> [SrcGroups -> FreezeStates]]
    /\ srcFrozenAt \in [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    /\ srcFrozenTerm \in [SrcParts -> [SrcGroups -> 0..MaxTerm]]
    /\ srcSeq \in [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    /\ srcSnapSeq \in [SrcParts -> 0..MaxSrcSeq]
    /\ srcDestDurableSeq \in [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    /\ \A sp \in SrcParts, g \in SrcGroups :
        /\ DOMAIN srcPending[sp][g] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN srcPending[sp][g] : srcPending[sp][g][op] \in PendingEntryDomain
    /\ srcAnchorState \in [SrcParts -> [SrcGroups -> [Anchors -> AnchorStates]]]
    /\ srcAnchorOp \in [SrcParts -> [SrcGroups -> [Anchors -> 0..MaxSrcSeq]]]
    /\ srcAnchorWasCommitted \in [SrcParts -> [SrcGroups -> [Anchors -> BOOLEAN]]]
    /\ srcAckedThrough \in [SrcParts -> [SrcGroups -> 0..MaxSrcSeq]]
    /\ srcResolvedSparse \in [SrcParts -> [SrcGroups -> SUBSET (1..MaxSrcSeq)]]
    /\ \A sp \in SrcParts :
        /\ Len(srcTailLog[sp]) <= MaxSrcSeq
        /\ \A i \in 1..Len(srcTailLog[sp]) : srcTailLog[sp][i] \in SrcHistoryEntry
    /\ dstOwner \in DstGroups
    /\ dstCpEpoch \in 1..MaxDstEpoch
    /\ dstCpOwnerActivated \in BOOLEAN
    /\ dstMigPhase \in MigPhases
    /\ dstMigFrom \in {"None"} \cup DstGroups
    /\ dstMigTo \in {"None"} \cup DstGroups
    /\ dstMovesStarted \in 0..MaxDstMoves
    /\ dstActive \in [DstGroups -> BOOLEAN]
    /\ dstReclaimed \in [DstGroups -> BOOLEAN]
    /\ dstTerm \in [DstGroups -> 1..MaxTerm]
    /\ dstEpoch \in [DstGroups -> 0..MaxDstEpoch]
    /\ dstAckedEpoch \in [DstGroups -> 0..MaxDstEpoch]
    /\ dstFreezeState \in [DstGroups -> FreezeStates]
    /\ dstFrozenAt \in [DstGroups -> 0..MaxDstSeq]
    /\ dstFrozenTerm \in [DstGroups -> 0..MaxTerm]
    /\ dstSeq \in [DstGroups -> 0..MaxDstSeq]
    /\ dstSnapSeq \in 0..MaxDstSeq
    /\ dstDestDurableSeq \in [DstGroups -> 0..MaxDstSeq]
    /\ dstRetiredThrough \in [DstGroups -> [SrcParts -> 0..MaxSrcSeq]]
    /\ \A g \in DstGroups, sp \in SrcParts :
        /\ DOMAIN dstOutcomes[g][sp] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN dstOutcomes[g][sp] : dstOutcomes[g][sp][op] \in Outcomes
    /\ Len(dstTailLog) <= MaxDstSeq
    /\ \A i \in 1..Len(dstTailLog) : dstTailLog[i] \in DstHistoryEntry
    /\ deliverMsgs \subseteq (SrcParts \X (1..MaxSrcSeq))
    /\ everDelivered \subseteq (SrcParts \X (1..MaxSrcSeq))
    /\ replyMsgs \subseteq (SrcParts \X (1..MaxSrcSeq) \X Outcomes)
    /\ retireMsgs \subseteq (SrcParts \X (1..MaxSrcSeq))
    /\ abortCmds \subseteq (SrcParts \X (1..MaxSrcSeq))
    /\ opsStarted \in [SrcParts -> 0..MaxOps]
    /\ nextAnchor \in [SrcParts -> 1..(MaxOps + 1)]
    /\ failoversSoFar \in 0..MaxFailovers
    /\ dropsSoFar \in 0..MaxDrops
    /\ \A sp \in SrcParts :
        /\ DOMAIN opAnchor[sp] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN opAnchor[sp] : opAnchor[sp][op] \in Anchors
    /\ allCommittedIntents \in [SrcParts -> SUBSET (1..MaxSrcSeq)]
    /\ globalSrcSeq \in [SrcParts -> 0..MaxSrcSeq]
    /\ globalDstSeq \in 0..MaxDstSeq
    /\ \A sp \in SrcParts : globalSrcResolved[sp] \subseteq allCommittedIntents[sp]
    /\ globalSrcAckedThrough \in [SrcParts -> 0..MaxSrcSeq]
    /\ everImplicitlyCommitted \in [SrcParts -> SUBSET (1..MaxSrcSeq)]
    /\ racingAbortIssued \in [SrcParts -> BOOLEAN]
    /\ abortedAfterCommit \in BOOLEAN
    /\ dstAppliedOps \subseteq (SrcParts \X (1..MaxSrcSeq))
    /\ doubleApplied \in BOOLEAN
    /\ \A sp \in SrcParts :
        /\ DOMAIN globalDstOutcomes[sp] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN globalDstOutcomes[sp] : globalDstOutcomes[sp][op] \in Outcomes
    /\ globalDstRetiredThrough \in [SrcParts -> 0..MaxSrcSeq]
    /\ servedBeforeAck \in BOOLEAN

Init ==
    /\ srcOwner = [sp \in SrcParts |-> "S1"]
    /\ srcCpEpoch = [sp \in SrcParts |-> 1]
    /\ srcCpOwnerActivated = [sp \in SrcParts |-> TRUE]
    /\ srcMigPhase = [sp \in SrcParts |-> "idle"]
    /\ srcMigFrom = [sp \in SrcParts |-> "None"]
    /\ srcMigTo = [sp \in SrcParts |-> "None"]
    /\ srcMovesStarted = 0
    /\ srcActive = [sp \in SrcParts |-> [g \in SrcGroups |-> g = "S1"]]
    /\ srcReclaimed = [sp \in SrcParts |-> [g \in SrcGroups |-> FALSE]]
    /\ srcTerm = [sp \in SrcParts |-> [g \in SrcGroups |-> 1]]
    /\ srcEpoch = [sp \in SrcParts |-> [g \in SrcGroups |-> IF g = "S1" THEN 1 ELSE 0]]
    /\ srcAckedEpoch = [sp \in SrcParts |-> [g \in SrcGroups |-> IF g = "S1" THEN 1 ELSE 0]]
    /\ srcFreezeState = [sp \in SrcParts |-> [g \in SrcGroups |-> "none"]]
    /\ srcFrozenAt = [sp \in SrcParts |-> [g \in SrcGroups |-> 0]]
    /\ srcFrozenTerm = [sp \in SrcParts |-> [g \in SrcGroups |-> 0]]
    /\ srcSeq = [sp \in SrcParts |-> [g \in SrcGroups |-> 0]]
    /\ srcSnapSeq = [sp \in SrcParts |-> 0]
    /\ srcDestDurableSeq = [sp \in SrcParts |-> [g \in SrcGroups |-> 0]]
    /\ srcPending = [sp \in SrcParts |-> [g \in SrcGroups |-> EmptyFn]]
    /\ srcAnchorState = [sp \in SrcParts |-> [g \in SrcGroups |-> [a \in Anchors |-> "Absent"]]]
    /\ srcAnchorOp = [sp \in SrcParts |-> [g \in SrcGroups |-> [a \in Anchors |-> 0]]]
    /\ srcAnchorWasCommitted = [sp \in SrcParts |-> [g \in SrcGroups |-> [a \in Anchors |-> FALSE]]]
    /\ srcAckedThrough = [sp \in SrcParts |-> [g \in SrcGroups |-> 0]]
    /\ srcResolvedSparse = [sp \in SrcParts |-> [g \in SrcGroups |-> {}]]
    /\ srcTailLog = [sp \in SrcParts |-> <<>>]
    /\ dstOwner = "D1"
    /\ dstCpEpoch = 1
    /\ dstCpOwnerActivated = TRUE
    /\ dstMigPhase = "idle"
    /\ dstMigFrom = "None"
    /\ dstMigTo = "None"
    /\ dstMovesStarted = 0
    /\ dstActive = [g \in DstGroups |-> g = "D1"]
    /\ dstReclaimed = [g \in DstGroups |-> FALSE]
    /\ dstTerm = [g \in DstGroups |-> 1]
    /\ dstEpoch = [g \in DstGroups |-> IF g = "D1" THEN 1 ELSE 0]
    /\ dstAckedEpoch = [g \in DstGroups |-> IF g = "D1" THEN 1 ELSE 0]
    /\ dstFreezeState = [g \in DstGroups |-> "none"]
    /\ dstFrozenAt = [g \in DstGroups |-> 0]
    /\ dstFrozenTerm = [g \in DstGroups |-> 0]
    /\ dstSeq = [g \in DstGroups |-> 0]
    /\ dstSnapSeq = 0
    /\ dstDestDurableSeq = [g \in DstGroups |-> 0]
    /\ dstRetiredThrough = [g \in DstGroups |-> [sp \in SrcParts |-> 0]]
    /\ dstOutcomes = [g \in DstGroups |-> [sp \in SrcParts |-> EmptyFn]]
    /\ dstTailLog = <<>>
    /\ deliverMsgs = {}
    /\ everDelivered = {}
    /\ replyMsgs = {}
    /\ retireMsgs = {}
    /\ abortCmds = {}
    /\ opsStarted = [sp \in SrcParts |-> 0]
    /\ nextAnchor = [sp \in SrcParts |-> 1]
    /\ failoversSoFar = 0
    /\ dropsSoFar = 0
    /\ opAnchor = [sp \in SrcParts |-> EmptyFn]
    /\ allCommittedIntents = [sp \in SrcParts |-> {}]
    /\ globalSrcSeq = [sp \in SrcParts |-> 0]
    /\ globalDstSeq = 0
    /\ globalSrcResolved = [sp \in SrcParts |-> {}]
    /\ globalSrcAckedThrough = [sp \in SrcParts |-> 0]
    /\ everImplicitlyCommitted = [sp \in SrcParts |-> {}]
    /\ racingAbortIssued = [sp \in SrcParts |-> FALSE]
    /\ abortedAfterCommit = FALSE
    /\ dstAppliedOps = {}
    /\ doubleApplied = FALSE
    /\ globalDstOutcomes = [sp \in SrcParts |-> EmptyFn]
    /\ globalDstRetiredThrough = [sp \in SrcParts |-> 0]
    /\ servedBeforeAck = FALSE

-----------------------------------------------------------------------------
(* Source Outbox Protocol Actions *)

\* Commit a durable outbox intent whose SourceOperationID == srcSeq[sp][g] + 1.
\* Targets either the next unused "Absent" anchor (symmetry breaking) or reuses
\* an already-"Committed" anchor with a fresh guard srcAnchorOp = op so that
\* guardOpID == opID in SrcAbortPending is genuinely exercised.
SrcCommitIntent(sp, g, a) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ a \in Anchors
    /\ SrcLocallyWritable(sp, g)
    /\ opsStarted[sp] < MaxOps
    /\ srcSeq[sp][g] < MaxSrcSeq
    /\ \/ (a = nextAnchor[sp] /\ srcAnchorState[sp][g][a] = "Absent")
       \/ (a < nextAnchor[sp] /\ srcAnchorState[sp][g][a] = "Committed")
    /\ LET op == srcSeq[sp][g] + 1
           entry == [src |-> sp, dest |-> "Dst", anchor |-> a, state |-> "Pending"]
           histRec == [kind |-> "CommitIntent", op |-> op, anchor |-> a]
       IN /\ srcSeq' = [srcSeq EXCEPT ![sp][g] = op]
          /\ srcPending' = [srcPending EXCEPT ![sp][g] = FnPut(@, op, entry)]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][g][a] = "PendingEnqueue"]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][g][a] = op]
          /\ srcTailLog' = [srcTailLog EXCEPT ![sp] =
                IF SrcTailCaptureActive(sp) THEN Append(@, histRec) ELSE @]
          /\ opsStarted' = [opsStarted EXCEPT ![sp] = @ + 1]
          /\ nextAnchor' = [nextAnchor EXCEPT ![sp] =
                IF a = @ THEN @ + 1 ELSE @]
          /\ opAnchor' = [opAnchor EXCEPT ![sp] = FnPut(@, op, a)]
          /\ allCommittedIntents' = [allCommittedIntents EXCEPT ![sp] = @ \cup {op}]
          /\ globalSrcSeq' = [globalSrcSeq EXCEPT ![sp] = op]
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse,
                   dstCpVars, dstGroupVars, netVars,
                   failoversSoFar, dropsSoFar, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Dispatch or retry a pending outbox intent to Dst:
\* enabled for initial send and for retries after a lost reply.
SrcSendDeliver(sp, g, op) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(sp, g)
    /\ op \in DOMAIN srcPending[sp][g]
    /\ <<sp, op>> \notin deliverMsgs
    /\ (<<sp, op>> \notin everDelivered \/ ~\E out \in Outcomes : <<sp, op, out>> \in replyMsgs)
    /\ deliverMsgs' = deliverMsgs \cup {<<sp, op>>}
    /\ everDelivered' = everDelivered \cup {<<sp, op>>}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   replyMsgs, retireMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Source receives Accepted outcome from Dst: atomically commits the anchor
\* (if still PendingEnqueue for op), deletes the pending intent, and advances
\* durable contiguous srcAckedThrough[sp][g] / sparse srcResolvedSparse[sp][g].
SrcResolveAccepted(sp, g, op) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(sp, g)
    /\ op \in DOMAIN srcPending[sp][g]
    /\ <<sp, op, "Accepted">> \in replyMsgs
    /\ srcSeq[sp][g] < MaxSrcSeq
    /\ LET a == srcPending[sp][g][op].anchor
           newPending == FnDel(srcPending[sp][g], op)
           resSet == srcResolvedSparse[sp][g] \cup {op}
           newAcked == NewAckedThrough(srcAckedThrough[sp][g], resSet, DOMAIN newPending)
           newSparse == NewResolvedSparse(newAcked, resSet)
           newSeq == srcSeq[sp][g] + 1
           histRec == [kind |-> "ResolveAccepted", op |-> op, anchor |-> a]
       IN /\ srcSeq' = [srcSeq EXCEPT ![sp][g] = newSeq]
          /\ srcPending' = [srcPending EXCEPT ![sp][g] = newPending]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][g][a] =
                IF @ = "PendingEnqueue" /\ srcAnchorOp[sp][g][a] = op THEN "Committed" ELSE @]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][g][a] =
                IF srcAnchorState[sp][g][a] = "PendingEnqueue" /\ @ = op THEN 0 ELSE @]
          /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][g][a] = TRUE]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][g] = newAcked]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][g] = newSparse]
          /\ srcTailLog' = [srcTailLog EXCEPT ![sp] =
                IF SrcTailCaptureActive(sp) THEN Append(@, histRec) ELSE @]
          /\ globalSrcSeq' = [globalSrcSeq EXCEPT ![sp] = newSeq]
          /\ globalSrcResolved' = [globalSrcResolved EXCEPT ![sp] = @ \cup {op}]
          /\ globalSrcAckedThrough' = [globalSrcAckedThrough EXCEPT ![sp] = MaxVal(@, newAcked)]
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   dstCpVars, dstGroupVars, netVars,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalDstSeq,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Implicit commit on first anchor mutation (strictly after Dst accepted op):
\* atomically clears PendingEnqueue -> Committed and resolves the attached
\* outbox intent in 1 Src WAL record.
FirstAnchorMutation(sp, g, a) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ a \in Anchors
    /\ SrcLocallyWritable(sp, g)
    /\ srcAnchorState[sp][g][a] = "PendingEnqueue"
    /\ srcSeq[sp][g] < MaxSrcSeq
    /\ LET op == srcAnchorOp[sp][g][a]
       IN /\ op \in DOMAIN srcPending[sp][g]
          /\ op \in DOMAIN globalDstOutcomes[sp]
          /\ globalDstOutcomes[sp][op] = "Accepted"
          /\ LET newPending == FnDel(srcPending[sp][g], op)
                 resSet == srcResolvedSparse[sp][g] \cup {op}
                 newAcked == NewAckedThrough(srcAckedThrough[sp][g], resSet, DOMAIN newPending)
                 newSparse == NewResolvedSparse(newAcked, resSet)
                 newSeq == srcSeq[sp][g] + 1
                 histRec == [kind |-> "FirstAnchorMutation", op |-> op, anchor |-> a]
             IN /\ srcSeq' = [srcSeq EXCEPT ![sp][g] = newSeq]
                /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][g][a] = "Committed"]
                /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][g][a] = 0]
                /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][g][a] = TRUE]
                /\ srcPending' = [srcPending EXCEPT ![sp][g] = newPending]
                /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][g] = newAcked]
                /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][g] = newSparse]
                /\ srcTailLog' = [srcTailLog EXCEPT ![sp] =
                      IF SrcTailCaptureActive(sp) THEN Append(@, histRec) ELSE @]
                /\ globalSrcSeq' = [globalSrcSeq EXCEPT ![sp] = newSeq]
                /\ everImplicitlyCommitted' = [everImplicitlyCommitted EXCEPT ![sp] = @ \cup {op}]
                /\ globalSrcResolved' = [globalSrcResolved EXCEPT ![sp] = @ \cup {op}]
                /\ globalSrcAckedThrough' = [globalSrcAckedThrough EXCEPT ![sp] = MaxVal(@, newAcked)]
                /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   dstCpVars, dstGroupVars, netVars,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalDstSeq,
                   racingAbortIssued, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Delayed/stale abort command targeting an op whose anchor was already
\* implicitly committed by FirstAnchorMutation (for example, a stale outbox
\* worker retrying after cache/TTL expiry and issuing a guarded AbortPending
\* RPC). SrcAbortPending must enforce PendingEnqueue /\ srcAnchorOp[a] = op
\* so this stale command is safely fenced both when the anchor stays Committed
\* and when the anchor is reused for a newer intent op2 # op.
IssueRacingAbort(sp, op) ==
    /\ sp \in SrcParts
    /\ op \in everImplicitlyCommitted[sp]
    /\ ~racingAbortIssued[sp]
    /\ abortCmds' = abortCmds \cup {<<sp, op>>}
    /\ racingAbortIssued' = [racingAbortIssued EXCEPT ![sp] = TRUE]
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, retireMsgs,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes, globalDstRetiredThrough,
                   servedBeforeAck>>

\* Unified 1-WAL-record guarded AbortPending(anchor, opID):
\*   - Handles both direct rejection replies (<<sp, op, "Rejected">> \in replyMsgs
\*     from "Pending" in 1 Src WAL record) and delayed racing abortCmds.
\*   - Clean protocol enforces canAbort == (PendingEnqueue /\ srcAnchorOp[a] = op).
\*     If already Committed or reused with a newer op2 # op, treats the abort as
\*     a no-op. If a reused previously-committed anchor's fresh op2 is rejected,
\*     clears PendingEnqueue(op2) back to Committed rather than Aborted.
\*   - BugUncheckedAbortAfterCommit drops the canAbort guard inside this action.
SrcAbortPending(sp, g, op) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(sp, g)
    /\ op \in DOMAIN opAnchor[sp]
    /\ \/ (<<sp, op, "Rejected">> \in replyMsgs /\ op \in DOMAIN srcPending[sp][g])
       \/ (<<sp, op>> \in abortCmds)
    /\ LET a == opAnchor[sp][op]
           inPending == op \in DOMAIN srcPending[sp][g]
           canAbort == (srcAnchorState[sp][g][a] = "PendingEnqueue" /\ srcAnchorOp[sp][g][a] = op)
           doAbort == canAbort \/ BugUncheckedAbortAfterCommit
           wasComm == srcAnchorWasCommitted[sp][g][a]
           nextState == IF BugUncheckedAbortAfterCommit /\ ~canAbort
                        THEN "Aborted"
                        ELSE IF wasComm THEN "Committed" ELSE "Aborted"
       IN /\ (inPending => srcSeq[sp][g] < MaxSrcSeq)
          /\ abortCmds' = abortCmds \ {<<sp, op>>}
          /\ IF doAbort
             THEN /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][g][a] = nextState]
                  /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][g][a] = 0]
                  /\ abortedAfterCommit' = (abortedAfterCommit \/ (nextState = "Aborted" /\ wasComm))
             ELSE UNCHANGED <<srcAnchorState, srcAnchorOp, abortedAfterCommit>>
          /\ IF inPending
             THEN LET newPending == FnDel(srcPending[sp][g], op)
                      resSet == srcResolvedSparse[sp][g] \cup {op}
                      newAcked == NewAckedThrough(srcAckedThrough[sp][g], resSet, DOMAIN newPending)
                      newSparse == NewResolvedSparse(newAcked, resSet)
                      newSeq == srcSeq[sp][g] + 1
                      histRec == [kind |-> "AbortPending", op |-> op, anchor |-> a]
                  IN /\ srcSeq' = [srcSeq EXCEPT ![sp][g] = newSeq]
                     /\ srcPending' = [srcPending EXCEPT ![sp][g] = newPending]
                     /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][g] = newAcked]
                     /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][g] = newSparse]
                     /\ srcTailLog' = [srcTailLog EXCEPT ![sp] =
                           IF SrcTailCaptureActive(sp) THEN Append(@, histRec) ELSE @]
                     /\ globalSrcSeq' = [globalSrcSeq EXCEPT ![sp] = newSeq]
                     /\ globalSrcResolved' = [globalSrcResolved EXCEPT ![sp] = @ \cup {op}]
                     /\ globalSrcAckedThrough' = [globalSrcAckedThrough EXCEPT ![sp] = MaxVal(@, newAcked)]
             ELSE UNCHANGED <<srcSeq, srcPending, srcAckedThrough, srcResolvedSparse,
                              srcTailLog, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough>>
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq, srcAnchorWasCommitted,
                   dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, retireMsgs,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalDstSeq,
                   everImplicitlyCommitted, racingAbortIssued,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Source emits durable retirement proof RetireMsg(sp, srcAckedThrough[sp][g])
\* proving sp has durably resolved every outbox operation <= srcAckedThrough[sp][g].
SrcSendRetire(sp, g) ==
    /\ sp \in SrcParts
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(sp, g)
    /\ srcAckedThrough[sp][g] > 0
    /\ <<sp, srcAckedThrough[sp][g]>> \notin retireMsgs
    /\ retireMsgs' = retireMsgs \cup {<<sp, srcAckedThrough[sp][g]>>}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated[sp] \/ g # srcOwner[sp])
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

-----------------------------------------------------------------------------
(* Destination Durable Dedup & Retirement Actions *)

\* First-time processing of an unretired, unseen delivery for source sp on Dst.
\* Clean protocol requires op > dstRetiredThrough[g][sp].
\* BugDoubleDeliverPostRetire drops the dstRetiredThrough[g][sp] check right here
\* on the fresh-delivery path, causing a delayed post-retire duplicate to re-apply.
DstProcessFresh(g, sp, op, outcome) ==
    /\ g \in DstGroups
    /\ sp \in SrcParts
    /\ DstLocallyWritable(g)
    /\ outcome \in Outcomes
    /\ \/ (<<sp, op>> \in deliverMsgs /\ op > dstRetiredThrough[g][sp])
       \/ (BugDoubleDeliverPostRetire /\ <<sp, op>> \in everDelivered /\ op <= dstRetiredThrough[g][sp])
    /\ op \notin DOMAIN dstOutcomes[g][sp]
    /\ dstSeq[g] < MaxDstSeq
    /\ LET newSeq == dstSeq[g] + 1
           histRec == [kind |-> "Outcome", sp |-> sp, op |-> op, outcome |-> outcome]
       IN /\ dstSeq' = [dstSeq EXCEPT ![g] = newSeq]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![g][sp] = FnPut(@, op, outcome)]
          /\ dstTailLog' = IF DstTailCaptureActive THEN Append(dstTailLog, histRec) ELSE dstTailLog
          /\ deliverMsgs' = deliverMsgs \ {<<sp, op>>}
          /\ replyMsgs' = replyMsgs \cup {<<sp, op, outcome>>}
          /\ globalDstSeq' = newSeq
          /\ globalDstOutcomes' = [globalDstOutcomes EXCEPT ![sp] = FnPut(@, op, outcome)]
          /\ IF outcome = "Accepted"
             THEN /\ doubleApplied' = (doubleApplied \/ (<<sp, op>> \in dstAppliedOps))
                  /\ dstAppliedOps' = dstAppliedOps \cup {<<sp, op>>}
             ELSE UNCHANGED <<dstAppliedOps, doubleApplied>>
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstActive, dstReclaimed, dstTerm,
                   dstEpoch, dstAckedEpoch, dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSnapSeq, dstDestDurableSeq, dstRetiredThrough,
                   everDelivered, retireMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, globalDstRetiredThrough>>

\* Idempotent duplicate delivery for an op still in durable dstOutcomes[g][sp]:
\* consumes the retried delivery and returns the exact durable outcome with zero
\* re-application.
DstReplayCachedOutcome(g, sp, op) ==
    /\ g \in DstGroups
    /\ sp \in SrcParts
    /\ DstLocallyWritable(g)
    /\ <<sp, op>> \in deliverMsgs
    /\ op > dstRetiredThrough[g][sp]
    /\ op \in DOMAIN dstOutcomes[g][sp]
    /\ LET out == dstOutcomes[g][sp][op]
       IN /\ deliverMsgs' = deliverMsgs \ {<<sp, op>>}
          /\ replyMsgs' = replyMsgs \cup {<<sp, op, out>>}
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   everDelivered, retireMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Clean O(1) rejection of a delayed duplicate delivery arriving after retirement
\* (op <= dstRetiredThrough[g][sp]): consumes the duplicate with zero re-application.
DstIgnorePostRetireDup(g, sp, op) ==
    /\ ~BugDoubleDeliverPostRetire
    /\ g \in DstGroups
    /\ sp \in SrcParts
    /\ DstLocallyWritable(g)
    /\ op <= dstRetiredThrough[g][sp]
    /\ (<<sp, op>> \in deliverMsgs \/ <<sp, op>> \in everDelivered)
    /\ deliverMsgs' = deliverMsgs \ {<<sp, op>>}
    /\ everDelivered' = everDelivered \ {<<sp, op>>}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   replyMsgs, retireMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Destination applies a durable retirement proof RetireMsg(sp, k) from source sp:
\* monotonically advances dstRetiredThrough[g][sp] and atomically prunes all sparse
\* outcomes <= k for sp only (leaving every other source partition untouched).
\* BugPrematureRetire drops the <<sp, k>> \in retireMsgs proof check.
DstApplyRetire(g, sp, k) ==
    /\ g \in DstGroups
    /\ sp \in SrcParts
    /\ DstLocallyWritable(g)
    /\ \/ <<sp, k>> \in retireMsgs
       \/ (BugPrematureRetire /\ k \in DOMAIN dstOutcomes[g][sp])
    /\ k > dstRetiredThrough[g][sp]
    /\ dstSeq[g] < MaxDstSeq
    /\ LET newSeq == dstSeq[g] + 1
           histRec == [kind |-> "Retire", sp |-> sp, through |-> k]
       IN /\ dstSeq' = [dstSeq EXCEPT ![g] = newSeq]
          /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![g][sp] = k]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![g][sp] = FnPruneLeq(@, k)]
          /\ dstTailLog' = IF DstTailCaptureActive THEN Append(dstTailLog, histRec) ELSE dstTailLog
          /\ globalDstSeq' = newSeq
          /\ globalDstRetiredThrough' = [globalDstRetiredThrough EXCEPT ![sp] = MaxVal(@, k)]
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstActive, dstReclaimed, dstTerm,
                   dstEpoch, dstAckedEpoch, dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSnapSeq, dstDestDurableSeq,
                   netVars, opsStarted, nextAnchor, failoversSoFar, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes>>

-----------------------------------------------------------------------------
(* Network Faults & Load-Bearing Primary Failovers *)

\* Drop an in-flight reply (forcing SrcSendDeliver retry and durable dedup on Dst).
DropReply(m) ==
    /\ dropsSoFar < MaxDrops
    /\ m \in replyMsgs
    /\ m[2] \in DOMAIN srcPending[m[1]][srcOwner[m[1]]]
    /\ replyMsgs' = replyMsgs \ {m}
    /\ dropsSoFar' = dropsSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, retireMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Drop an in-flight retirement proof (forcing Src to re-emit RetireMsg).
DropRetire(m) ==
    /\ dropsSoFar < MaxDrops
    /\ m \in retireMsgs
    /\ m[2] > dstRetiredThrough[dstOwner][m[1]]
    /\ retireMsgs' = retireMsgs \ {m}
    /\ dropsSoFar' = dropsSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, abortCmds,
                   opsStarted, nextAnchor, failoversSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Load-bearing primary failover on current owner of source partition sp:
\* increments srcTerm[sp][g], fencing any uncommitted freeze while preserving
\* committed freezes and replicated PartitionSeq / outbox state.
SrcFailover(sp, g) ==
    /\ sp \in SrcParts
    /\ g = srcOwner[sp]
    /\ ~srcReclaimed[sp][g]
    /\ srcTerm[sp][g] < MaxTerm
    /\ failoversSoFar < MaxFailovers
    /\ srcTerm' = [srcTerm EXCEPT ![sp][g] = @ + 1]
    /\ failoversSoFar' = failoversSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars,
                   opsStarted, nextAnchor, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Load-bearing primary failover on current Dst owner:
\* increments dstTerm[g], fencing any uncommitted freeze while preserving
\* committed freezes and durable dstSeq, dstRetiredThrough, and dstOutcomes.
DstFailover(g) ==
    /\ g = dstOwner
    /\ ~dstReclaimed[g]
    /\ dstTerm[g] < MaxTerm
    /\ failoversSoFar < MaxFailovers
    /\ dstTerm' = [dstTerm EXCEPT ![g] = @ + 1]
    /\ failoversSoFar' = failoversSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars,
                   dstActive, dstReclaimed, dstEpoch, dstAckedEpoch,
                   dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSeq, dstSnapSeq, dstDestDurableSeq,
                   dstRetiredThrough, dstOutcomes, dstTailLog, netVars,
                   opsStarted, nextAnchor, dropsSoFar, opAnchor,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

-----------------------------------------------------------------------------
(* Real 7-Step Live Partition Migration - Source Partition *)

\* Step 1a - SrcStartMigration: register migration intent in CP ("preparing").
SrcStartMigration(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "idle"
    /\ srcMigFrom[sp] = "None"
    /\ srcMigTo[sp] = "None"
    /\ srcMovesStarted < MaxSrcMoves
    /\ srcMovesStarted + dstMovesStarted < MaxTotalMoves
    /\ srcCpEpoch[sp] < MaxSrcEpoch
    /\ SrcPartitionWritable(sp)
    /\ LET s == srcOwner[sp]
           t == OtherSrcGroup(s)
       IN /\ srcMigFrom' = [srcMigFrom EXCEPT ![sp] = s]
          /\ srcMigTo' = [srcMigTo EXCEPT ![sp] = t]
          /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "preparing"]
          /\ srcMovesStarted' = srcMovesStarted + 1
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcGroupVars,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 1b - SrcInstallSnap: capture consistent snapshot at committed seq S
\* and install on target group t. Source stays unfrozen & writable until Step 3.
SrcInstallSnap(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "preparing"
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ ~SrcEffectivelyFrozen(sp, srcMigFrom[sp])
    /\ LET s == srcMigFrom[sp]
           t == srcMigTo[sp]
           cut == srcSeq[sp][s]
       IN /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "snapshotted"]
          /\ srcSnapSeq' = [srcSnapSeq EXCEPT ![sp] = cut]
          /\ srcTailLog' = [srcTailLog EXCEPT ![sp] = <<>>]
          /\ srcActive' = [srcActive EXCEPT ![sp][t] = FALSE]
          /\ srcReclaimed' = [srcReclaimed EXCEPT ![sp][t] = FALSE]
          /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![sp][t] = 0]
          /\ srcFreezeState' = [srcFreezeState EXCEPT ![sp][t] = "none"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![sp][t] = 0]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![sp][t] = 0]
          /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![sp][t] = cut]
          /\ srcPending' = [srcPending EXCEPT ![sp][t] =
                IF BugLostIntentOnSrcMove THEN EmptyFn ELSE srcPending[sp][s]]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][t] = srcAnchorState[sp][s]]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][t] = srcAnchorOp[sp][s]]
          /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][t] = srcAnchorWasCommitted[sp][s]]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][t] = srcAckedThrough[sp][s]]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][t] = srcResolvedSparse[sp][s]]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcTerm, srcEpoch, srcSeq, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 2 / Step 4a - SrcStreamTail: replay next contiguous committed WAL entry
\* (S, F] from srcTailLog[sp] onto target t.
SrcStreamTail(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] \in {"snapshotted", "streaming", "freezing", "frozen"}
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ LET s == srcMigFrom[sp]
           t == srcMigTo[sp]
           limit == IF srcMigPhase[sp] = "frozen" THEN srcFrozenAt[sp][s] ELSE srcSeq[sp][s]
       IN /\ srcDestDurableSeq[sp][t] < limit
          /\ LET nextSeq == srcDestDurableSeq[sp][t] + 1
                 idx == nextSeq - srcSnapSeq[sp]
                 e == srcTailLog[sp][idx]
             IN /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![sp][t] = nextSeq]
                /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] =
                      IF @ = "snapshotted" THEN "streaming" ELSE @]
                /\ IF e.kind = "CommitIntent"
                   THEN /\ srcPending' = [srcPending EXCEPT ![sp][t] =
                              IF BugLostIntentOnSrcMove THEN @
                              ELSE FnPut(@, e.op, [src |-> sp, dest |-> "Dst", anchor |-> e.anchor, state |-> "Pending"])]
                        /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][t][e.anchor] = "PendingEnqueue"]
                        /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][t][e.anchor] = e.op]
                        /\ UNCHANGED <<srcAnchorWasCommitted, srcAckedThrough, srcResolvedSparse>>
                   ELSE IF e.kind = "ResolveAccepted"
                   THEN LET newPending == FnDel(srcPending[sp][t], e.op)
                            resSet == srcResolvedSparse[sp][t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[sp][t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![sp][t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][t][e.anchor] =
                                 IF @ = "PendingEnqueue" /\ srcAnchorOp[sp][t][e.anchor] = e.op THEN "Committed" ELSE @]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][t][e.anchor] =
                                 IF srcAnchorState[sp][t][e.anchor] = "PendingEnqueue" /\ @ = e.op THEN 0 ELSE @]
                           /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][t][e.anchor] = TRUE]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][t] = newSparse]
                   ELSE IF e.kind = "FirstAnchorMutation"
                   THEN LET newPending == FnDel(srcPending[sp][t], e.op)
                            resSet == srcResolvedSparse[sp][t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[sp][t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![sp][t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][t][e.anchor] = "Committed"]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][t][e.anchor] = 0]
                           /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][t][e.anchor] = TRUE]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][t] = newSparse]
                   ELSE \* e.kind = "AbortPending"
                        LET canAbort == (srcAnchorState[sp][t][e.anchor] = "PendingEnqueue"
                                         /\ srcAnchorOp[sp][t][e.anchor] = e.op)
                            doAbort == canAbort \/ BugUncheckedAbortAfterCommit
                            wasComm == srcAnchorWasCommitted[sp][t][e.anchor]
                            nextState == IF BugUncheckedAbortAfterCommit /\ ~canAbort
                                         THEN "Aborted"
                                         ELSE IF wasComm THEN "Committed" ELSE "Aborted"
                            newPending == FnDel(srcPending[sp][t], e.op)
                            resSet == srcResolvedSparse[sp][t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[sp][t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![sp][t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][t][e.anchor] =
                                 IF doAbort THEN nextState ELSE @]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][t][e.anchor] =
                                 IF doAbort THEN 0 ELSE @]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][t] = newSparse]
                           /\ UNCHANGED srcAnchorWasCommitted
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm, srcSeq, srcSnapSeq, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3a - SrcSendFreezeCmd: CP enters "freezing" and issues FreezeCmd.
SrcSendFreezeCmd(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] \in {"snapshotted", "streaming"}
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "freezing"]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3b - SrcDeliverFreezeCmd: appends an uncommitted freeze carrying current
\* srcTerm[sp][s] (fenced if SrcFailover bumps srcTerm[sp][s] before commit).
SrcDeliverFreezeCmd(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "freezing"
    /\ srcMigFrom[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ ~SrcEffectivelyFrozen(sp, srcMigFrom[sp])
    /\ LET s == srcMigFrom[sp]
       IN /\ srcFreezeState' = [srcFreezeState EXCEPT ![sp][s] = "appended"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![sp][s] = srcSeq[sp][s]]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![sp][s] = srcTerm[sp][s]]
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3c - SrcCommitFreeze: quorum-commits appended freeze iff FrozenTerm = term.
SrcCommitFreeze(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "freezing"
    /\ srcMigFrom[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ LET s == srcMigFrom[sp]
       IN /\ srcFreezeState[sp][s] = "appended"
          /\ srcFrozenTerm[sp][s] = srcTerm[sp][s]
          /\ srcFreezeState' = [srcFreezeState EXCEPT ![sp][s] = "committed"]
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFrozenAt, srcFrozenTerm, srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3d - SrcObserveFreeze: coordinator observes quorum-committed freeze at F.
SrcObserveFreeze(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "freezing"
    /\ srcMigFrom[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ srcFreezeState[sp][srcMigFrom[sp]] = "committed"
    /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "frozen"]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 4b - SrcVerifyDestDurable: coordinator verifies target t is durable
\* through frozen cut F and transitions to "dest_ready".
SrcVerifyDestDurable(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "frozen"
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ srcFreezeState[sp][srcMigFrom[sp]] = "committed"
    /\ srcDestDurableSeq[sp][srcMigTo[sp]] = srcFrozenAt[sp][srcMigFrom[sp]]
    /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "dest_ready"]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 5 - SrcPublishOwner: CP atomically publishes new owner strictly from
\* CP "dest_ready" state (without peeking at live group state).
SrcPublishOwner(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "dest_ready"
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigFrom[sp]
    /\ srcCpEpoch[sp] < MaxSrcEpoch
    /\ srcOwner' = [srcOwner EXCEPT ![sp] = srcMigTo[sp]]
    /\ srcCpEpoch' = [srcCpEpoch EXCEPT ![sp] = @ + 1]
    /\ srcCpOwnerActivated' = [srcCpOwnerActivated EXCEPT ![sp] = FALSE]
    /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "published"]
    /\ UNCHANGED <<srcMigFrom, srcMigTo, srcMovesStarted, srcGroupVars,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 6a - SrcActivateDest: target activates locally preserving monotonic
\* PartitionSeq (srcSeq'[sp][t] = srcDestDurableSeq[sp][t]), while refusing to serve.
SrcActivateDest(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "published"
    /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigTo[sp]
    /\ ~srcCpOwnerActivated[sp]
    /\ LET t == srcMigTo[sp]
       IN /\ ~srcActive[sp][t]
          /\ srcActive' = [srcActive EXCEPT ![sp][t] = TRUE]
          /\ srcEpoch' = [srcEpoch EXCEPT ![sp][t] = srcCpEpoch[sp]]
          /\ srcSeq' = [srcSeq EXCEPT ![sp][t] = srcDestDurableSeq[sp][t]]
    /\ UNCHANGED <<srcCpVars, srcReclaimed, srcTerm, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 6b - SrcAckActivated: CP commits OwnerActivated = TRUE and propagates
\* srcAckedEpoch'[sp][t] = srcCpEpoch[sp] so t may now serve.
SrcAckActivated(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "published"
    /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] = srcMigTo[sp]
    /\ ~srcCpOwnerActivated[sp]
    /\ LET t == srcMigTo[sp]
       IN /\ srcActive[sp][t]
          /\ srcEpoch[sp][t] = srcCpEpoch[sp]
          /\ srcCpOwnerActivated' = [srcCpOwnerActivated EXCEPT ![sp] = TRUE]
          /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![sp][t] = srcCpEpoch[sp]]
          /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "active"]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcActive, srcReclaimed, srcTerm, srcEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp, srcAnchorWasCommitted,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 7 - SrcReclaimSource: reclaim old source only after Step 6b ack.
SrcReclaimSource(sp) ==
    /\ sp \in SrcParts
    /\ srcMigPhase[sp] = "active"
    /\ srcMigFrom[sp] \in SrcGroups /\ srcMigTo[sp] \in SrcGroups
    /\ srcOwner[sp] # srcMigFrom[sp]
    /\ srcCpOwnerActivated[sp]
    /\ ~srcReclaimed[sp][srcMigFrom[sp]]
    /\ LET s == srcMigFrom[sp]
           t == srcMigTo[sp]
       IN /\ srcReclaimed' = [srcReclaimed EXCEPT ![sp][s] = TRUE]
          /\ srcActive' = [srcActive EXCEPT ![sp][s] = FALSE]
          /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![sp][s] = 0]
          /\ srcFreezeState' = [srcFreezeState EXCEPT ![sp][s] = "none"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![sp][s] = 0]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![sp][s] = 0]
          /\ srcSeq' = [srcSeq EXCEPT ![sp][s] = 0]
          /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![sp][t] = 0]
          /\ srcPending' = [srcPending EXCEPT ![sp][s] = EmptyFn]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![sp][s] = [a \in Anchors |-> "Absent"]]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![sp][s] = [a \in Anchors |-> 0]]
          /\ srcAnchorWasCommitted' = [srcAnchorWasCommitted EXCEPT ![sp][s] = [a \in Anchors |-> FALSE]]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![sp][s] = 0]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![sp][s] = {}]
          /\ srcSnapSeq' = [srcSnapSeq EXCEPT ![sp] = 0]
          /\ srcTailLog' = [srcTailLog EXCEPT ![sp] = <<>>]
          /\ srcMigFrom' = [srcMigFrom EXCEPT ![sp] = "None"]
          /\ srcMigTo' = [srcMigTo EXCEPT ![sp] = "None"]
          /\ srcMigPhase' = [srcMigPhase EXCEPT ![sp] = "idle"]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMovesStarted,
                   srcTerm, srcEpoch,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

-----------------------------------------------------------------------------
(* Real 7-Step Live Partition Migration - Destination Partition *)

\* Step 1a - DstStartMigration: register migration intent in CP ("preparing").
DstStartMigration ==
    /\ dstMigPhase = "idle"
    /\ dstMigFrom = "None"
    /\ dstMigTo = "None"
    /\ dstMovesStarted < MaxDstMoves
    /\ srcMovesStarted + dstMovesStarted < MaxTotalMoves
    /\ dstCpEpoch < MaxDstEpoch
    /\ DstPartitionWritable
    /\ LET s == dstOwner
           t == OtherDstGroup(s)
       IN /\ dstMigFrom' = s
          /\ dstMigTo' = t
          /\ dstMigPhase' = "preparing"
          /\ dstMovesStarted' = dstMovesStarted + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstGroupVars,
                   netVars, oracleVars>>

\* Step 1b - DstInstallSnap: capture consistent snapshot at committed seq S
\* (copying per-source dstRetiredThrough and sparse dstOutcomes) onto target t.
DstInstallSnap ==
    /\ dstMigPhase = "preparing"
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ ~DstEffectivelyFrozen(dstMigFrom)
    /\ LET s == dstMigFrom
           t == dstMigTo
           cut == dstSeq[s]
       IN /\ dstMigPhase' = "snapshotted"
          /\ dstSnapSeq' = cut
          /\ dstTailLog' = <<>>
          /\ dstActive' = [dstActive EXCEPT ![t] = FALSE]
          /\ dstReclaimed' = [dstReclaimed EXCEPT ![t] = FALSE]
          /\ dstAckedEpoch' = [dstAckedEpoch EXCEPT ![t] = 0]
          /\ dstFreezeState' = [dstFreezeState EXCEPT ![t] = "none"]
          /\ dstFrozenAt' = [dstFrozenAt EXCEPT ![t] = 0]
          /\ dstFrozenTerm' = [dstFrozenTerm EXCEPT ![t] = 0]
          /\ dstDestDurableSeq' = [dstDestDurableSeq EXCEPT ![t] = cut]
          /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![t] = dstRetiredThrough[s]]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![t] =
                IF BugLostOutcomeOnDestMove
                THEN [sp \in SrcParts |-> EmptyFn]
                ELSE dstOutcomes[s]]
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstTerm, dstEpoch, dstSeq, netVars, oracleVars>>

\* Step 2 / Step 4a - DstStreamTail: replay next contiguous committed WAL entry
\* (S, F] from dstTailLog onto target t.
DstStreamTail ==
    /\ dstMigPhase \in {"snapshotted", "streaming", "freezing", "frozen"}
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ LET s == dstMigFrom
           t == dstMigTo
           limit == IF dstMigPhase = "frozen" THEN dstFrozenAt[s] ELSE dstSeq[s]
       IN /\ dstDestDurableSeq[t] < limit
          /\ LET nextSeq == dstDestDurableSeq[t] + 1
                 idx == nextSeq - dstSnapSeq
                 e == dstTailLog[idx]
             IN /\ dstDestDurableSeq' = [dstDestDurableSeq EXCEPT ![t] = nextSeq]
                /\ dstMigPhase' = IF dstMigPhase = "snapshotted" THEN "streaming" ELSE dstMigPhase
                /\ IF e.kind = "Outcome"
                   THEN /\ dstOutcomes' = [dstOutcomes EXCEPT ![t][e.sp] =
                              IF BugLostOutcomeOnDestMove \/ e.op <= dstRetiredThrough[t][e.sp]
                              THEN @
                              ELSE FnPut(@, e.op, e.outcome)]
                        /\ UNCHANGED dstRetiredThrough
                   ELSE \* e.kind = "Retire"
                        LET newRet == MaxVal(dstRetiredThrough[t][e.sp], e.through)
                        IN /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![t][e.sp] = newRet]
                           /\ dstOutcomes' = [dstOutcomes EXCEPT ![t][e.sp] = FnPruneLeq(@, newRet)]
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                   dstFreezeState, dstFrozenAt, dstFrozenTerm, dstSeq, dstSnapSeq, dstTailLog,
                   netVars, oracleVars>>

\* Step 3a - DstSendFreezeCmd: CP enters "freezing" and issues FreezeCmd.
DstSendFreezeCmd ==
    /\ dstMigPhase \in {"snapshotted", "streaming"}
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstMigPhase' = "freezing"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstGroupVars, netVars, oracleVars>>

\* Step 3b - DstDeliverFreezeCmd: appends an uncommitted freeze carrying current
\* dstTerm[s] (fenced if DstFailover bumps dstTerm[s] before commit).
DstDeliverFreezeCmd ==
    /\ dstMigPhase = "freezing"
    /\ dstMigFrom \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ ~DstEffectivelyFrozen(dstMigFrom)
    /\ LET s == dstMigFrom
       IN /\ dstFreezeState' = [dstFreezeState EXCEPT ![s] = "appended"]
          /\ dstFrozenAt' = [dstFrozenAt EXCEPT ![s] = dstSeq[s]]
          /\ dstFrozenTerm' = [dstFrozenTerm EXCEPT ![s] = dstTerm[s]]
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars,
                   dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                   dstSeq, dstSnapSeq, dstDestDurableSeq, dstRetiredThrough, dstOutcomes, dstTailLog,
                   netVars, oracleVars>>

\* Step 3c - DstCommitFreeze: quorum-commits appended freeze iff FrozenTerm = term.
DstCommitFreeze ==
    /\ dstMigPhase = "freezing"
    /\ dstMigFrom \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstFreezeState[dstMigFrom] = "appended"
    /\ dstFrozenTerm[dstMigFrom] = dstTerm[dstMigFrom]
    /\ dstFreezeState' = [dstFreezeState EXCEPT ![dstMigFrom] = "committed"]
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars,
                   dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                   dstFrozenAt, dstFrozenTerm, dstSeq, dstSnapSeq, dstDestDurableSeq,
                   dstRetiredThrough, dstOutcomes, dstTailLog,
                   netVars, oracleVars>>

\* Step 3d - DstObserveFreeze: coordinator observes quorum-committed freeze at F.
DstObserveFreeze ==
    /\ dstMigPhase = "freezing"
    /\ dstMigFrom \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstFreezeState[dstMigFrom] = "committed"
    /\ dstMigPhase' = "frozen"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstGroupVars, netVars, oracleVars>>

\* Step 4b - DstVerifyDestDurable: coordinator verifies target t is durable
\* through frozen cut F and transitions to "dest_ready".
DstVerifyDestDurable ==
    /\ dstMigPhase = "frozen"
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstFreezeState[dstMigFrom] = "committed"
    /\ dstDestDurableSeq[dstMigTo] = dstFrozenAt[dstMigFrom]
    /\ dstMigPhase' = "dest_ready"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstGroupVars, netVars, oracleVars>>

\* Step 5 - DstPublishOwner: CP atomically publishes new owner strictly from
\* CP "dest_ready" state (without peeking at live group state).
DstPublishOwner ==
    /\ dstMigPhase = "dest_ready"
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstCpEpoch < MaxDstEpoch
    /\ dstOwner' = dstMigTo
    /\ dstCpEpoch' = dstCpEpoch + 1
    /\ dstCpOwnerActivated' = FALSE
    /\ dstMigPhase' = "published"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstMigFrom, dstMigTo, dstMovesStarted, dstGroupVars,
                   netVars, oracleVars>>

\* Step 6a - DstActivateDest: target activates locally preserving monotonic
\* PartitionSeq (dstSeq'[t] = dstDestDurableSeq[t]), while refusing to serve.
DstActivateDest ==
    /\ dstMigPhase = "published"
    /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigTo
    /\ ~dstCpOwnerActivated
    /\ ~dstActive[dstMigTo]
    /\ dstActive' = [dstActive EXCEPT ![dstMigTo] = TRUE]
    /\ dstEpoch' = [dstEpoch EXCEPT ![dstMigTo] = dstCpEpoch]
    /\ dstSeq' = [dstSeq EXCEPT ![dstMigTo] = dstDestDurableSeq[dstMigTo]]
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars,
                   dstReclaimed, dstTerm, dstAckedEpoch,
                   dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSnapSeq, dstDestDurableSeq, dstRetiredThrough, dstOutcomes, dstTailLog,
                   netVars, oracleVars>>

\* Step 6b - DstAckActivated: CP commits OwnerActivated = TRUE and propagates
\* dstAckedEpoch'[t] = dstCpEpoch so t may now serve.
DstAckActivated ==
    /\ dstMigPhase = "published"
    /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigTo
    /\ ~dstCpOwnerActivated
    /\ dstActive[dstMigTo]
    /\ dstEpoch[dstMigTo] = dstCpEpoch
    /\ dstCpOwnerActivated' = TRUE
    /\ dstAckedEpoch' = [dstAckedEpoch EXCEPT ![dstMigTo] = dstCpEpoch]
    /\ dstMigPhase' = "active"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstActive, dstReclaimed, dstTerm, dstEpoch,
                   dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSeq, dstSnapSeq, dstDestDurableSeq, dstRetiredThrough, dstOutcomes, dstTailLog,
                   netVars, oracleVars>>

\* Step 7 - DstReclaimSource: reclaim old source only after Step 6b ack.
DstReclaimSource ==
    /\ dstMigPhase = "active"
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner # dstMigFrom
    /\ dstCpOwnerActivated
    /\ ~dstReclaimed[dstMigFrom]
    /\ LET s == dstMigFrom
           t == dstMigTo
       IN /\ dstReclaimed' = [dstReclaimed EXCEPT ![s] = TRUE]
          /\ dstActive' = [dstActive EXCEPT ![s] = FALSE]
          /\ dstAckedEpoch' = [dstAckedEpoch EXCEPT ![s] = 0]
          /\ dstFreezeState' = [dstFreezeState EXCEPT ![s] = "none"]
          /\ dstFrozenAt' = [dstFrozenAt EXCEPT ![s] = 0]
          /\ dstFrozenTerm' = [dstFrozenTerm EXCEPT ![s] = 0]
          /\ dstSeq' = [dstSeq EXCEPT ![s] = 0]
          /\ dstDestDurableSeq' = [dstDestDurableSeq EXCEPT ![t] = 0]
          /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![s] = [sp \in SrcParts |-> 0]]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![s] = [sp \in SrcParts |-> EmptyFn]]
          /\ dstSnapSeq' = 0
          /\ dstTailLog' = <<>>
          /\ dstMigFrom' = "None"
          /\ dstMigTo' = "None"
          /\ dstMigPhase' = "idle"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMovesStarted,
                   dstTerm, dstEpoch,
                   netVars, oracleVars>>

-----------------------------------------------------------------------------
(* Quiescent Terminal Step & Next-State Relation *)

\* Enabled only when all partitions are idle and writable, all pending intents
\* are resolved, abortCmds and deliverMsgs drained, Dst retired through every
\* source's watermark, and all sparse outcomes are empty.
Done ==
    /\ \A sp \in SrcParts :
        /\ srcMigPhase[sp] = "idle"
        /\ SrcPartitionWritable(sp)
        /\ srcPending[sp][srcOwner[sp]] = EmptyFn
        /\ dstOutcomes[dstOwner][sp] = EmptyFn
        /\ dstRetiredThrough[dstOwner][sp] = srcAckedThrough[sp][srcOwner[sp]]
    /\ dstMigPhase = "idle"
    /\ DstPartitionWritable
    /\ abortCmds = {}
    /\ deliverMsgs = {}
    /\ UNCHANGED vars

Next ==
    \* Source outbox protocol
    \/ \E sp \in SrcParts, g \in SrcGroups, a \in Anchors : SrcCommitIntent(sp, g, a)
    \/ \E sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : SrcSendDeliver(sp, g, op)
    \/ \E sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : SrcResolveAccepted(sp, g, op)
    \/ \E sp \in SrcParts, g \in SrcGroups, a \in Anchors : FirstAnchorMutation(sp, g, a)
    \/ \E sp \in SrcParts, op \in 1..MaxSrcSeq : IssueRacingAbort(sp, op)
    \/ \E sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : SrcAbortPending(sp, g, op)
    \/ \E sp \in SrcParts, g \in SrcGroups : SrcSendRetire(sp, g)
    \* Destination durable dedup & retirement
    \/ \E g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq, out \in Outcomes : DstProcessFresh(g, sp, op, out)
    \/ \E g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq : DstReplayCachedOutcome(g, sp, op)
    \/ \E g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq : DstIgnorePostRetireDup(g, sp, op)
    \/ \E g \in DstGroups, sp \in SrcParts, k \in 1..MaxSrcSeq : DstApplyRetire(g, sp, k)
    \* Network drops & load-bearing primary failovers
    \/ \E m \in replyMsgs : DropReply(m)
    \/ \E m \in retireMsgs : DropRetire(m)
    \/ \E sp \in SrcParts, g \in SrcGroups : SrcFailover(sp, g)
    \/ \E g \in DstGroups : DstFailover(g)
    \* 7-step Source partition migration
    \/ \E sp \in SrcParts : SrcStartMigration(sp)
    \/ \E sp \in SrcParts : SrcInstallSnap(sp)
    \/ \E sp \in SrcParts : SrcStreamTail(sp)
    \/ \E sp \in SrcParts : SrcSendFreezeCmd(sp)
    \/ \E sp \in SrcParts : SrcDeliverFreezeCmd(sp)
    \/ \E sp \in SrcParts : SrcCommitFreeze(sp)
    \/ \E sp \in SrcParts : SrcObserveFreeze(sp)
    \/ \E sp \in SrcParts : SrcVerifyDestDurable(sp)
    \/ \E sp \in SrcParts : SrcPublishOwner(sp)
    \/ \E sp \in SrcParts : SrcActivateDest(sp)
    \/ \E sp \in SrcParts : SrcAckActivated(sp)
    \/ \E sp \in SrcParts : SrcReclaimSource(sp)
    \* 7-step Destination partition migration
    \/ DstStartMigration
    \/ DstInstallSnap
    \/ DstStreamTail
    \/ DstSendFreezeCmd
    \/ DstDeliverFreezeCmd
    \/ DstCommitFreeze
    \/ DstObserveFreeze
    \/ DstVerifyDestDurable
    \/ DstPublishOwner
    \/ DstActivateDest
    \/ DstAckActivated
    \/ DstReclaimSource
    \* Quiescence
    \/ Done

Spec == Init /\ [][Next]_vars

\* Per-action weak fairness: every protocol progress step has independent WF_vars.
Fairness ==
    /\ \A sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcSendDeliver(sp, g, op))
    /\ \A sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcResolveAccepted(sp, g, op))
    /\ \A sp \in SrcParts, g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcAbortPending(sp, g, op))
    /\ \A sp \in SrcParts, g \in SrcGroups : WF_vars(SrcSendRetire(sp, g))
    /\ \A g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq : WF_vars(\E out \in Outcomes : DstProcessFresh(g, sp, op, out))
    /\ \A g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq : WF_vars(DstReplayCachedOutcome(g, sp, op))
    /\ \A g \in DstGroups, sp \in SrcParts, op \in 1..MaxSrcSeq : WF_vars(DstIgnorePostRetireDup(g, sp, op))
    /\ \A g \in DstGroups, sp \in SrcParts, k \in 1..MaxSrcSeq : WF_vars(DstApplyRetire(g, sp, k))
    /\ \A sp \in SrcParts : WF_vars(SrcInstallSnap(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcStreamTail(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcSendFreezeCmd(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcDeliverFreezeCmd(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcCommitFreeze(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcObserveFreeze(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcVerifyDestDurable(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcPublishOwner(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcActivateDest(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcAckActivated(sp))
    /\ \A sp \in SrcParts : WF_vars(SrcReclaimSource(sp))
    /\ WF_vars(DstInstallSnap)
    /\ WF_vars(DstStreamTail)
    /\ WF_vars(DstSendFreezeCmd)
    /\ WF_vars(DstDeliverFreezeCmd)
    /\ WF_vars(DstCommitFreeze)
    /\ WF_vars(DstObserveFreeze)
    /\ WF_vars(DstVerifyDestDurable)
    /\ WF_vars(DstPublishOwner)
    /\ WF_vars(DstActivateDest)
    /\ WF_vars(DstAckActivated)
    /\ WF_vars(DstReclaimSource)

LivenessSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ Fairness

-----------------------------------------------------------------------------
(* Safety Invariants *)

\* No <<sp, opID>> is ever applied twice on Dst, even across failover, lost
\* replies, delayed post-retire duplicates, or live migration of Src or Dst.
ExactlyOnceEffect ==
    ~doubleApplied

\* Durable dstRetiredThrough watermark per source partition never decreases
\* across failover or migration (and Src's contiguous acked watermark likewise
\* never regresses).
MonotonicRetiredWatermark ==
    \A sp \in SrcParts :
        /\ dstRetiredThrough[dstOwner][sp] = globalDstRetiredThrough[sp]
        /\ srcAckedThrough[sp][srcOwner[sp]] = globalSrcAckedThrough[sp]

\* Neither srcAckedThrough nor dstRetiredThrough ever exceeds Src's durable
\* contiguous resolved watermark or passes an unresolved pending intent.
RetireOnlyAfterSourceDurable ==
    \A sp \in SrcParts :
        /\ globalDstRetiredThrough[sp] <= globalSrcAckedThrough[sp]
        /\ \A g \in DstGroups : ~dstReclaimed[g] => dstRetiredThrough[g][sp] <= globalSrcAckedThrough[sp]
        /\ \A op \in (allCommittedIntents[sp] \ globalSrcResolved[sp]) :
            /\ op > globalSrcAckedThrough[sp]
            /\ op > globalDstRetiredThrough[sp]

\* AbortPending never aborts an anchor after FirstAnchorMutation implicitly
\* committed it (whether the anchor stays Committed or is reused for a newer op).
NoAbortAfterImplicitCommit ==
    /\ ~abortedAfterCommit
    /\ \A sp \in SrcParts :
        \A op \in everImplicitlyCommitted[sp] :
            srcAnchorState[sp][srcOwner[sp]][opAnchor[sp][op]] # "Aborted"

\* Anchor finality strictly matches Dst execution outcome:
\*   - Committed anchors have at least one Accepted op applied on Dst.
\*   - Aborted anchors have never had any op applied on Dst.
AnchorOutcomeConsistency ==
    \A sp \in SrcParts :
        LET s == srcOwner[sp]
        IN \A a \in Anchors :
            /\ (srcAnchorState[sp][s][a] = "Committed" =>
                  \E op \in allCommittedIntents[sp] :
                      /\ opAnchor[sp][op] = a
                      /\ op \in DOMAIN globalDstOutcomes[sp]
                      /\ globalDstOutcomes[sp][op] = "Accepted"
                      /\ <<sp, op>> \in dstAppliedOps)
            /\ (srcAnchorState[sp][s][a] = "Aborted" =>
                  \A op \in allCommittedIntents[sp] :
                      opAnchor[sp][op] = a => <<sp, op>> \notin dstAppliedOps)

\* Monotonic PartitionSeq on both Src and Dst across failovers and live moves.
MonotonicPartitionSeq ==
    /\ \A sp \in SrcParts :
        LET s == srcOwner[sp]
        IN /\ (IF srcActive[sp][s] THEN srcSeq[sp][s] ELSE srcDestDurableSeq[sp][s]) = globalSrcSeq[sp]
           /\ \A op \in allCommittedIntents[sp] : op <= globalSrcSeq[sp]
    /\ (IF dstActive[dstOwner] THEN dstSeq[dstOwner] ELSE dstDestDurableSeq[dstOwner]) = globalDstSeq

\* Every unresolved pending intent survives failover and Src migration, and
\* keeps its matching PendingEnqueue guard intact on its anchor; conversely,
\* no PendingEnqueue guard may outlive its owning pending intent (prevents
\* stale guards surviving resolution).
NoLostPendingIntent ==
    \A sp \in SrcParts :
        LET s == srcOwner[sp]
            unresolved == allCommittedIntents[sp] \ globalSrcResolved[sp]
        IN /\ unresolved \subseteq DOMAIN srcPending[sp][s]
           /\ \A op \in unresolved :
                LET a == srcPending[sp][s][op].anchor
                IN /\ srcAnchorState[sp][s][a] = "PendingEnqueue"
                   /\ srcAnchorOp[sp][s][a] = op
           /\ \A g \in SrcGroups, a \in Anchors :
                srcAnchorState[sp][g][a] = "PendingEnqueue" =>
                    /\ srcAnchorOp[sp][g][a] \in DOMAIN srcPending[sp][g]
                    /\ srcPending[sp][g][srcAnchorOp[sp][g][a]].anchor = a

\* Every durable Dst outcome > dstRetiredThrough[dstOwner][sp] survives failover,
\* Dst migration, and retirements from other source partitions.
NoLostOutcomeBeforeRetire ==
    \A sp \in SrcParts :
        \A op \in DOMAIN globalDstOutcomes[sp] :
            op > globalDstRetiredThrough[sp] =>
                /\ op \in DOMAIN dstOutcomes[dstOwner][sp]
                /\ dstOutcomes[dstOwner][sp][op] = globalDstOutcomes[sp][op]

\* Sparse outcome table contains only ops strictly > dstRetiredThrough[g][sp]
\* (and Src sparse resolved set contains only ops strictly > srcAckedThrough[sp][g]).
BoundedSparseOutcomes ==
    /\ \A g \in DstGroups, sp \in SrcParts :
        \A op \in DOMAIN dstOutcomes[g][sp] : op > dstRetiredThrough[g][sp]
    /\ \A sp \in SrcParts, g \in SrcGroups :
        \A op \in srcResolvedSparse[sp][g] : op > srcAckedThrough[sp][g]

\* Migrating group serves nothing before OwnerActivated at its epoch.
ServeAfterAckOnly ==
    /\ ~servedBeforeAck
    /\ \A sp \in SrcParts, g \in SrcGroups :
        SrcLocallyWritable(sp, g) =>
            (g = srcOwner[sp] /\ srcCpOwnerActivated[sp] /\ srcEpoch[sp][g] = srcCpEpoch[sp])
    /\ \A g \in DstGroups :
        DstLocallyWritable(g) =>
            (g = dstOwner /\ dstCpOwnerActivated /\ dstEpoch[g] = dstCpEpoch)

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Every committed pending intent eventually resolves durably on Src and
\* retires durably on Dst (pruning sparse outcomes).
AllIntentsEventuallyResolveAndRetire ==
    \A sp \in SrcParts, op \in 1..MaxSrcSeq :
        [](op \in allCommittedIntents[sp] =>
            <>(op \in globalSrcResolved[sp] /\ dstRetiredThrough[dstOwner][sp] >= op))

\* Every started Src or Dst migration eventually completes back to idle & writable.
AllMigrationsEventuallyComplete ==
    /\ \A sp \in SrcParts :
        [](srcMigPhase[sp] # "idle" => <>(srcMigPhase[sp] = "idle" /\ SrcPartitionWritable(sp)))
    /\ [](dstMigPhase # "idle" => <>(dstMigPhase = "idle" /\ DstPartitionWritable))

=============================================================================
