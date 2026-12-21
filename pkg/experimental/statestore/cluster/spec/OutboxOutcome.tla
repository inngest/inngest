---------------------------- MODULE OutboxOutcome ----------------------------
EXTENDS Integers, Sequences, FiniteSets

(*
 * Formal specification of the reusable cross-partition durable outbox protocol
 * for (SourcePartitionID, SourceOperationID, DestinationPartitionID)
 * (Plan 015 Phase 3.2), hardened for Wave 2 Go conformance (`everystate conform`):
 *
 *   1. Replicated SourceOperationID == PartitionSeq:
 *      Every committed outbox intent on Src derives its opID directly from
 *      Src's monotonic committed PartitionSeq (srcSeq[g]), never a primary-
 *      local counter that could reset on failover or migration.
 *   2. Source durable outbox & anchor lifecycle (TRANSACTIONS.md):
 *      - srcPending[g]: opID -> [dest, anchor, state \in {"Pending"}]
 *      - srcAnchorState[g]: anchor -> "Absent" | "PendingEnqueue" | "Committed" | "Aborted"
 *        (paired with srcAnchorOp[g][a] recording the attached PendingEnqueue opID)
 *      - Implicit commit via FirstAnchorMutation (strictly after Dst accepted op!)
 *        atomically clearing PendingEnqueue and resolving the intent
 *      - Single-WAL-record guarded SrcAbortPending(g, op) handling BOTH
 *        rejection replies (from "Pending" in 1 Src WAL record) AND concurrent
 *        racing abort commands (abortCmds) via the same PendingEnqueue guard
 *      - Durable contiguous source resolution watermark srcAckedThrough[g] +
 *        sparse out-of-order resolved set srcResolvedSparse[g].
 *   3. Destination durable dedup state (independent of volatile seenRing):
 *      - dstSeq[g]: monotonic destination PartitionSeq
 *      - dstRetiredThrough[g]: monotonic durable RetiredThroughOpID watermark
 *      - dstOutcomes[g]: sparse durable outcome table ONLY for opID > dstRetiredThrough[g]
 *      - dstAppliedOps: abstract logical side-effect oracle detecting any
 *        double-application across failover, lost replies, delayed post-retire
 *        duplicates, or live migration.
 *   4. Real 7-step ClusterPartitionMove.tla migration actions for BOTH Src and Dst
 *      (1:1 phase alignment with ClusterPartitionMove.tla and load-bearing failover):
 *      StartMigration ("preparing") -> InstallSnap ("snapshotted") ->
 *      StreamTail ("streaming") -> SendFreezeCmd ("freezing") ->
 *      DeliverFreezeCmd (appended at FrozenTerm = term) ->
 *      CommitFreeze (requires FrozenTerm = term; failover fences uncommitted freeze!) ->
 *      ObserveFreeze ("frozen") -> VerifyDestDurable ("dest_ready") ->
 *      PublishOwner ("published", no live dst peek!) -> ActivateDest ->
 *      AckActivated ("active"; refuses serving before ack!) -> ReclaimSource ("idle").
 *   5. Unreliable network channels (deliverMsgs, everDelivered, replyMsgs,
 *      retireMsgs, abortCmds) with reordering, retries, duplication, message loss,
 *      delayed post-retirement duplicates, out-of-order delivery, singleton/
 *      validation rejection, and load-bearing primary failover between any steps.
 *)

CONSTANTS
    MaxOps,
    MaxSrcMoves,
    MaxDstMoves,
    MaxTotalMoves,
    MaxFailovers,
    MaxDrops,
    \* Negative control bug switches (all FALSE in clean configs; zero synthetic bug-only actions!)
    BugPrematureRetire,
    BugDoubleDeliverPostRetire,
    BugUncheckedAbortAfterCommit,
    BugLostOutcomeOnDestMove,
    BugLostIntentOnSrcMove

ASSUME MaxOps >= 1
ASSUME MaxSrcMoves >= 0
ASSUME MaxDstMoves >= 0
ASSUME MaxTotalMoves >= 0
ASSUME MaxFailovers >= 0
ASSUME MaxDrops >= 0

SrcGroups == {"S1", "S2"}
DstGroups == {"D1", "D2"}
Anchors == 1..MaxOps

\* Per-op Src commits: CommitIntent (1) + 1-WAL-record resolution
\* (ResolveAccepted / FirstAnchorMutation / AbortPending) (1).
MaxSrcSeq == 2 * MaxOps
\* Per-op Dst commits: Outcome (1) + Retire (1), +1 headroom for BugDoubleDeliverPostRetire.
MaxDstSeq == 2 * MaxOps + 1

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

\* Advance durable contiguous source-side resolution watermark without ever
\* passing a still-pending intent, while bridging non-outbox PartitionSeq gaps.
NewAckedThrough(oldAcked, resolvedSet, pendingOps) ==
    LET eligible == IF pendingOps = {}
                    THEN resolvedSet
                    ELSE { r \in resolvedSet : r < MinSet(pendingOps) }
    IN MaxSet({oldAcked} \cup eligible)

NewResolvedSparse(newAcked, resolvedSet) ==
    { r \in resolvedSet : r > newAcked }

PendingEntryDomain ==
    [dest : {"Dst"}, anchor : Anchors, state : PendingStates]

SrcHistoryEntry ==
    [kind : {"CommitIntent", "ResolveAccepted", "FirstAnchorMutation", "AbortPending"},
     op : 1..MaxSrcSeq, anchor : Anchors]

DstHistoryEntry ==
    [kind : {"Outcome"}, op : 1..MaxSrcSeq, outcome : Outcomes]
    \cup [kind : {"Retire"}, through : 1..MaxSrcSeq]

-----------------------------------------------------------------------------
(* Variables *)

VARIABLES
    \* Source partition control-plane & 7-step migration state
    srcOwner,               \* Current authoritative Src group
    srcCpEpoch,             \* Src OwnershipEpoch in CP (starts at 1)
    srcCpOwnerActivated,    \* Whether srcOwner has acked Step 6 activation
    srcMigPhase,            \* Src migration phase (1:1 with ClusterPartitionMove.tla)
    srcMigFrom,             \* Source group of active Src migration ("None" when idle)
    srcMigTo,               \* Target group of active Src migration ("None" when idle)
    srcMovesStarted,        \* Bounded count of started Src migrations

    \* Source per-group durable & replication state
    srcActive,              \* [SrcGroups -> BOOLEAN]
    srcReclaimed,           \* [SrcGroups -> BOOLEAN]
    srcTerm,                \* [SrcGroups -> 1..MaxTerm]
    srcEpoch,               \* [SrcGroups -> 0..MaxSrcEpoch]
    srcAckedEpoch,          \* [SrcGroups -> 0..MaxSrcEpoch]
    srcFreezeState,         \* [SrcGroups -> FreezeStates] uncommitted vs quorum-committed
    srcFrozenAt,            \* [SrcGroups -> 0..MaxSrcSeq] freeze cut F
    srcFrozenTerm,          \* [SrcGroups -> 0..MaxTerm] term of appended/committed freeze
    srcSeq,                 \* [SrcGroups -> 0..MaxSrcSeq] monotonic PartitionSeq
    srcSnapSeq,             \* Snapshot cut S for active Src migration (0 when idle)
    srcDestDurableSeq,      \* [SrcGroups -> 0..MaxSrcSeq] target replay cursor
    srcPending,             \* [SrcGroups -> [opID -> PendingEntryDomain]]
    srcAnchorState,         \* [SrcGroups -> [Anchors -> AnchorStates]]
    srcAnchorOp,            \* [SrcGroups -> [Anchors -> 0..MaxSrcSeq]]
    srcAckedThrough,        \* [SrcGroups -> 0..MaxSrcSeq] durable contiguous watermark
    srcResolvedSparse,      \* [SrcGroups -> SUBSET (1..MaxSrcSeq)] resolved > ackedThrough
    srcTailLog,             \* Committed Src WAL tail (S, F] for active Src migration

    \* Destination partition control-plane & 7-step migration state
    dstOwner,               \* Current authoritative Dst group
    dstCpEpoch,             \* Dst OwnershipEpoch in CP (starts at 1)
    dstCpOwnerActivated,    \* Whether dstOwner has acked Step 6 activation
    dstMigPhase,            \* Dst migration phase (1:1 with ClusterPartitionMove.tla)
    dstMigFrom,             \* Source group of active Dst migration ("None" when idle)
    dstMigTo,               \* Target group of active Dst migration ("None" when idle)
    dstMovesStarted,        \* Bounded count of started Dst migrations

    \* Destination per-group durable & replication state (independent of volatile seenRing)
    dstActive,              \* [DstGroups -> BOOLEAN]
    dstReclaimed,           \* [DstGroups -> BOOLEAN]
    dstTerm,                \* [DstGroups -> 1..MaxTerm]
    dstEpoch,               \* [DstGroups -> 0..MaxDstEpoch]
    dstAckedEpoch,          \* [DstGroups -> 0..MaxDstEpoch]
    dstFreezeState,         \* [DstGroups -> FreezeStates] uncommitted vs quorum-committed
    dstFrozenAt,            \* [DstGroups -> 0..MaxDstSeq] freeze cut F
    dstFrozenTerm,          \* [DstGroups -> 0..MaxTerm] term of appended/committed freeze
    dstSeq,                 \* [DstGroups -> 0..MaxDstSeq] monotonic PartitionSeq
    dstSnapSeq,             \* Snapshot cut S for active Dst migration (0 when idle)
    dstDestDurableSeq,      \* [DstGroups -> 0..MaxDstSeq] target replay cursor
    dstRetiredThrough,      \* [DstGroups -> 0..MaxSrcSeq] durable RetiredThroughOpID
    dstOutcomes,            \* [DstGroups -> [opID -> Outcomes]] sparse (> dstRetiredThrough)
    dstTailLog,             \* Committed Dst WAL tail (S, F] for active Dst migration

    \* Unreliable network channels
    deliverMsgs,            \* SUBSET (1..MaxSrcSeq) in-flight deliveries (enables retries)
    everDelivered,          \* SUBSET (1..MaxSrcSeq) ever-sent deliveries (delayed post-retire dups)
    replyMsgs,              \* SUBSET ((1..MaxSrcSeq) \X Outcomes)
    retireMsgs,             \* SUBSET (1..MaxSrcSeq)
    abortCmds,              \* SUBSET (1..MaxSrcSeq) racing/speculative abort commands

    \* Fault counters & oracles
    nextAnchor,             \* Next anchor to create (1..MaxOps+1, symmetry breaking)
    failoversSoFar,         \* Bounded count of primary failovers across Src & Dst
    dropsSoFar,             \* Bounded count of network message drops
    opAnchor,               \* [opID -> Anchors] immutable anchor attached to each opID
    anchorOp,               \* [Anchors -> 0..MaxSrcSeq] immutable opID attached to each anchor
    allCommittedIntents,    \* SUBSET (1..MaxSrcSeq) all opIDs ever committed on Src
    globalSrcSeq,           \* Monotonic global Src PartitionSeq high-water mark
    globalDstSeq,           \* Monotonic global Dst PartitionSeq high-water mark
    globalSrcResolved,      \* SUBSET (1..MaxSrcSeq) all opIDs durably resolved on Src
    globalSrcAckedThrough,  \* Monotonic high-water mark of Src contiguous resolution
    everImplicitlyCommitted,\* SUBSET Anchors committed via FirstAnchorMutation
    racingAbortIssued,      \* BOOLEAN: at most one racing abortCmd per behavior
    abortedAfterCommit,     \* TRUE if AbortPending ever overwrote Committed -> Aborted
    dstAppliedOps,          \* SUBSET (1..MaxSrcSeq) logical side effects applied on Dst
    doubleApplied,          \* TRUE if any opID was ever applied more than once on Dst
    globalDstOutcomes,      \* [opID -> Outcomes] all outcomes ever committed on Dst
    globalDstRetiredThrough,\* Monotonic high-water mark of Dst RetiredThroughOpID
    servedBeforeAck         \* TRUE if any group ever served before OwnerActivated

srcCpVars == <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigPhase,
               srcMigFrom, srcMigTo, srcMovesStarted>>
srcGroupVars == <<srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                  srcFreezeState, srcFrozenAt, srcFrozenTerm,
                  srcSeq, srcSnapSeq, srcDestDurableSeq,
                  srcPending, srcAnchorState, srcAnchorOp,
                  srcAckedThrough, srcResolvedSparse, srcTailLog>>
dstCpVars == <<dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigPhase,
               dstMigFrom, dstMigTo, dstMovesStarted>>
dstGroupVars == <<dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                  dstFreezeState, dstFrozenAt, dstFrozenTerm,
                  dstSeq, dstSnapSeq, dstDestDurableSeq,
                  dstRetiredThrough, dstOutcomes, dstTailLog>>
netVars == <<deliverMsgs, everDelivered, replyMsgs, retireMsgs, abortCmds>>
oracleVars == <<nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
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
          srcPending, srcAnchorState, srcAnchorOp,
          srcAckedThrough, srcResolvedSparse, srcTailLog,
          dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigPhase,
          dstMigFrom, dstMigTo, dstMovesStarted,
          dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
          dstFreezeState, dstFrozenAt, dstFrozenTerm,
          dstSeq, dstSnapSeq, dstDestDurableSeq,
          dstRetiredThrough, dstOutcomes, dstTailLog,
          deliverMsgs, everDelivered, replyMsgs, retireMsgs, abortCmds,
          nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
          allCommittedIntents, globalSrcSeq, globalDstSeq,
          globalSrcResolved, globalSrcAckedThrough,
          everImplicitlyCommitted, racingAbortIssued,
          abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
          globalDstRetiredThrough, servedBeforeAck>>

-----------------------------------------------------------------------------
(* Freeze & Writability Predicates (1:1 with ClusterPartitionMove.tla) *)

\* A deposed primary's uncommitted freeze (FrozenTerm < term) is fenced by term
\* on primary failover and does NOT freeze the new primary!
SrcEffectivelyFrozen(g) ==
    \/ srcFreezeState[g] = "committed"
    \/ (srcFreezeState[g] = "appended" /\ srcFrozenTerm[g] = srcTerm[g])

DstEffectivelyFrozen(g) ==
    \/ dstFreezeState[g] = "committed"
    \/ (dstFreezeState[g] = "appended" /\ dstFrozenTerm[g] = dstTerm[g])

\* Strictly group-local serving check: refuses serving when frozen, reclaimed,
\* inactive, or before OwnerActivated (epoch > ackedEpoch)!
SrcLocallyWritable(g) ==
    /\ srcActive[g]
    /\ ~srcReclaimed[g]
    /\ srcEpoch[g] > 0
    /\ srcEpoch[g] <= srcAckedEpoch[g]
    /\ ~SrcEffectivelyFrozen(g)

DstLocallyWritable(g) ==
    /\ dstActive[g]
    /\ ~dstReclaimed[g]
    /\ dstEpoch[g] > 0
    /\ dstEpoch[g] <= dstAckedEpoch[g]
    /\ ~DstEffectivelyFrozen(g)

SrcPartitionWritable ==
    /\ srcActive[srcOwner]
    /\ ~srcReclaimed[srcOwner]
    /\ srcCpOwnerActivated
    /\ srcEpoch[srcOwner] = srcCpEpoch
    /\ srcEpoch[srcOwner] <= srcAckedEpoch[srcOwner]
    /\ ~SrcEffectivelyFrozen(srcOwner)

DstPartitionWritable ==
    /\ dstActive[dstOwner]
    /\ ~dstReclaimed[dstOwner]
    /\ dstCpOwnerActivated
    /\ dstEpoch[dstOwner] = dstCpEpoch
    /\ dstEpoch[dstOwner] <= dstAckedEpoch[dstOwner]
    /\ ~DstEffectivelyFrozen(dstOwner)

\* Migration phases during which committed source mutations must append to the
\* active tail log (S, F] for Step 2 / Step 4 streaming.
SrcTailCaptureActive ==
    srcMigPhase \in {"snapshotted", "streaming", "freezing"}

DstTailCaptureActive ==
    dstMigPhase \in {"snapshotted", "streaming", "freezing"}

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ srcOwner \in SrcGroups
    /\ srcCpEpoch \in 1..MaxSrcEpoch
    /\ srcCpOwnerActivated \in BOOLEAN
    /\ srcMigPhase \in MigPhases
    /\ srcMigFrom \in {"None"} \cup SrcGroups
    /\ srcMigTo \in {"None"} \cup SrcGroups
    /\ srcMovesStarted \in 0..MaxSrcMoves
    /\ srcActive \in [SrcGroups -> BOOLEAN]
    /\ srcReclaimed \in [SrcGroups -> BOOLEAN]
    /\ srcTerm \in [SrcGroups -> 1..MaxTerm]
    /\ srcEpoch \in [SrcGroups -> 0..MaxSrcEpoch]
    /\ srcAckedEpoch \in [SrcGroups -> 0..MaxSrcEpoch]
    /\ srcFreezeState \in [SrcGroups -> FreezeStates]
    /\ srcFrozenAt \in [SrcGroups -> 0..MaxSrcSeq]
    /\ srcFrozenTerm \in [SrcGroups -> 0..MaxTerm]
    /\ srcSeq \in [SrcGroups -> 0..MaxSrcSeq]
    /\ srcSnapSeq \in 0..MaxSrcSeq
    /\ srcDestDurableSeq \in [SrcGroups -> 0..MaxSrcSeq]
    /\ \A g \in SrcGroups :
        /\ DOMAIN srcPending[g] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN srcPending[g] : srcPending[g][op] \in PendingEntryDomain
    /\ srcAnchorState \in [SrcGroups -> [Anchors -> AnchorStates]]
    /\ srcAnchorOp \in [SrcGroups -> [Anchors -> 0..MaxSrcSeq]]
    /\ srcAckedThrough \in [SrcGroups -> 0..MaxSrcSeq]
    /\ srcResolvedSparse \in [SrcGroups -> SUBSET (1..MaxSrcSeq)]
    /\ Len(srcTailLog) <= MaxSrcSeq
    /\ \A i \in 1..Len(srcTailLog) : srcTailLog[i] \in SrcHistoryEntry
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
    /\ dstRetiredThrough \in [DstGroups -> 0..MaxSrcSeq]
    /\ \A g \in DstGroups :
        /\ DOMAIN dstOutcomes[g] \subseteq 1..MaxSrcSeq
        /\ \A op \in DOMAIN dstOutcomes[g] : dstOutcomes[g][op] \in Outcomes
    /\ Len(dstTailLog) <= MaxDstSeq
    /\ \A i \in 1..Len(dstTailLog) : dstTailLog[i] \in DstHistoryEntry
    /\ deliverMsgs \subseteq 1..MaxSrcSeq
    /\ everDelivered \subseteq 1..MaxSrcSeq
    /\ replyMsgs \subseteq ((1..MaxSrcSeq) \X Outcomes)
    /\ retireMsgs \subseteq 1..MaxSrcSeq
    /\ abortCmds \subseteq 1..MaxSrcSeq
    /\ nextAnchor \in 1..(MaxOps + 1)
    /\ failoversSoFar \in 0..MaxFailovers
    /\ dropsSoFar \in 0..MaxDrops
    /\ DOMAIN opAnchor \subseteq 1..MaxSrcSeq
    /\ \A op \in DOMAIN opAnchor : opAnchor[op] \in Anchors
    /\ anchorOp \in [Anchors -> 0..MaxSrcSeq]
    /\ allCommittedIntents \subseteq 1..MaxSrcSeq
    /\ globalSrcSeq \in 0..MaxSrcSeq
    /\ globalDstSeq \in 0..MaxDstSeq
    /\ globalSrcResolved \subseteq allCommittedIntents
    /\ globalSrcAckedThrough \in 0..MaxSrcSeq
    /\ everImplicitlyCommitted \subseteq Anchors
    /\ racingAbortIssued \in BOOLEAN
    /\ abortedAfterCommit \in BOOLEAN
    /\ dstAppliedOps \subseteq 1..MaxSrcSeq
    /\ doubleApplied \in BOOLEAN
    /\ DOMAIN globalDstOutcomes \subseteq 1..MaxSrcSeq
    /\ \A op \in DOMAIN globalDstOutcomes : globalDstOutcomes[op] \in Outcomes
    /\ globalDstRetiredThrough \in 0..MaxSrcSeq
    /\ servedBeforeAck \in BOOLEAN

Init ==
    /\ srcOwner = "S1"
    /\ srcCpEpoch = 1
    /\ srcCpOwnerActivated = TRUE
    /\ srcMigPhase = "idle"
    /\ srcMigFrom = "None"
    /\ srcMigTo = "None"
    /\ srcMovesStarted = 0
    /\ srcActive = [g \in SrcGroups |-> g = "S1"]
    /\ srcReclaimed = [g \in SrcGroups |-> FALSE]
    /\ srcTerm = [g \in SrcGroups |-> 1]
    /\ srcEpoch = [g \in SrcGroups |-> IF g = "S1" THEN 1 ELSE 0]
    /\ srcAckedEpoch = [g \in SrcGroups |-> IF g = "S1" THEN 1 ELSE 0]
    /\ srcFreezeState = [g \in SrcGroups |-> "none"]
    /\ srcFrozenAt = [g \in SrcGroups |-> 0]
    /\ srcFrozenTerm = [g \in SrcGroups |-> 0]
    /\ srcSeq = [g \in SrcGroups |-> 0]
    /\ srcSnapSeq = 0
    /\ srcDestDurableSeq = [g \in SrcGroups |-> 0]
    /\ srcPending = [g \in SrcGroups |-> EmptyFn]
    /\ srcAnchorState = [g \in SrcGroups |-> [a \in Anchors |-> "Absent"]]
    /\ srcAnchorOp = [g \in SrcGroups |-> [a \in Anchors |-> 0]]
    /\ srcAckedThrough = [g \in SrcGroups |-> 0]
    /\ srcResolvedSparse = [g \in SrcGroups |-> {}]
    /\ srcTailLog = <<>>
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
    /\ dstRetiredThrough = [g \in DstGroups |-> 0]
    /\ dstOutcomes = [g \in DstGroups |-> EmptyFn]
    /\ dstTailLog = <<>>
    /\ deliverMsgs = {}
    /\ everDelivered = {}
    /\ replyMsgs = {}
    /\ retireMsgs = {}
    /\ abortCmds = {}
    /\ nextAnchor = 1
    /\ failoversSoFar = 0
    /\ dropsSoFar = 0
    /\ opAnchor = EmptyFn
    /\ anchorOp = [a \in Anchors |-> 0]
    /\ allCommittedIntents = {}
    /\ globalSrcSeq = 0
    /\ globalDstSeq = 0
    /\ globalSrcResolved = {}
    /\ globalSrcAckedThrough = 0
    /\ everImplicitlyCommitted = {}
    /\ racingAbortIssued = FALSE
    /\ abortedAfterCommit = FALSE
    /\ dstAppliedOps = {}
    /\ doubleApplied = FALSE
    /\ globalDstOutcomes = EmptyFn
    /\ globalDstRetiredThrough = 0
    /\ servedBeforeAck = FALSE

-----------------------------------------------------------------------------
(* Source Outbox Protocol Actions *)

\* Commit an anchor record in PendingEnqueue state together with a durable
\* outbox intent whose SourceOperationID == srcSeq[g] + 1 (replicated PartitionSeq).
SrcCommitIntent(g) ==
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(g)
    /\ nextAnchor <= MaxOps
    /\ srcSeq[g] < MaxSrcSeq
    /\ LET a == nextAnchor
           op == srcSeq[g] + 1
           entry == [dest |-> "Dst", anchor |-> a, state |-> "Pending"]
           histRec == [kind |-> "CommitIntent", op |-> op, anchor |-> a]
       IN /\ srcAnchorState[g][a] = "Absent"
          /\ srcSeq' = [srcSeq EXCEPT ![g] = op]
          /\ srcPending' = [srcPending EXCEPT ![g] = FnPut(@, op, entry)]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![g][a] = "PendingEnqueue"]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![g][a] = op]
          /\ srcTailLog' = IF SrcTailCaptureActive THEN Append(srcTailLog, histRec) ELSE srcTailLog
          /\ nextAnchor' = nextAnchor + 1
          /\ opAnchor' = FnPut(opAnchor, op, a)
          /\ anchorOp' = [anchorOp EXCEPT ![a] = op]
          /\ allCommittedIntents' = allCommittedIntents \cup {op}
          /\ globalSrcSeq' = op
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq, srcAckedThrough, srcResolvedSparse,
                   dstCpVars, dstGroupVars, netVars,
                   failoversSoFar, dropsSoFar, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Dispatch OR retry a pending outbox intent to Dst:
\*   - Always enabled for initial send (op \notin everDelivered) and for real
\*     retries after a lost reply (no reply for op in replyMsgs).
SrcSendDeliver(g, op) ==
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(g)
    /\ op \in DOMAIN srcPending[g]
    /\ op \notin deliverMsgs
    /\ (op \notin everDelivered \/ ~\E out \in Outcomes : <<op, out>> \in replyMsgs)
    /\ deliverMsgs' = deliverMsgs \cup {op}
    /\ everDelivered' = everDelivered \cup {op}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   replyMsgs, retireMsgs, abortCmds,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Source receives Accepted outcome from Dst: atomically commits the anchor
\* (if still PendingEnqueue), deletes the pending intent, and advances
\* durable contiguous srcAckedThrough[g] / sparse srcResolvedSparse[g].
SrcResolveAccepted(g, op) ==
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(g)
    /\ op \in DOMAIN srcPending[g]
    /\ <<op, "Accepted">> \in replyMsgs
    /\ srcSeq[g] < MaxSrcSeq
    /\ LET a == srcPending[g][op].anchor
           newPending == FnDel(srcPending[g], op)
           resSet == srcResolvedSparse[g] \cup {op}
           newAcked == NewAckedThrough(srcAckedThrough[g], resSet, DOMAIN newPending)
           newSparse == NewResolvedSparse(newAcked, resSet)
           newSeq == srcSeq[g] + 1
           histRec == [kind |-> "ResolveAccepted", op |-> op, anchor |-> a]
       IN /\ srcSeq' = [srcSeq EXCEPT ![g] = newSeq]
          /\ srcPending' = [srcPending EXCEPT ![g] = newPending]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![g][a] =
                IF @ = "PendingEnqueue" THEN "Committed" ELSE @]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![g][a] =
                IF srcAnchorState[g][a] = "PendingEnqueue" THEN 0 ELSE @]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![g] = newAcked]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![g] = newSparse]
          /\ srcTailLog' = IF SrcTailCaptureActive THEN Append(srcTailLog, histRec) ELSE srcTailLog
          /\ globalSrcSeq' = newSeq
          /\ globalSrcResolved' = globalSrcResolved \cup {op}
          /\ globalSrcAckedThrough' = MaxVal(globalSrcAckedThrough, newAcked)
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   dstCpVars, dstGroupVars, netVars,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalDstSeq,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Implicit commit on first anchor mutation (e.g., worker SaveStep once Dst has
\* ACCEPTED op and dispatched the start job!): atomically clears PendingEnqueue
\* -> Committed and resolves the attached outbox intent in 1 Src WAL record.
FirstAnchorMutation(g, a) ==
    /\ g \in SrcGroups
    /\ a \in Anchors
    /\ SrcLocallyWritable(g)
    /\ srcAnchorState[g][a] = "PendingEnqueue"
    /\ srcSeq[g] < MaxSrcSeq
    /\ LET op == srcAnchorOp[g][a]
       IN /\ op \in DOMAIN srcPending[g]
          /\ op \in DOMAIN globalDstOutcomes
          /\ globalDstOutcomes[op] = "Accepted"
          /\ LET newPending == FnDel(srcPending[g], op)
                 resSet == srcResolvedSparse[g] \cup {op}
                 newAcked == NewAckedThrough(srcAckedThrough[g], resSet, DOMAIN newPending)
                 newSparse == NewResolvedSparse(newAcked, resSet)
                 newSeq == srcSeq[g] + 1
                 histRec == [kind |-> "FirstAnchorMutation", op |-> op, anchor |-> a]
             IN /\ srcSeq' = [srcSeq EXCEPT ![g] = newSeq]
                /\ srcAnchorState' = [srcAnchorState EXCEPT ![g][a] = "Committed"]
                /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![g][a] = 0]
                /\ srcPending' = [srcPending EXCEPT ![g] = newPending]
                /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![g] = newAcked]
                /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![g] = newSparse]
                /\ srcTailLog' = IF SrcTailCaptureActive THEN Append(srcTailLog, histRec) ELSE srcTailLog
                /\ globalSrcSeq' = newSeq
                /\ everImplicitlyCommitted' = everImplicitlyCommitted \cup {a}
                /\ globalSrcResolved' = globalSrcResolved \cup {op}
                /\ globalSrcAckedThrough' = MaxVal(globalSrcAckedThrough, newAcked)
                /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   dstCpVars, dstGroupVars, netVars,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalDstSeq,
                   racingAbortIssued, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* A racing/delayed abort command (e.g., stale outbox worker after seenRing TTL
\* or speculative timeout/abort RPC) arrives for an anchor that was already
\* implicitly committed by FirstAnchorMutation (TRANSACTIONS.md:210-218).
IssueRacingAbort(a) ==
    /\ a \in everImplicitlyCommitted
    /\ ~racingAbortIssued
    /\ anchorOp[a] > 0
    /\ abortCmds' = abortCmds \cup {anchorOp[a]}
    /\ racingAbortIssued' = TRUE
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, retireMsgs,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, abortedAfterCommit,
                   dstAppliedOps, doubleApplied, globalDstOutcomes, globalDstRetiredThrough,
                   servedBeforeAck>>

\* Unified 1-WAL-record guarded AbortPending(anchor, opID) (TRANSACTIONS.md:194-203):
\*   - Handles BOTH direct rejection replies (<<op, "Rejected">> \in replyMsgs
\*     from "Pending" in 1 Src WAL record!) AND concurrent racing abortCmds.
\*   - Clean protocol checks canAbort == (PendingEnqueue /\ matching opID); if
\*     already Committed, safely treats the abort as a no-op!
\*   - BugUncheckedAbortAfterCommit drops the canAbort guard inside this exact
\*     action, overwriting Committed -> Aborted!
SrcAbortPending(g, op) ==
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(g)
    /\ op \in DOMAIN opAnchor
    /\ \/ (<<op, "Rejected">> \in replyMsgs /\ op \in DOMAIN srcPending[g])
       \/ (op \in abortCmds)
    /\ LET a == opAnchor[op]
           inPending == op \in DOMAIN srcPending[g]
           canAbort == (srcAnchorState[g][a] = "PendingEnqueue" /\ srcAnchorOp[g][a] = op)
           doAbort == canAbort \/ BugUncheckedAbortAfterCommit
       IN /\ (inPending => srcSeq[g] < MaxSrcSeq)
          /\ abortCmds' = abortCmds \ {op}
          /\ IF doAbort
             THEN /\ srcAnchorState' = [srcAnchorState EXCEPT ![g][a] = "Aborted"]
                  /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![g][a] = 0]
                  /\ abortedAfterCommit' = (abortedAfterCommit \/ srcAnchorState[g][a] = "Committed")
             ELSE UNCHANGED <<srcAnchorState, srcAnchorOp, abortedAfterCommit>>
          /\ IF inPending
             THEN LET newPending == FnDel(srcPending[g], op)
                      resSet == srcResolvedSparse[g] \cup {op}
                      newAcked == NewAckedThrough(srcAckedThrough[g], resSet, DOMAIN newPending)
                      newSparse == NewResolvedSparse(newAcked, resSet)
                      newSeq == srcSeq[g] + 1
                      histRec == [kind |-> "AbortPending", op |-> op, anchor |-> a]
                  IN /\ srcSeq' = [srcSeq EXCEPT ![g] = newSeq]
                     /\ srcPending' = [srcPending EXCEPT ![g] = newPending]
                     /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![g] = newAcked]
                     /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![g] = newSparse]
                     /\ srcTailLog' = IF SrcTailCaptureActive THEN Append(srcTailLog, histRec) ELSE srcTailLog
                     /\ globalSrcSeq' = newSeq
                     /\ globalSrcResolved' = globalSrcResolved \cup {op}
                     /\ globalSrcAckedThrough' = MaxVal(globalSrcAckedThrough, newAcked)
             ELSE UNCHANGED <<srcSeq, srcPending, srcAckedThrough, srcResolvedSparse,
                              srcTailLog, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough>>
          /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq,
                   dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, retireMsgs,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalDstSeq,
                   everImplicitlyCommitted, racingAbortIssued,
                   dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Source emits durable retirement proof RetireMsg(srcAckedThrough[g]) to Dst,
\* proving Src has durably resolved every outbox operation <= srcAckedThrough[g].
SrcSendRetire(g) ==
    /\ g \in SrcGroups
    /\ SrcLocallyWritable(g)
    /\ srcAckedThrough[g] > 0
    /\ srcAckedThrough[g] \notin retireMsgs
    /\ retireMsgs' = retireMsgs \cup {srcAckedThrough[g]}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~srcCpOwnerActivated \/ g # srcOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, abortCmds,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

-----------------------------------------------------------------------------
(* Destination Durable Dedup & Retirement Actions *)

\* First-time processing of an unretired, unseen delivery on Dst.
\* Clean protocol requires op > dstRetiredThrough[g].
\* BugDoubleDeliverPostRetire drops the dstRetiredThrough[g] check right here on
\* the real fresh-delivery path (simulating volatile seenRing eviction!), causing
\* a delayed post-retire duplicate to re-execute and break ExactlyOnceEffect!
DstProcessFresh(g, op, outcome) ==
    /\ g \in DstGroups
    /\ DstLocallyWritable(g)
    /\ outcome \in Outcomes
    /\ \/ (op \in deliverMsgs /\ op > dstRetiredThrough[g])
       \/ (BugDoubleDeliverPostRetire /\ op \in everDelivered /\ op <= dstRetiredThrough[g])
    /\ op \notin DOMAIN dstOutcomes[g]
    /\ dstSeq[g] < MaxDstSeq
    /\ LET newSeq == dstSeq[g] + 1
           histRec == [kind |-> "Outcome", op |-> op, outcome |-> outcome]
       IN /\ dstSeq' = [dstSeq EXCEPT ![g] = newSeq]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![g] = FnPut(@, op, outcome)]
          /\ dstTailLog' = IF DstTailCaptureActive THEN Append(dstTailLog, histRec) ELSE dstTailLog
          /\ deliverMsgs' = deliverMsgs \ {op}
          /\ replyMsgs' = replyMsgs \cup {<<op, outcome>>}
          /\ globalDstSeq' = newSeq
          /\ globalDstOutcomes' = FnPut(globalDstOutcomes, op, outcome)
          /\ IF outcome = "Accepted"
             THEN /\ doubleApplied' = (doubleApplied \/ (op \in dstAppliedOps))
                  /\ dstAppliedOps' = dstAppliedOps \cup {op}
             ELSE UNCHANGED <<dstAppliedOps, doubleApplied>>
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstActive, dstReclaimed, dstTerm,
                   dstEpoch, dstAckedEpoch, dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSnapSeq, dstDestDurableSeq, dstRetiredThrough,
                   everDelivered, retireMsgs, abortCmds,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, globalDstRetiredThrough>>

\* Idempotent duplicate delivery for an op still in durable dstOutcomes[g]
\* (e.g., retry after lost reply, failover, or migration): consumes the retried
\* delivery and returns the exact durable outcome with ZERO re-application!
DstReplayCachedOutcome(g, op) ==
    /\ g \in DstGroups
    /\ DstLocallyWritable(g)
    /\ op \in deliverMsgs
    /\ op > dstRetiredThrough[g]
    /\ op \in DOMAIN dstOutcomes[g]
    /\ LET out == dstOutcomes[g][op]
       IN /\ deliverMsgs' = deliverMsgs \ {op}
          /\ replyMsgs' = replyMsgs \cup {<<op, out>>}
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   everDelivered, retireMsgs, abortCmds,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Clean O(1) rejection of a delayed duplicate delivery arriving AFTER retirement
\* (op <= dstRetiredThrough[g]): consumes the delayed duplicate with ZERO re-application!
DstIgnorePostRetireDup(g, op) ==
    /\ ~BugDoubleDeliverPostRetire
    /\ g \in DstGroups
    /\ DstLocallyWritable(g)
    /\ op <= dstRetiredThrough[g]
    /\ (op \in deliverMsgs \/ op \in everDelivered)
    /\ deliverMsgs' = deliverMsgs \ {op}
    /\ everDelivered' = everDelivered \ {op}
    /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   replyMsgs, retireMsgs, abortCmds,
                   nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough>>

\* Destination applies a durable retirement proof RetireMsg(k) from Src:
\* monotonically advances dstRetiredThrough[g] and atomically prunes all sparse
\* outcomes <= k. Stale/reordered k <= dstRetiredThrough[g] is ignored.
\* BugPrematureRetire drops the k \in retireMsgs proof check right here, allowing
\* Dst to retire an op locally from dstOutcomes without Src's durable proof!
DstApplyRetire(g, k) ==
    /\ g \in DstGroups
    /\ DstLocallyWritable(g)
    /\ \/ k \in retireMsgs
       \/ (BugPrematureRetire /\ k \in DOMAIN dstOutcomes[g])
    /\ k > dstRetiredThrough[g]
    /\ dstSeq[g] < MaxDstSeq
    /\ LET newSeq == dstSeq[g] + 1
           histRec == [kind |-> "Retire", through |-> k]
       IN /\ dstSeq' = [dstSeq EXCEPT ![g] = newSeq]
          /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![g] = k]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![g] = FnPruneLeq(@, k)]
          /\ dstTailLog' = IF DstTailCaptureActive THEN Append(dstTailLog, histRec) ELSE dstTailLog
          /\ globalDstSeq' = newSeq
          /\ globalDstRetiredThrough' = MaxVal(globalDstRetiredThrough, k)
          /\ servedBeforeAck' = (servedBeforeAck \/ ~dstCpOwnerActivated \/ g # dstOwner)
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstActive, dstReclaimed, dstTerm,
                   dstEpoch, dstAckedEpoch, dstFreezeState, dstFrozenAt, dstFrozenTerm,
                   dstSnapSeq, dstDestDurableSeq,
                   netVars, nextAnchor, failoversSoFar, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes>>

-----------------------------------------------------------------------------
(* Network Faults & Load-Bearing Primary Failovers *)

\* Drop an in-flight reply (forcing SrcSendDeliver retry and durable dedup on Dst).
DropReply(m) ==
    /\ dropsSoFar < MaxDrops
    /\ m \in replyMsgs
    /\ m[1] \in DOMAIN srcPending[srcOwner]
    /\ replyMsgs' = replyMsgs \ {m}
    /\ dropsSoFar' = dropsSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, retireMsgs, abortCmds,
                   nextAnchor, failoversSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Drop an in-flight retirement proof (forcing Src to re-emit RetireMsg).
DropRetire(k) ==
    /\ dropsSoFar < MaxDrops
    /\ k \in retireMsgs
    /\ k > dstRetiredThrough[dstOwner]
    /\ retireMsgs' = retireMsgs \ {k}
    /\ dropsSoFar' = dropsSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcGroupVars, dstCpVars, dstGroupVars,
                   deliverMsgs, everDelivered, replyMsgs, abortCmds,
                   nextAnchor, failoversSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Load-bearing primary failover on current Src owner:
\*   - Increments srcTerm[g], which genuinely FENCES any uncommitted freeze
\*     (srcFreezeState[g] = "appended" with srcFrozenTerm[g] < srcTerm'[g]) so
\*     SrcCommitFreeze rejects it and the new primary resumes accepting writes!
\*   - Preserves quorum-committed freeze and all replicated PartitionSeq / outbox state.
SrcFailover(g) ==
    /\ g = srcOwner
    /\ ~srcReclaimed[g]
    /\ srcTerm[g] < MaxTerm
    /\ failoversSoFar < MaxFailovers
    /\ srcTerm' = [srcTerm EXCEPT ![g] = @ + 1]
    /\ failoversSoFar' = failoversSoFar + 1
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars,
                   nextAnchor, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

\* Load-bearing primary failover on current Dst owner:
\*   - Increments dstTerm[g], fencing any uncommitted freeze (wiping any volatile
\*     seenRing in real nodes!) while preserving committed freeze and durable
\*     dstSeq, dstRetiredThrough, and dstOutcomes.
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
                   nextAnchor, dropsSoFar, opAnchor, anchorOp,
                   allCommittedIntents, globalSrcSeq, globalDstSeq,
                   globalSrcResolved, globalSrcAckedThrough,
                   everImplicitlyCommitted, racingAbortIssued,
                   abortedAfterCommit, dstAppliedOps, doubleApplied, globalDstOutcomes,
                   globalDstRetiredThrough, servedBeforeAck>>

-----------------------------------------------------------------------------
(* Real 7-Step ClusterPartitionMove.tla Migration — Source Partition *)

\* Step 1a — SrcStartMigration: register migration intent in CP ("preparing").
SrcStartMigration ==
    /\ srcMigPhase = "idle"
    /\ srcMigFrom = "None"
    /\ srcMigTo = "None"
    /\ srcMovesStarted < MaxSrcMoves
    /\ srcMovesStarted + dstMovesStarted < MaxTotalMoves
    /\ srcCpEpoch < MaxSrcEpoch
    /\ SrcPartitionWritable
    /\ LET s == srcOwner
           t == OtherSrcGroup(s)
       IN /\ srcMigFrom' = s
          /\ srcMigTo' = t
          /\ srcMigPhase' = "preparing"
          /\ srcMovesStarted' = srcMovesStarted + 1
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcGroupVars,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 1b — SrcInstallSnap: capture consistent snapshot at committed seq S
\* (including durable outbox pending intents, anchor states, watermarks) and
\* install on target group t. Source stays unfrozen & writable until Step 3!
SrcInstallSnap ==
    /\ srcMigPhase = "preparing"
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ ~SrcEffectivelyFrozen(srcMigFrom)
    /\ LET s == srcMigFrom
           t == srcMigTo
           cut == srcSeq[s]
       IN /\ srcMigPhase' = "snapshotted"
          /\ srcSnapSeq' = cut
          /\ srcTailLog' = <<>>
          /\ srcActive' = [srcActive EXCEPT ![t] = FALSE]
          /\ srcReclaimed' = [srcReclaimed EXCEPT ![t] = FALSE]
          /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![t] = 0]
          /\ srcFreezeState' = [srcFreezeState EXCEPT ![t] = "none"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![t] = 0]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![t] = 0]
          /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![t] = cut]
          /\ srcPending' = [srcPending EXCEPT ![t] =
                IF BugLostIntentOnSrcMove THEN EmptyFn ELSE srcPending[s]]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![t] = srcAnchorState[s]]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![t] = srcAnchorOp[s]]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![t] = srcAckedThrough[s]]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![t] = srcResolvedSparse[s]]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcTerm, srcEpoch, srcSeq, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 2 / Step 4a — SrcStreamTail: replay next contiguous committed WAL entry
\* (S, F] from srcTailLog onto target t.
SrcStreamTail ==
    /\ srcMigPhase \in {"snapshotted", "streaming", "freezing", "frozen"}
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ LET s == srcMigFrom
           t == srcMigTo
           limit == IF srcMigPhase = "frozen" THEN srcFrozenAt[s] ELSE srcSeq[s]
       IN /\ srcDestDurableSeq[t] < limit
          /\ LET nextSeq == srcDestDurableSeq[t] + 1
                 idx == nextSeq - srcSnapSeq
                 e == srcTailLog[idx]
             IN /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![t] = nextSeq]
                /\ srcMigPhase' = IF srcMigPhase = "snapshotted" THEN "streaming" ELSE srcMigPhase
                /\ IF e.kind = "CommitIntent"
                   THEN /\ srcPending' = [srcPending EXCEPT ![t] =
                              IF BugLostIntentOnSrcMove THEN @
                              ELSE FnPut(@, e.op, [dest |-> "Dst", anchor |-> e.anchor, state |-> "Pending"])]
                        /\ srcAnchorState' = [srcAnchorState EXCEPT ![t][e.anchor] = "PendingEnqueue"]
                        /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![t][e.anchor] = e.op]
                        /\ UNCHANGED <<srcAckedThrough, srcResolvedSparse>>
                   ELSE IF e.kind = "ResolveAccepted"
                   THEN LET newPending == FnDel(srcPending[t], e.op)
                            resSet == srcResolvedSparse[t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![t][e.anchor] =
                                 IF @ = "PendingEnqueue" THEN "Committed" ELSE @]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![t][e.anchor] =
                                 IF srcAnchorState[t][e.anchor] = "PendingEnqueue" THEN 0 ELSE @]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![t] = newSparse]
                   ELSE IF e.kind = "FirstAnchorMutation"
                   THEN LET newPending == FnDel(srcPending[t], e.op)
                            resSet == srcResolvedSparse[t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![t][e.anchor] = "Committed"]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![t][e.anchor] = 0]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![t] = newSparse]
                   ELSE \* e.kind = "AbortPending"
                        LET canAbort == (srcAnchorState[t][e.anchor] = "PendingEnqueue" /\ srcAnchorOp[t][e.anchor] = e.op)
                            doAbort == canAbort \/ BugUncheckedAbortAfterCommit
                            newPending == FnDel(srcPending[t], e.op)
                            resSet == srcResolvedSparse[t] \cup {e.op}
                            newAcked == NewAckedThrough(srcAckedThrough[t], resSet, DOMAIN newPending)
                            newSparse == NewResolvedSparse(newAcked, resSet)
                        IN /\ srcPending' = [srcPending EXCEPT ![t] = newPending]
                           /\ srcAnchorState' = [srcAnchorState EXCEPT ![t][e.anchor] =
                                 IF doAbort THEN "Aborted" ELSE @]
                           /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![t][e.anchor] =
                                 IF doAbort THEN 0 ELSE @]
                           /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![t] = newAcked]
                           /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![t] = newSparse]
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm, srcSeq, srcSnapSeq, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3a — SrcSendFreezeCmd: CP enters "freezing" and issues FreezeCmd.
SrcSendFreezeCmd ==
    /\ srcMigPhase \in {"snapshotted", "streaming"}
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ srcMigPhase' = "freezing"
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3b — SrcDeliverFreezeCmd: appends an UNCOMMITTED freeze entry carrying
\* current srcTerm[s] (fenced if SrcFailover bumps srcTerm[s] before commit!).
SrcDeliverFreezeCmd ==
    /\ srcMigPhase = "freezing"
    /\ srcMigFrom \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ ~SrcEffectivelyFrozen(srcMigFrom)
    /\ LET s == srcMigFrom
       IN /\ srcFreezeState' = [srcFreezeState EXCEPT ![s] = "appended"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![s] = srcSeq[s]]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![s] = srcTerm[s]]
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcSeq, srcSnapSeq, srcDestDurableSeq, srcPending, srcAnchorState, srcAnchorOp,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3c — SrcCommitFreeze: quorum-commits appended freeze iff srcFrozenTerm[s] = srcTerm[s].
SrcCommitFreeze ==
    /\ srcMigPhase = "freezing"
    /\ srcMigFrom \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ srcFreezeState[srcMigFrom] = "appended"
    /\ srcFrozenTerm[srcMigFrom] = srcTerm[srcMigFrom]
    /\ srcFreezeState' = [srcFreezeState EXCEPT ![srcMigFrom] = "committed"]
    /\ UNCHANGED <<srcCpVars, srcActive, srcReclaimed, srcTerm, srcEpoch, srcAckedEpoch,
                   srcFrozenAt, srcFrozenTerm, srcSeq, srcSnapSeq, srcDestDurableSeq,
                   srcPending, srcAnchorState, srcAnchorOp,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 3d — SrcObserveFreeze: coordinator observes quorum-committed freeze at F.
SrcObserveFreeze ==
    /\ srcMigPhase = "freezing"
    /\ srcMigFrom \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ srcFreezeState[srcMigFrom] = "committed"
    /\ srcMigPhase' = "frozen"
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 4b — SrcVerifyDestDurable: coordinator verifies target t is durable
\* through frozen cut F and transitions to "dest_ready".
SrcVerifyDestDurable ==
    /\ srcMigPhase = "frozen"
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ srcFreezeState[srcMigFrom] = "committed"
    /\ srcDestDurableSeq[srcMigTo] = srcFrozenAt[srcMigFrom]
    /\ srcMigPhase' = "dest_ready"
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcGroupVars, dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 5 — SrcPublishOwner: CP atomically publishes new owner strictly from
\* CP "dest_ready" state (never peeking at live src/dst state!).
SrcPublishOwner ==
    /\ srcMigPhase = "dest_ready"
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigFrom
    /\ srcCpEpoch < MaxSrcEpoch
    /\ srcOwner' = srcMigTo
    /\ srcCpEpoch' = srcCpEpoch + 1
    /\ srcCpOwnerActivated' = FALSE
    /\ srcMigPhase' = "published"
    /\ UNCHANGED <<srcMigFrom, srcMigTo, srcMovesStarted, srcGroupVars,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 6a — SrcActivateDest: target activates locally preserving monotonic
\* PartitionSeq (srcSeq'[t] = srcDestDurableSeq[t]), while refusing to serve!
SrcActivateDest ==
    /\ srcMigPhase = "published"
    /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigTo
    /\ ~srcCpOwnerActivated
    /\ ~srcActive[srcMigTo]
    /\ srcActive' = [srcActive EXCEPT ![srcMigTo] = TRUE]
    /\ srcEpoch' = [srcEpoch EXCEPT ![srcMigTo] = srcCpEpoch]
    /\ srcSeq' = [srcSeq EXCEPT ![srcMigTo] = srcDestDurableSeq[srcMigTo]]
    /\ UNCHANGED <<srcCpVars, srcReclaimed, srcTerm, srcAckedEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSnapSeq, srcDestDurableSeq, srcPending, srcAnchorState, srcAnchorOp,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 6b — SrcAckActivated: CP commits OwnerActivated = TRUE and propagates
\* srcAckedEpoch'[t] = srcCpEpoch so t may now serve!
SrcAckActivated ==
    /\ srcMigPhase = "published"
    /\ srcMigTo \in SrcGroups
    /\ srcOwner = srcMigTo
    /\ ~srcCpOwnerActivated
    /\ srcActive[srcMigTo]
    /\ srcEpoch[srcMigTo] = srcCpEpoch
    /\ srcCpOwnerActivated' = TRUE
    /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![srcMigTo] = srcCpEpoch]
    /\ srcMigPhase' = "active"
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcMigFrom, srcMigTo, srcMovesStarted,
                   srcActive, srcReclaimed, srcTerm, srcEpoch,
                   srcFreezeState, srcFrozenAt, srcFrozenTerm,
                   srcSeq, srcSnapSeq, srcDestDurableSeq, srcPending, srcAnchorState, srcAnchorOp,
                   srcAckedThrough, srcResolvedSparse, srcTailLog,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

\* Step 7 — SrcReclaimSource: reclaim old source ONLY after Step 6b ack.
SrcReclaimSource ==
    /\ srcMigPhase = "active"
    /\ srcMigFrom \in SrcGroups /\ srcMigTo \in SrcGroups
    /\ srcOwner # srcMigFrom
    /\ srcCpOwnerActivated
    /\ ~srcReclaimed[srcMigFrom]
    /\ LET s == srcMigFrom
           t == srcMigTo
       IN /\ srcReclaimed' = [srcReclaimed EXCEPT ![s] = TRUE]
          /\ srcActive' = [srcActive EXCEPT ![s] = FALSE]
          /\ srcAckedEpoch' = [srcAckedEpoch EXCEPT ![s] = 0]
          /\ srcFreezeState' = [srcFreezeState EXCEPT ![s] = "none"]
          /\ srcFrozenAt' = [srcFrozenAt EXCEPT ![s] = 0]
          /\ srcFrozenTerm' = [srcFrozenTerm EXCEPT ![s] = 0]
          /\ srcSeq' = [srcSeq EXCEPT ![s] = 0]
          /\ srcDestDurableSeq' = [srcDestDurableSeq EXCEPT ![t] = 0]
          /\ srcPending' = [srcPending EXCEPT ![s] = EmptyFn]
          /\ srcAnchorState' = [srcAnchorState EXCEPT ![s] = [a \in Anchors |-> "Absent"]]
          /\ srcAnchorOp' = [srcAnchorOp EXCEPT ![s] = [a \in Anchors |-> 0]]
          /\ srcAckedThrough' = [srcAckedThrough EXCEPT ![s] = 0]
          /\ srcResolvedSparse' = [srcResolvedSparse EXCEPT ![s] = {}]
          /\ srcSnapSeq' = 0
          /\ srcTailLog' = <<>>
          /\ srcMigFrom' = "None"
          /\ srcMigTo' = "None"
          /\ srcMigPhase' = "idle"
    /\ UNCHANGED <<srcOwner, srcCpEpoch, srcCpOwnerActivated, srcMovesStarted,
                   srcTerm, srcEpoch,
                   dstCpVars, dstGroupVars, netVars, oracleVars>>

-----------------------------------------------------------------------------
(* Real 7-Step ClusterPartitionMove.tla Migration — Destination Partition *)

\* Step 1a — DstStartMigration: register migration intent in CP ("preparing").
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

\* Step 1b — DstInstallSnap: capture consistent snapshot at committed seq S
\* (copying durable dstRetiredThrough and sparse dstOutcomes) onto target t.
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
                IF BugLostOutcomeOnDestMove THEN EmptyFn ELSE dstOutcomes[s]]
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstTerm, dstEpoch, dstSeq, netVars, oracleVars>>

\* Step 2 / Step 4a — DstStreamTail: replay next contiguous committed WAL entry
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
                   THEN /\ dstOutcomes' = [dstOutcomes EXCEPT ![t] =
                              IF BugLostOutcomeOnDestMove \/ e.op <= dstRetiredThrough[t]
                              THEN @
                              ELSE FnPut(@, e.op, e.outcome)]
                        /\ UNCHANGED dstRetiredThrough
                   ELSE \* e.kind = "Retire"
                        LET newRet == MaxVal(dstRetiredThrough[t], e.through)
                        IN /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![t] = newRet]
                           /\ dstOutcomes' = [dstOutcomes EXCEPT ![t] = FnPruneLeq(@, newRet)]
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstActive, dstReclaimed, dstTerm, dstEpoch, dstAckedEpoch,
                   dstFreezeState, dstFrozenAt, dstFrozenTerm, dstSeq, dstSnapSeq, dstTailLog,
                   netVars, oracleVars>>

\* Step 3a — DstSendFreezeCmd: CP enters "freezing" and issues FreezeCmd.
DstSendFreezeCmd ==
    /\ dstMigPhase \in {"snapshotted", "streaming"}
    /\ dstMigFrom \in DstGroups /\ dstMigTo \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstMigPhase' = "freezing"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstGroupVars, netVars, oracleVars>>

\* Step 3b — DstDeliverFreezeCmd: appends an UNCOMMITTED freeze entry carrying
\* current dstTerm[s] (fenced if DstFailover bumps dstTerm[s] before commit!).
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

\* Step 3c — DstCommitFreeze: quorum-commits appended freeze iff dstFrozenTerm[s] = dstTerm[s].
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

\* Step 3d — DstObserveFreeze: coordinator observes quorum-committed freeze at F.
DstObserveFreeze ==
    /\ dstMigPhase = "freezing"
    /\ dstMigFrom \in DstGroups
    /\ dstOwner = dstMigFrom
    /\ dstFreezeState[dstMigFrom] = "committed"
    /\ dstMigPhase' = "frozen"
    /\ UNCHANGED <<srcCpVars, srcGroupVars,
                   dstOwner, dstCpEpoch, dstCpOwnerActivated, dstMigFrom, dstMigTo, dstMovesStarted,
                   dstGroupVars, netVars, oracleVars>>

\* Step 4b — DstVerifyDestDurable: coordinator verifies target t is durable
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

\* Step 5 — DstPublishOwner: CP atomically publishes new owner strictly from
\* CP "dest_ready" state (never peeking at live src/dst state!).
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

\* Step 6a — DstActivateDest: target activates locally preserving monotonic
\* PartitionSeq (dstSeq'[t] = dstDestDurableSeq[t]), while refusing to serve!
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

\* Step 6b — DstAckActivated: CP commits OwnerActivated = TRUE and propagates
\* dstAckedEpoch'[t] = dstCpEpoch so t may now serve!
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

\* Step 7 — DstReclaimSource: reclaim old source ONLY after Step 6b ack.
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
          /\ dstRetiredThrough' = [dstRetiredThrough EXCEPT ![s] = 0]
          /\ dstOutcomes' = [dstOutcomes EXCEPT ![s] = EmptyFn]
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

\* Enabled only when both partitions are idle & writable, all pending intents
\* are resolved, abortCmds drained, Dst retired through Src's watermark, and
\* sparse outcomes are empty. Running TLC with deadlock check ON proves no
\* wedged protocol state exists!
Done ==
    /\ srcMigPhase = "idle"
    /\ dstMigPhase = "idle"
    /\ SrcPartitionWritable
    /\ DstPartitionWritable
    /\ srcPending[srcOwner] = EmptyFn
    /\ dstOutcomes[dstOwner] = EmptyFn
    /\ dstRetiredThrough[dstOwner] = srcAckedThrough[srcOwner]
    /\ abortCmds = {}
    /\ deliverMsgs = {}
    /\ UNCHANGED vars

Next ==
    \* Source outbox protocol
    \/ \E g \in SrcGroups : SrcCommitIntent(g)
    \/ \E g \in SrcGroups, op \in 1..MaxSrcSeq : SrcSendDeliver(g, op)
    \/ \E g \in SrcGroups, op \in 1..MaxSrcSeq : SrcResolveAccepted(g, op)
    \/ \E g \in SrcGroups, a \in Anchors : FirstAnchorMutation(g, a)
    \/ \E a \in Anchors : IssueRacingAbort(a)
    \/ \E g \in SrcGroups, op \in 1..MaxSrcSeq : SrcAbortPending(g, op)
    \/ \E g \in SrcGroups : SrcSendRetire(g)
    \* Destination durable dedup & retirement
    \/ \E g \in DstGroups, op \in 1..MaxSrcSeq, out \in Outcomes : DstProcessFresh(g, op, out)
    \/ \E g \in DstGroups, op \in 1..MaxSrcSeq : DstReplayCachedOutcome(g, op)
    \/ \E g \in DstGroups, op \in 1..MaxSrcSeq : DstIgnorePostRetireDup(g, op)
    \/ \E g \in DstGroups, k \in 1..MaxSrcSeq : DstApplyRetire(g, k)
    \* Network drops & load-bearing primary failovers
    \/ \E m \in replyMsgs : DropReply(m)
    \/ \E k \in retireMsgs : DropRetire(k)
    \/ \E g \in SrcGroups : SrcFailover(g)
    \/ \E g \in DstGroups : DstFailover(g)
    \* 7-step Source partition migration (1:1 with ClusterPartitionMove.tla)
    \/ SrcStartMigration
    \/ SrcInstallSnap
    \/ SrcStreamTail
    \/ SrcSendFreezeCmd
    \/ SrcDeliverFreezeCmd
    \/ SrcCommitFreeze
    \/ SrcObserveFreeze
    \/ SrcVerifyDestDurable
    \/ SrcPublishOwner
    \/ SrcActivateDest
    \/ SrcAckActivated
    \/ SrcReclaimSource
    \* 7-step Destination partition migration (1:1 with ClusterPartitionMove.tla)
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
    /\ \A g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcSendDeliver(g, op))
    /\ \A g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcResolveAccepted(g, op))
    /\ \A g \in SrcGroups, op \in 1..MaxSrcSeq : WF_vars(SrcAbortPending(g, op))
    /\ \A g \in SrcGroups : WF_vars(SrcSendRetire(g))
    /\ \A g \in DstGroups, op \in 1..MaxSrcSeq : WF_vars(\E out \in Outcomes : DstProcessFresh(g, op, out))
    /\ \A g \in DstGroups, op \in 1..MaxSrcSeq : WF_vars(DstReplayCachedOutcome(g, op))
    /\ \A g \in DstGroups, op \in 1..MaxSrcSeq : WF_vars(DstIgnorePostRetireDup(g, op))
    /\ \A g \in DstGroups, k \in 1..MaxSrcSeq : WF_vars(DstApplyRetire(g, k))
    /\ WF_vars(SrcInstallSnap)
    /\ WF_vars(SrcStreamTail)
    /\ WF_vars(SrcSendFreezeCmd)
    /\ WF_vars(SrcDeliverFreezeCmd)
    /\ WF_vars(SrcCommitFreeze)
    /\ WF_vars(SrcObserveFreeze)
    /\ WF_vars(SrcVerifyDestDurable)
    /\ WF_vars(SrcPublishOwner)
    /\ WF_vars(SrcActivateDest)
    /\ WF_vars(SrcAckActivated)
    /\ WF_vars(SrcReclaimSource)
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

\* No opID is ever applied twice on Dst, even across failover, lost replies,
\* delayed post-retire duplicates, or live migration of Src or Dst.
ExactlyOnceEffect ==
    ~doubleApplied

\* Durable dstRetiredThrough watermark never decreases across failover or migration
\* (and Src's contiguous acked watermark likewise never regresses).
MonotonicRetiredWatermark ==
    /\ dstRetiredThrough[dstOwner] = globalDstRetiredThrough
    /\ srcAckedThrough[srcOwner] = globalSrcAckedThrough

\* dstRetiredThrough never exceeds Src's durable contiguous resolved watermark —
\* never prematurely retires an unresolved op whose outcome Src hasn't durably recorded!
RetireOnlyAfterSourceDurable ==
    /\ globalDstRetiredThrough <= globalSrcAckedThrough
    /\ \A g \in DstGroups : ~dstReclaimed[g] => dstRetiredThrough[g] <= globalSrcAckedThrough
    /\ \A op \in (allCommittedIntents \ globalSrcResolved) : op > globalDstRetiredThrough

\* AbortPending never deletes/aborts an anchor after FirstAnchorMutation implicitly committed it.
NoAbortAfterImplicitCommit ==
    /\ ~abortedAfterCommit
    /\ \A a \in everImplicitlyCommitted : srcAnchorState[srcOwner][a] = "Committed"

\* Anchor finality strictly matches Dst execution outcome:
\*   - Committed anchors MUST have an Accepted outcome applied on Dst.
\*   - Aborted anchors MUST NEVER have been applied on Dst.
AnchorOutcomeConsistency ==
    \A a \in Anchors :
        LET op == anchorOp[a]
        IN /\ (srcAnchorState[srcOwner][a] = "Committed" =>
                  /\ op > 0
                  /\ op \in DOMAIN globalDstOutcomes
                  /\ globalDstOutcomes[op] = "Accepted"
                  /\ op \in dstAppliedOps)
           /\ (srcAnchorState[srcOwner][a] = "Aborted" =>
                  op \notin dstAppliedOps)

\* Monotonic PartitionSeq on both Src and Dst across failovers and live moves
\* (never resets, never regresses, never skips).
MonotonicPartitionSeq ==
    /\ (IF srcActive[srcOwner] THEN srcSeq[srcOwner] ELSE srcDestDurableSeq[srcOwner]) = globalSrcSeq
    /\ (IF dstActive[dstOwner] THEN dstSeq[dstOwner] ELSE dstDestDurableSeq[dstOwner]) = globalDstSeq
    /\ \A op \in allCommittedIntents : op <= globalSrcSeq

\* Every unresolved pending intent survives failover and Src migration.
NoLostPendingIntent ==
    (allCommittedIntents \ globalSrcResolved) \subseteq DOMAIN srcPending[srcOwner]

\* Every durable Dst outcome > dstRetiredThrough survives failover and Dst migration.
NoLostOutcomeBeforeRetire ==
    \A op \in DOMAIN globalDstOutcomes :
        op > globalDstRetiredThrough =>
            /\ op \in DOMAIN dstOutcomes[dstOwner]
            /\ dstOutcomes[dstOwner][op] = globalDstOutcomes[op]

\* Sparse outcome table contains ONLY ops strictly > dstRetiredThrough
\* (and Src sparse resolved set contains ONLY ops strictly > srcAckedThrough).
BoundedSparseOutcomes ==
    /\ \A g \in DstGroups : \A op \in DOMAIN dstOutcomes[g] : op > dstRetiredThrough[g]
    /\ \A g \in SrcGroups : \A op \in srcResolvedSparse[g] : op > srcAckedThrough[g]

\* Migrating group serves nothing before OwnerActivated at its epoch.
ServeAfterAckOnly ==
    /\ ~servedBeforeAck
    /\ \A g \in SrcGroups :
        SrcLocallyWritable(g) => (g = srcOwner /\ srcCpOwnerActivated /\ srcEpoch[g] = srcCpEpoch)
    /\ \A g \in DstGroups :
        DstLocallyWritable(g) => (g = dstOwner /\ dstCpOwnerActivated /\ dstEpoch[g] = dstCpEpoch)

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Every committed pending intent eventually resolves durably on Src and
\* retires durably on Dst (pruning sparse outcomes).
AllIntentsEventuallyResolveAndRetire ==
    \A op \in 1..MaxSrcSeq :
        [](op \in allCommittedIntents =>
            <>(op \in globalSrcResolved /\ dstRetiredThrough[dstOwner] >= op))

\* Every started Src or Dst migration eventually completes back to idle & writable.
AllMigrationsEventuallyComplete ==
    /\ [](srcMigPhase # "idle" => <>(srcMigPhase = "idle" /\ SrcPartitionWritable))
    /\ [](dstMigPhase # "idle" => <>(dstMigPhase = "idle" /\ DstPartitionWritable))

=============================================================================
