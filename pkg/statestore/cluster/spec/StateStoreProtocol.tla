--------------------------- MODULE StateStoreProtocol ---------------------------
(*
 * Full PacificA TLA+ specification of the Inngest State Store durable-only
 * replication, lease, and membership protocol.
 *
 * Fidelity guarantees (1:1 with table.go, controller.go, replica.go,
 * replicator.go, lease.go, node.go, follower.go):
 *   1. Per-node asynchronous table views (nodeTerm, nodePrimary, appliedInSync,
 *      appliedExpanding) updated via DeliverTable(n) or SendReport(n) replies,
 *      so a stale primary may attempt ClientWrite, ReplicateRecord, or
 *      CommitRecord before observing a newer routing table.
 *   2. Explicit discrete monotonic clock (now \in 0..MaxTime, LeaseTTL, Tick)
 *      and table-gated coordinator lease renewal (SendReport). ElectPrimary
 *      has NO omniscient ~leaseHeld[primary] guard: AtMostOneServingPrimary
 *      is proven strictly from table-gated renewal + WaitLeaseBeforeOpen
 *      (openNotBefore[c] = now + LeaseTTL) + primary-owned planned transfer
 *      (PrepareTransfer -> CommitTransferPrimary / AbortTransfer) with
 *      same-term plannedTransfer fencing across DeliverTable and SendReport
 *      and strict Table-only Raft commit guards (no omniscient target checks).
 *   3. Raft Table-backed two-phase ISR expansion (expanding, expandingBoot):
 *      BeginExpand(p, f) adds f to Table expanding (binding CandidateBootID to
 *      nodeBoot[f]), CommitRecord(p, idx) commits across
 *      appliedInSync[p] \union appliedExpanding[p] (delivered asynchronously
 *      matching Replicator.UpdateMembers), CommitExpandInSync(p, f) atomically
 *      moves f from expanding to inSync with Table-only boot validation, and
 *      AbortExpand(p, f) removes f from expanding. ElectPrimary and
 *      CommitTransferPrimary clear expanding = {}.
 *   4. Pure-PacificA deposition (no local self-rollback on higher-term
 *      DeliverTable, SendReport, ReplicateRecord, or StartRecoverTruncate) +
 *      explicit ModeRecovering single task slot (StartRecoverTruncate ->
 *      FinishRecover, crash-safe at any point, excluded from election and
 *      promotion start).
 *   5. Explicit RecTermBarrier (PromoteAppendBarrier + ConfirmTermBarrier),
 *      non-shrinking RF=3 ElectPrimary(c, newISR) keeping live followers,
 *      uncommitted writes on partitioned primaries, strictly primary-proposed
 *      ShrinkInSync, and split Crash(n)/RegisterNode(n) exposing the
 *      pre-registration stale-report window.
 *   6. Strong safety invariants hold UNCONDITIONALLY with zero exceptions:
 *      AtMostOneServingPrimary, ServingPrimaryMatchesTable, LogMatching,
 *      LeaderCompleteness, NoCommittedRecordLost, TableStructuralInvariants.
 *   7. Companion liveness specification (LivenessSpec) with weak fairness
 *      under finite faults verifying EventuallyServing and
 *      AlwaysRecoversToServing.
 *
 * Run Safety with everystate / TLC:
 *   everystate -workers auto -deadlock \
 *     -config StateStoreProtocol_DurableAcks.cfg StateStoreProtocol.tla
 *
 * Run Liveness with everystate / TLC:
 *   everystate -workers auto -deadlock \
 *     -config StateStoreProtocol_Liveness.cfg StateStoreProtocol.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences, TLC

CONSTANTS
    Nodes,            \* Set of replica node IDs (model values for symmetry in safety)
    RF,               \* Target replication factor (3)
    MaxTerm,          \* Bound on election terms for finite model checking
    MaxEpoch,         \* Bound on table epochs for finite model checking
    MaxLSN,           \* Bound on client data writes per log for finite model checking
    MaxBoot,          \* Bound on per-node reboot generations
    LeaseTTL,         \* Discrete monotonic lease duration (e.g. 1 or 2 ticks)
    MaxTime,          \* Bound on discrete monotonic clock
    MaxFaults         \* Fault budget for LivenessSpec (0 in safety config)

VARIABLES
    \* Authoritative Raft-replicated routing table (enforced by Table.Apply).
    epoch,
    term,
    minCommittedTerm,
    primary,
    primaryBoot,
    inSync,
    expanding,        \* Raft Table ShardRow.Expanding (disjoint from inSync)
    expandingBoot,    \* [Nodes -> 0..MaxBoot] (recorded CandidateBootID for expanding peers)
    preBarrierInSync,
    waitLeaseBeforeOpen,
    nodeBoot,         \* Table.Nodes[n].BootID

    \* Monotonic discrete time.
    now,              \* Current monotonic tick in 0..MaxTime

    \* Per-replica local state (asynchronous table views, lease, WAL).
    localBoot,        \* Running process BootID on node n (advances on Crash before RegisterNode)
    nodeTerm,         \* Last shard Term observed locally by node n
    nodePrimary,      \* Last shard Primary observed locally by node n
    appliedInSync,    \* Last shard InSync set observed locally by primary node n ({} on followers)
    appliedExpanding, \* Last shard Expanding set observed locally by primary node n ({} on followers)
    durableLog,       \* [Nodes -> Seq([term: Nat, lsn: Nat, isBarrier: BOOLEAN])]
    serving,          \* [Nodes -> BOOLEAN] (ModePrimary && open && lease valid)
    promoting,        \* [Nodes -> BOOLEAN] (ModeInit && actively promoting for nodeTerm[n])
    recovering,       \* [Nodes -> BOOLEAN] (ModeRecovering: WAL-first applied-suffix truncation slot)
    plannedTransfer,  \* [Nodes -> BOOLEAN] (Replica.plannedTransfer: self-fenced for same-term transfer)
    transferTarget,   \* [Nodes -> Nodes \union {"none"}] (single in-flight planned transfer target)
    localLeaseExpiry, \* [Nodes -> Nat] (0 = expired/no lease; valid iff now < localLeaseExpiry[n])
    openNotBefore,    \* [Nodes -> Nat] (0 = ready; else local WaitLeaseBeforeOpen deadline)
    partitioned,      \* [Nodes -> BOOLEAN]

    \* Last ShardReport visible to the controller (LastTerm, DurableLSN, BootID);
    \* retains stale state until SendReport or RegisterNode commits.
    reportedTerm,     \* [Nodes -> Nat]
    reportedLSN,      \* [Nodes -> Nat]
    reportedBoot,     \* [Nodes -> Nat]

    \* Auxiliary oracle state for safety invariants.
    committed,        \* Set of records ever acknowledged as committed

    \* Finite-fault budget used exclusively by LivenessSpec (constant 0 in Spec).
    faultBudget

vars == <<
    epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
    expanding, expandingBoot, preBarrierInSync, waitLeaseBeforeOpen, nodeBoot,
    now, localBoot, nodeTerm, nodePrimary, appliedInSync, appliedExpanding,
    durableLog, serving, promoting, recovering, plannedTransfer, transferTarget,
    localLeaseExpiry, openNotBefore, partitioned, reportedTerm, reportedLSN,
    reportedBoot, committed, faultBudget
>>

NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* Helpers

LastTerm(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].term

LastLSN(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].lsn

LogContains(log, rec) ==
    \E i \in 1..Len(log) : log[i] = rec

DataRecordCount(log) ==
    Cardinality({i \in 1..Len(log) : ~log[i].isBarrier})

\* Highest prefix index 0..min(Len(log1), Len(log2)) where log1 and log2 agree.
MatchingPrefixLen(log1, log2) ==
    LET minLen   == IF Len(log1) <= Len(log2) THEN Len(log1) ELSE Len(log2)
        matching == {k \in 0..minLen : \A i \in 1..k : log1[i] = log2[i]}
    IN CHOOSE k \in matching : \A j \in matching : k >= j

\* Primary boot currency against the authoritative Raft table (ProposerBootID ==
\* shard.PrimaryBootID /\ Table.Nodes[primary].BootID == shard.PrimaryBootID).
IsPrimaryBootCurrent(p) ==
    /\ p = primary
    /\ nodeBoot[p] = primaryBoot
    /\ localBoot[p] = primaryBoot

\* Report boot matches Table.Nodes[n].BootID (Controller.reportBootMatches).
ReportBootMatches(n) ==
    reportedBoot[n] = nodeBoot[n]

\* Barrier record for term t present in primary p's durable log.
HasTermBarrier(log, t) ==
    \E i \in 1..Len(log) : log[i].term = t /\ log[i].isBarrier

TermBarrierRec(log, t) ==
    LET idx == CHOOSE i \in 1..Len(log) : log[i].term = t /\ log[i].isBarrier
    IN log[idx]

LogRecSet(log) ==
    {log[i] : i \in 1..Len(log)}

-----------------------------------------------------------------------------
\* Initial states

InitBarrier == [term |-> 1, lsn |-> 1, isBarrier |-> TRUE]

\* Post-bootstrap steady-state initial predicate (symmetric across Nodes for
\* Safety with SYMMETRY NodeSymmetry): Term=1 barrier already confirmed across
\* all RF=3 replicas so every safety epoch exercises writes, failovers,
\* transfers, shrink/expand, crashes, partitions, and ModeRecovering truncations.
InitWithPrimary(p0) ==
    /\ epoch = 1
    /\ term = 1
    /\ minCommittedTerm = 1
    /\ primary = p0
    /\ primaryBoot = 1
    /\ inSync = Nodes
    /\ expanding = {}
    /\ expandingBoot = [n \in Nodes |-> 0]
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ appliedExpanding = [n \in Nodes |-> {}]
    /\ durableLog = [n \in Nodes |-> <<InitBarrier>>]
    /\ serving = [n \in Nodes |-> n = p0]
    /\ promoting = [n \in Nodes |-> FALSE]
    /\ recovering = [n \in Nodes |-> FALSE]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ transferTarget = [n \in Nodes |-> "none"]
    /\ localLeaseExpiry = [n \in Nodes |-> IF n = p0 THEN LeaseTTL ELSE 0]
    /\ openNotBefore = [n \in Nodes |-> 0]
    /\ partitioned = [n \in Nodes |-> FALSE]
    /\ reportedTerm = [n \in Nodes |-> 1]
    /\ reportedLSN = [n \in Nodes |-> 1]
    /\ reportedBoot = [n \in Nodes |-> 1]
    /\ committed = {InitBarrier}
    /\ faultBudget = MaxFaults

\* Symmetric initial predicate (for safety with SYMMETRY NodeSymmetry).
Init == \E p0 \in Nodes : InitWithPrimary(p0)

\* Cold empty-log CmdInit initial predicate (for liveness without SYMMETRY:
\* exercises initial term-1 barrier promotion AND idle empty-log failover).
LivenessInit ==
    LET p0 == CHOOSE n \in Nodes : TRUE
    IN
    /\ epoch = 1
    /\ term = 1
    /\ minCommittedTerm = 0
    /\ primary = p0
    /\ primaryBoot = 1
    /\ inSync = Nodes
    /\ expanding = {}
    /\ expandingBoot = [n \in Nodes |-> 0]
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ appliedExpanding = [n \in Nodes |-> {}]
    /\ durableLog = [n \in Nodes |-> <<>>]
    /\ serving = [n \in Nodes |-> FALSE]
    /\ promoting = [n \in Nodes |-> n = p0]
    /\ recovering = [n \in Nodes |-> FALSE]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ transferTarget = [n \in Nodes |-> "none"]
    /\ localLeaseExpiry = [n \in Nodes |-> IF n = p0 THEN LeaseTTL ELSE 0]
    /\ openNotBefore = [n \in Nodes |-> 0]
    /\ partitioned = [n \in Nodes |-> FALSE]
    /\ reportedTerm = [n \in Nodes |-> 0]
    /\ reportedLSN = [n \in Nodes |-> 0]
    /\ reportedBoot = [n \in Nodes |-> 1]
    /\ committed = {}
    /\ faultBudget = MaxFaults

-----------------------------------------------------------------------------
\* Discrete monotonic clock

\* Advance monotonic time by 1 tick. Mirrors Replica.checkPrimary immediately
\* revoking serving authority once MonoNow() >= lease.expiry, and canonicalizes
\* elapsed lease expiries and openNotBefore deadlines to 0.
Tick ==
    /\ now < MaxTime
    /\ LET nextNow == now + 1
       IN
        /\ now' = nextNow
        /\ serving' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN FALSE ELSE serving[n]]
        /\ localLeaseExpiry' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN 0 ELSE localLeaseExpiry[n]]
        /\ openNotBefore' = [n \in Nodes |-> IF nextNow >= openNotBefore[n] THEN 0 ELSE openNotBefore[n]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   promoting, recovering, plannedTransfer, transferTarget,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   committed, faultBudget>>

-----------------------------------------------------------------------------
\* Asynchronous table delivery & table-gated heartbeat renewal

\* Node n asynchronously observes the current authoritative Raft table
\* (Replica.ApplyTable + Replicator.UpdateMembers).
\*   - Pure-PacificA deposition: durableLog is NEVER rolled back locally on
\*     deposition; a deposed primary transitions cleanly to follower state.
\*   - Single task slot: promotion cannot start while recovering[n] = TRUE.
\*   - Preserves same-term plannedTransfer fencing across unrelated epoch bumps.
\*   - Delivers both appliedInSync[n] and appliedExpanding[n] on active primary.
DeliverTable(n) ==
    /\ ~partitioned[n]
    /\ LET isAuthPrimary == (n = primary /\ localBoot[n] = primaryBoot)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer /\ ~recovering[n]
           enteringNewPromotion == effectivePrimary /\ minCommittedTerm < term /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
           targetPrimaryView == IF effectivePrimary THEN n ELSE "none"
           targetAppliedISR == IF effectivePrimary THEN inSync ELSE {}
           targetAppliedExp == IF effectivePrimary THEN expanding ELSE {}
           targetPlannedTransfer == fencedTransfer
           targetTransferTarget == IF fencedTransfer THEN transferTarget[n] ELSE "none"
           needsUpdate ==
               \/ nodeTerm[n] # term
               \/ nodePrimary[n] # targetPrimaryView
               \/ appliedInSync[n] # targetAppliedISR
               \/ appliedExpanding[n] # targetAppliedExp
               \/ plannedTransfer[n] # targetPlannedTransfer
               \/ transferTarget[n] # targetTransferTarget
               \/ (~effectivePrimary /\ (serving[n] \/ promoting[n] \/ localLeaseExpiry[n] > 0 \/ openNotBefore[n] > 0))
       IN
        /\ needsUpdate
        /\ nodeTerm' = [nodeTerm EXCEPT ![n] = term]
        /\ nodePrimary' = [nodePrimary EXCEPT ![n] = targetPrimaryView]
        /\ appliedInSync' = [appliedInSync EXCEPT ![n] = targetAppliedISR]
        /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = targetAppliedExp]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = targetPlannedTransfer]
        /\ transferTarget' = [transferTarget EXCEPT ![n] = targetTransferTarget]
        /\ IF enteringNewPromotion THEN
               /\ serving' = [serving EXCEPT ![n] = FALSE]
               /\ promoting' = [promoting EXCEPT ![n] = TRUE]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![n] = IF waitLeaseBeforeOpen THEN now + LeaseTTL ELSE 0]
           ELSE IF effectivePrimary THEN
               /\ UNCHANGED <<serving, promoting, localLeaseExpiry, openNotBefore>>
           ELSE
               \* Follower, pure-PacificA deposed/rebooted primary, recovering
               \* replica, or fenced planned transfer: immediately close & revoke
               \* while keeping durableLog intact.
               /\ serving' = [serving EXCEPT ![n] = FALSE]
               /\ promoting' = [promoting EXCEPT ![n] = FALSE]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, durableLog,
                   recovering, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* Table-gated heartbeat report to coordinator (CoordinatorLeaseBook.RecordReport
\* + Node.reportOnce):
\*   - Records (LastTerm, DurableLSN, BootID) when localBoot[n] = nodeBoot[n].
\*   - Grants localLeaseExpiry'[n] = now + LeaseTTL ONLY if n is authoritative
\*     un-rebooted primary in Raft Table, NOT fenced by same-term plannedTransfer,
\*     and NOT in ModeRecovering.
\*   - Otherwise immediately revokes localLeaseExpiry'[n] = 0, closes serving[n],
\*     and delivers the latest table (pure-PacificA RevokeIfDeposedBy, keeping
\*     durableLog intact).
\*   - Re-opens an already-confirmed primary whose lease temporarily expired
\*     without failover (or after AbortTransfer cleared plannedTransfer).
SendReport(n) ==
    /\ ~partitioned[n]
    /\ localBoot[n] = nodeBoot[n]
    /\ LET isAuthPrimary == IsPrimaryBootCurrent(n)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer /\ ~recovering[n]
           enteringNewPromotion == effectivePrimary /\ minCommittedTerm < term /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
           canReopen == effectivePrimary /\ ~enteringNewPromotion /\ ~promoting[n] /\ minCommittedTerm = term
           targetPrimaryView == IF effectivePrimary THEN n ELSE "none"
           targetAppliedISR == IF effectivePrimary THEN inSync ELSE {}
           targetAppliedExp == IF effectivePrimary THEN expanding ELSE {}
           targetPlannedTransfer == fencedTransfer
           targetTransferTarget == IF fencedTransfer THEN transferTarget[n] ELSE "none"
           curTerm == LastTerm(durableLog[n])
           curLSN  == LastLSN(durableLog[n])
           reportChanged == (reportedTerm[n] # curTerm) \/ (reportedLSN[n] # curLSN) \/ (reportedBoot[n] # localBoot[n])
           leaseNeedsUpdate ==
               IF effectivePrimary
               THEN (localLeaseExpiry[n] < now + LeaseTTL) \/ enteringNewPromotion \/ (nodeTerm[n] # term) \/ (nodePrimary[n] # targetPrimaryView) \/ (appliedInSync[n] # targetAppliedISR) \/ (appliedExpanding[n] # targetAppliedExp) \/ (plannedTransfer[n] # targetPlannedTransfer) \/ (transferTarget[n] # targetTransferTarget) \/ (canReopen /\ ~serving[n])
               ELSE (localLeaseExpiry[n] > 0) \/ serving[n] \/ promoting[n] \/ (nodeTerm[n] # term) \/ (nodePrimary[n] # targetPrimaryView) \/ (appliedInSync[n] # targetAppliedISR) \/ (appliedExpanding[n] # targetAppliedExp) \/ (plannedTransfer[n] # targetPlannedTransfer) \/ (transferTarget[n] # targetTransferTarget)
       IN
        /\ (reportChanged \/ leaseNeedsUpdate)
        /\ reportedTerm' = [reportedTerm EXCEPT ![n] = curTerm]
        /\ reportedLSN' = [reportedLSN EXCEPT ![n] = curLSN]
        /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
        /\ nodeTerm' = [nodeTerm EXCEPT ![n] = term]
        /\ nodePrimary' = [nodePrimary EXCEPT ![n] = targetPrimaryView]
        /\ appliedInSync' = [appliedInSync EXCEPT ![n] = targetAppliedISR]
        /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = targetAppliedExp]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = targetPlannedTransfer]
        /\ transferTarget' = [transferTarget EXCEPT ![n] = targetTransferTarget]
        /\ IF effectivePrimary THEN
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = now + LeaseTTL]
               /\ IF enteringNewPromotion THEN
                      /\ serving' = [serving EXCEPT ![n] = FALSE]
                      /\ promoting' = [promoting EXCEPT ![n] = TRUE]
                      /\ openNotBefore' = [openNotBefore EXCEPT ![n] = IF waitLeaseBeforeOpen THEN now + LeaseTTL ELSE 0]
                  ELSE IF canReopen THEN
                      /\ serving' = [serving EXCEPT ![n] = TRUE]
                      /\ UNCHANGED <<promoting, openNotBefore>>
                  ELSE
                      /\ UNCHANGED <<serving, promoting, openNotBefore>>
           ELSE
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
               /\ serving' = [serving EXCEPT ![n] = FALSE]
               /\ promoting' = [promoting EXCEPT ![n] = FALSE]
               /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, durableLog,
                   recovering, partitioned, committed, faultBudget>>

-----------------------------------------------------------------------------
\* Data-plane, promotion WAL, & ModeRecovering actions

\* ClientWrite(p): allowed whenever p believes it is serving with an unexpired
\* monotonic lease, EVEN IF p is partitioned or stale in Raft Table!
ClientWrite(p) ==
    /\ serving[p]
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ nodePrimary[p] = p
    /\ DataRecordCount(durableLog[p]) < MaxLSN
    /\ LET nextRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> FALSE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, nextRec)]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, serving,
                   promoting, recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Newly promoted primary durably appends RecTermBarrier(nodeTerm[p]) once per term
\* (Replica.setupPromotionReplicator: if walPrevTerm < shard.Term).
PromoteAppendBarrier(p) ==
    /\ promoting[p]
    /\ ~serving[p]
    /\ ~recovering[p]
    /\ nodePrimary[p] = p
    /\ LastTerm(durableLog[p]) < nodeTerm[p]
    /\ LET barrierRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> TRUE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, barrierRec)]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, serving,
                   promoting, recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Explicit ModeRecovering applied-suffix truncation (Replica.truncateAppliedSuffix):
\* When follower f holds a conflicting uncommitted suffix at an overlapping LSN
\* against primary p, f enters ModeRecovering (recovering'[f] = TRUE, single task
\* slot excluding election and promotion start) and executes WAL-first
\* RecShardTruncate (durableLog'[f] = SubSeq(durableLog[f], 1, anchorIdx)).
StartRecoverTruncate(p, f) ==
    /\ (serving[p] /\ now < localLeaseExpiry[p]) \/ promoting[p]
    /\ ~recovering[p]
    /\ nodePrimary[p] = p
    /\ f \in Nodes \ {p}
    /\ ~recovering[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ (nodeTerm[p] = nodeTerm[f]) => (~serving[f] /\ ~promoting[f])
    /\ LET anchorIdx == MatchingPrefixLen(durableLog[p], durableLog[f])
       IN
        /\ anchorIdx < Len(durableLog[f])
        /\ durableLog' = [durableLog EXCEPT ![f] = SubSeq(@, 1, anchorIdx)]
        /\ recovering' = [recovering EXCEPT ![f] = TRUE]
        /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
        /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
        /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
        /\ appliedExpanding' = [appliedExpanding EXCEPT ![f] = {}]
        /\ serving' = [serving EXCEPT ![f] = FALSE]
        /\ promoting' = [promoting EXCEPT ![f] = FALSE]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN FALSE ELSE @]
        /\ transferTarget' = [transferTarget EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN "none" ELSE @]
        /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
        /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, committed,
                   faultBudget>>

\* Complete ModeRecovering rebuild and return cleanly to ModeFollower
\* (Replica.handleTruncateDone). Single task slot: promotion only starts after
\* ~recovering[f].
FinishRecover(f) ==
    /\ recovering[f]
    /\ recovering' = [recovering EXCEPT ![f] = FALSE]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Durable follower replication: appends the next contiguous record from p to f
\* when durableLog[f] is a strict prefix of durableLog[p], f is not in
\* ModeRecovering, and f's term allows it (Follower.HandleBatch:
\* batch.Term >= f.term && batch.Term >= f.lastTerm). A higher-term batch also
\* performs pure-PacificA deposition of f without local rollback.
ReplicateRecord(p, f) ==
    /\ (serving[p] /\ now < localLeaseExpiry[p]) \/ promoting[p]
    /\ ~recovering[p]
    /\ nodePrimary[p] = p
    /\ f \in Nodes \ {p}
    /\ ~recovering[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ (nodeTerm[p] = nodeTerm[f]) => (~serving[f] /\ ~promoting[f])
    /\ Len(durableLog[f]) < Len(durableLog[p])
    /\ MatchingPrefixLen(durableLog[p], durableLog[f]) = Len(durableLog[f])
    /\ LET nextRec == durableLog[p][Len(durableLog[f]) + 1]
       IN
        /\ durableLog' = [durableLog EXCEPT ![f] = Append(@, nextRec)]
        /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
        /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
        /\ IF nodeTerm[p] > nodeTerm[f] THEN
               /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
               /\ appliedExpanding' = [appliedExpanding EXCEPT ![f] = {}]
               /\ serving' = [serving EXCEPT ![f] = FALSE]
               /\ promoting' = [promoting EXCEPT ![f] = FALSE]
               /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = FALSE]
               /\ transferTarget' = [transferTarget EXCEPT ![f] = "none"]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
           ELSE
               /\ UNCHANGED <<appliedInSync, appliedExpanding, serving,
                              promoting, plannedTransfer, transferTarget,
                              localLeaseExpiry, openNotBefore>>
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, recovering,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   committed, faultBudget>>

\* Contiguous prefix CommitLevelAll across primary's asynchronously delivered
\* appliedInSync[p] \union appliedExpanding[p] (matching Replicator.UpdateMembers
\* and Replicator.recomputeCommittedLocked).
CommitRecord(p, idx) ==
    /\ serving[p]
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ nodePrimary[p] = p
    /\ idx \in 1..Len(durableLog[p])
    /\ LET rec == durableLog[p][idx]
       IN
        /\ rec \notin committed
        /\ \A j \in 1..(idx - 1) : durableLog[p][j] \in committed
        /\ \A m \in (appliedInSync[p] \union appliedExpanding[p]) : LogContains(durableLog[m], rec)
        /\ committed' = committed \union {rec}
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   faultBudget>>

-----------------------------------------------------------------------------
\* Fault actions (Crash split from RegisterNode; allowed during ModeRecovering)

\* Step 1 of crash: process dies and restarts locally with localBoot+1.
\* Allowed at any point including during recovering[n] (WAL-first truncation
\* guarantees crash safety!). Volatile state (serving, promoting, recovering,
\* plannedTransfer, transferTarget, lease, openNotBefore, volatile nodeTerm,
\* appliedInSync, appliedExpanding) is lost, while durableLog survives on NVMe.
\* Table.Nodes[n].BootID (nodeBoot) and controller's stale reportedTerm/LSN/Boot
\* have NOT updated yet.
Crash(n) ==
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = {}]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ recovering' = [recovering EXCEPT ![n] = FALSE]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![n] = "none"]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, durableLog, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, committed,
                   faultBudget>>

\* Step 2 of crash recovery: CmdRegisterNode commits in Raft, updating
\* Table.Nodes[n].BootID to localBoot[n] and refreshing the node's report.
RegisterNode(n) ==
    /\ localBoot[n] > nodeBoot[n]
    /\ ~partitioned[n]
    /\ nodeBoot' = [nodeBoot EXCEPT ![n] = localBoot[n]]
    /\ reportedTerm' = [reportedTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ reportedLSN' = [reportedLSN EXCEPT ![n] = LastLSN(durableLog[n])]
    /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, now, localBoot, nodeTerm, nodePrimary,
                   appliedInSync, appliedExpanding, durableLog, serving,
                   promoting, recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, committed,
                   faultBudget>>

TogglePartition(n) ==
    /\ partitioned' = [partitioned EXCEPT ![n] = ~@]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore,
                   reportedTerm, reportedLSN, reportedBoot, committed,
                   faultBudget>>

-----------------------------------------------------------------------------
\* Control-plane Raft Table.Apply transitions

\* Primary-proposed CmdShrinkInSync (no controller Pass 2 bypass!).
\* Permitted while serving OR promoting with a valid lease for current term.
ShrinkInSync(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ appliedInSync[p] = inSync
    /\ appliedExpanding[p] = expanding
    /\ (serving[p] \/ promoting[p])
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ ~partitioned[p]
    /\ f \in inSync \ {p}
    /\ Cardinality(inSync) > 1
    /\ inSync' = inSync \ {f}
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot, expanding,
                   expandingBoot, preBarrierInSync, waitLeaseBeforeOpen,
                   nodeBoot, now, localBoot, nodeTerm, nodePrimary,
                   appliedInSync, appliedExpanding, durableLog, serving,
                   promoting, recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Two-phase Raft Table ISR expansion (Table.applyBeginExpand /
\* Table.applyExpandInSync / Table.applyAbortExpand):
\*   1. BeginExpand(p, f): primary-proposed once f caught up to primary's log;
\*      adds f to Table expanding, binds expandingBoot'[f] = nodeBoot[f]
\*      (Table-only CandidateBootID, NO omniscient localBoot[f]!), and bumps
\*      epoch. Delivered asynchronously to p via DeliverTable/SendReport.
\*   2. CommitExpandInSync(p, f): requires f \in expanding (Table) AND
\*      f \in appliedExpanding[p] (Replicator.tableExpanding) AND
\*      expandingBoot[f] = nodeBoot[f] (Table-only CandidateBootID check) AND
\*      durableLog[f] = durableLog[p] (ackedLSN >= headLSN). Atomically moves f
\*      from expanding to inSync and bumps epoch.
\*   3. AbortExpand(p, f): primary-proposed removal of f from expanding, bumping
\*      epoch.
BeginExpand(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ appliedInSync[p] = inSync
    /\ appliedExpanding[p] = expanding
    /\ minCommittedTerm = term
    /\ serving[p]
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ ~partitioned[p]
    /\ f \in Nodes \ (inSync \union expanding)
    /\ durableLog[f] = durableLog[p]
    /\ expanding' = expanding \union {f}
    /\ expandingBoot' = [expandingBoot EXCEPT ![f] = nodeBoot[f]]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync,
                   appliedExpanding, durableLog, serving, promoting,
                   recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

CommitExpandInSync(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ minCommittedTerm = term
    /\ f \in expanding
    /\ f \in appliedExpanding[p]
    /\ f \in Nodes \ inSync
    /\ expandingBoot[f] = nodeBoot[f]
    /\ durableLog[f] = durableLog[p]
    /\ inSync' = inSync \union {f}
    /\ expanding' = expanding \ {f}
    /\ expandingBoot' = [expandingBoot EXCEPT ![f] = 0]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync,
                   appliedExpanding, durableLog, serving, promoting,
                   recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

AbortExpand(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ f \in expanding
    /\ expanding' = expanding \ {f}
    /\ expandingBoot' = [expandingBoot EXCEPT ![f] = 0]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync,
                   appliedExpanding, durableLog, serving, promoting,
                   recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* PacificA candidate eligibility and ranking matching Controller.selectElectCandidate
\* and BetterElectCandidate (controller.go:674-865). Excludes ModeRecovering
\* replicas from both election passes and post-election NewInSync!
Pass1Eligible(n) ==
    /\ n \in inSync \ {primary}
    /\ ~partitioned[n]
    /\ ~recovering[n]
    /\ ReportBootMatches(n)
    /\ reportedTerm[n] >= minCommittedTerm

Pass2Eligible(n) ==
    /\ ~partitioned[n]
    /\ ~recovering[n]
    /\ ReportBootMatches(n)
    /\ reportedTerm[n] >= minCommittedTerm
    /\ LET preBarrier == (minCommittedTerm < term) /\ (n \in preBarrierInSync)
       IN (n \in inSync) \/ preBarrier

ElectEligible(n) ==
    IF \E x \in Nodes : Pass1Eligible(x)
    THEN Pass1Eligible(n)
    ELSE Pass2Eligible(n)

BetterCandidate(a, b) ==
    \/ (reportedTerm[a] > reportedTerm[b])
    \/ (reportedTerm[a] = reportedTerm[b] /\ reportedLSN[a] > reportedLSN[b])
    \/ (reportedTerm[a] = reportedTerm[b] /\ reportedLSN[a] = reportedLSN[b] /\ (a \in inSync) /\ (b \notin inSync))

\* Valid post-election NewInSync set: supports BOTH shrinking ({c}) and
\* non-shrinking RF=3 elections keeping live un-rebooted non-recovering prior ISR peers.
ValidNewISR(c, newISR) ==
    /\ c \in newISR
    /\ IF c \notin inSync THEN
           newISR = {c}
       ELSE
           /\ newISR \subseteq inSync
           /\ \A m \in newISR \ {c} :
                  /\ m # primary
                  /\ ~partitioned[m]
                  /\ ~recovering[m]
                  /\ ReportBootMatches(m)

\* Unplanned CmdElectPrimary: NO omniscient ~leaseHeld[primary] or
\* ~serving[primary] guard! Sets WaitLeaseBeforeOpen = TRUE, clears
\* expanding' = {}, and does NOT touch any node's local state directly
\* (asynchronous delivery via DeliverTable / SendReport).
ElectPrimary(c, newISR) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ (partitioned[primary] \/ (nodeBoot[primary] # primaryBoot) \/ (~serving[primary] /\ ~promoting[primary]))
    /\ ElectEligible(c)
    /\ ~\E other \in Nodes : ElectEligible(other) /\ BetterCandidate(other, c)
    /\ ValidNewISR(c, newISR)
    /\ preBarrierInSync' =
           IF (minCommittedTerm = term) \/ (preBarrierInSync = {})
           THEN inSync
           ELSE preBarrierInSync
    /\ primary' = c
    /\ primaryBoot' = nodeBoot[c]
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ inSync' = newISR
    /\ expanding' = {}
    /\ expandingBoot' = [n \in Nodes |-> 0]
    /\ waitLeaseBeforeOpen' = TRUE
    /\ UNCHANGED <<minCommittedTerm, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   committed, faultBudget>>

\* CmdConfirmTermBarrier + open primary (Replica.completePromotion):
\* Requires local lease-drain wait (now >= openNotBefore[p]), valid lease for
\* current term (now < localLeaseExpiry[p]), and RecTermBarrier(term) durable
\* on EVERY member of inSync. Advances minCommittedTerm = term, clears
\* preBarrierInSync and waitLeaseBeforeOpen, commits up to barrier, and opens!
ConfirmTermBarrier(p) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ promoting[p]
    /\ ~serving[p]
    /\ ~recovering[p]
    /\ ~partitioned[p]
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ appliedInSync[p] = inSync
    /\ minCommittedTerm < term
    /\ now >= openNotBefore[p]
    /\ now < localLeaseExpiry[p]
    /\ HasTermBarrier(durableLog[p], term)
    /\ LET barrierRec == TermBarrierRec(durableLog[p], term)
       IN
        /\ \A m \in inSync : LogContains(durableLog[m], barrierRec)
        /\ committed' = committed \union LogRecSet(durableLog[p])
    /\ minCommittedTerm' = term
    /\ preBarrierInSync' = {}
    /\ waitLeaseBeforeOpen' = FALSE
    /\ epoch' = epoch + 1
    /\ promoting' = [promoting EXCEPT ![p] = FALSE]
    /\ serving' = [serving EXCEPT ![p] = TRUE]
    /\ openNotBefore' = [openNotBefore EXCEPT ![p] = 0]
    /\ UNCHANGED <<term, primary, primaryBoot, inSync, expanding, expandingBoot,
                   nodeBoot, now, localBoot, nodeTerm, nodePrimary,
                   appliedInSync, appliedExpanding, durableLog, recovering,
                   plannedTransfer, transferTarget, localLeaseExpiry,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   faultBudget>>

\* Primary-owned zero-RF-dip planned transfer (Replica.ExecuteTransferPrimary ->
\* Table.applyTransferPrimary / Replica.handleTransferRejected):
\*   1. PrepareTransfer(from, to): runs inside from's event loop, rejecting any
\*      2nd concurrent transfer (~plannedTransfer[from] /\ transferTarget[from]="none").
\*      Flushes target to current log, atomically self-fences (plannedTransfer'=TRUE,
\*      transferTarget'=to, serving'=FALSE, localLeaseExpiry'=0, ModeFollower).
\*   2. CommitTransferPrimary(from, to): strict Table-only guards matching
\*      Table.applyTransferPrimary (NO omniscient ~partitioned[to] or
\*      localBoot[to]=nodeBoot[to]!). Clears expanding' = {}.
\*   3. AbortTransfer(from): unwinds a deterministically rejected transfer ONLY
\*      when from = primary /\ nodeTerm[from] = term, keeping localLeaseExpiry=0
\*      and serving=FALSE so from can ONLY reopen via a subsequent SendReport(from).
PrepareTransfer(from, to) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(from)
    /\ serving[from]
    /\ ~recovering[from]
    /\ now < localLeaseExpiry[from]
    /\ nodeTerm[from] = term
    /\ nodePrimary[from] = from
    /\ appliedInSync[from] = inSync
    /\ appliedExpanding[from] = expanding
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ ~partitioned[from]
    /\ ~recovering[to]
    /\ durableLog[to] = durableLog[from]
    /\ ~plannedTransfer[from]
    /\ transferTarget[from] = "none"
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = TRUE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = to]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![from] = {}]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ promoting' = [promoting EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   durableLog, recovering, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

CommitTransferPrimary(from, to) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ plannedTransfer[from]
    /\ transferTarget[from] = to
    /\ from = primary
    /\ nodeBoot[from] = primaryBoot
    /\ localBoot[from] = primaryBoot
    /\ nodeTerm[from] = term
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ preBarrierInSync' =
           IF (minCommittedTerm = term) \/ (preBarrierInSync = {})
           THEN inSync
           ELSE preBarrierInSync
    /\ primary' = to
    /\ primaryBoot' = nodeBoot[to]
    /\ waitLeaseBeforeOpen' = FALSE
    /\ expanding' = {}
    /\ expandingBoot' = [n \in Nodes |-> 0]
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<minCommittedTerm, inSync, nodeBoot, now, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, appliedExpanding,
                   durableLog, serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, committed,
                   faultBudget>>

AbortTransfer(from) ==
    /\ plannedTransfer[from]
    /\ from = primary
    /\ nodeBoot[from] = primaryBoot
    /\ localBoot[from] = primaryBoot
    /\ nodeTerm[from] = term
    /\ ~partitioned[from]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = "none"]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

-----------------------------------------------------------------------------
\* Safety specification

Next ==
    \/ Tick
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : StartRecoverTruncate(p, f)
    \/ \E f \in Nodes : FinishRecover(f)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitRecord(p, idx)
    \/ \E n \in Nodes : Crash(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : TogglePartition(n)
    \/ \E p, f \in Nodes : ShrinkInSync(p, f)
    \/ \E p, f \in Nodes : BeginExpand(p, f)
    \/ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ \E p, f \in Nodes : AbortExpand(p, f)
    \/ \E c \in Nodes, newISR \in SUBSET Nodes : ElectPrimary(c, newISR)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ \E from, to \in Nodes : PrepareTransfer(from, to)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : AbortTransfer(from)

Spec == Init /\ [][Next]_vars

StateConstraint ==
    /\ epoch <= MaxEpoch
    /\ Cardinality({n \in Nodes : partitioned[n]}) <= 1
    /\ Cardinality({n \in Nodes : localBoot[n] > 1}) <= 1
    /\ (epoch - 1) + now + Cardinality({n \in Nodes : localBoot[n] > 1}) <= 3
    /\ (epoch - 1) + now + Cardinality({n \in Nodes : localBoot[n] > 1})
       + Cardinality({r \in UNION {LogRecSet(durableLog[n]) : n \in Nodes} : ~r.isBarrier}) <= 4

-----------------------------------------------------------------------------
\* Liveness specification (finite faults + weak fairness on protocol recovery)

\* Finite-budget fault actions (no fairness; eventually stop).
CausePartition(n) ==
    /\ faultBudget > 0
    /\ ~partitioned[n]
    /\ partitioned' = [partitioned EXCEPT ![n] = TRUE]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore,
                   reportedTerm, reportedLSN, reportedBoot, committed>>

BudgetedCrash(n) ==
    /\ faultBudget > 0
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = {}]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ recovering' = [recovering EXCEPT ![n] = FALSE]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![n] = "none"]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, durableLog, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, committed>>

BudgetedPrepareTransfer(from, to) ==
    /\ faultBudget > 0
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(from)
    /\ serving[from]
    /\ ~recovering[from]
    /\ now < localLeaseExpiry[from]
    /\ nodeTerm[from] = term
    /\ nodePrimary[from] = from
    /\ appliedInSync[from] = inSync
    /\ appliedExpanding[from] = expanding
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ ~partitioned[from]
    /\ ~recovering[to]
    /\ durableLog[to] = durableLog[from]
    /\ ~plannedTransfer[from]
    /\ transferTarget[from] = "none"
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = TRUE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = to]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![from] = {}]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ promoting' = [promoting EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   durableLog, recovering, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed>>

\* Finite-budget BeginExpand so repeated expand/abort cycles cannot exhaust
\* MaxEpoch before recovery completes.
BudgetedBeginExpand(p, f) ==
    /\ faultBudget > 0
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ appliedInSync[p] = inSync
    /\ appliedExpanding[p] = expanding
    /\ minCommittedTerm = term
    /\ serving[p]
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ ~partitioned[p]
    /\ f \in Nodes \ (inSync \union expanding)
    /\ durableLog[f] = durableLog[p]
    /\ expanding' = expanding \union {f}
    /\ expandingBoot' = [expandingBoot EXCEPT ![f] = nodeBoot[f]]
    /\ epoch' = epoch + 1
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync,
                   appliedExpanding, durableLog, serving, promoting,
                   recovering, plannedTransfer, transferTarget,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed>>

\* Spontaneous clock tick that may expire leases while faults are still active.
BudgetedTick ==
    /\ faultBudget > 0
    /\ now < MaxTime
    /\ LET nextNow == now + 1
       IN
        /\ now' = nextNow
        /\ serving' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN FALSE ELSE serving[n]]
        /\ localLeaseExpiry' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN 0 ELSE localLeaseExpiry[n]]
        /\ openNotBefore' = [n \in Nodes |-> IF nextNow >= openNotBefore[n] THEN 0 ELSE openNotBefore[n]]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   promoting, recovering, plannedTransfer, transferTarget,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   committed>>

\* Fair protocol recovery actions.
HealPartition(n) ==
    /\ partitioned[n]
    /\ partitioned' = [partitioned EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   serving, promoting, recovering, plannedTransfer,
                   transferTarget, localLeaseExpiry, openNotBefore,
                   reportedTerm, reportedLSN, reportedBoot, committed,
                   faultBudget>>

\* Clock advance strictly needed to satisfy an active WaitLeaseBeforeOpen wait.
WaitLeaseTick ==
    /\ now < MaxTime
    /\ \E n \in Nodes : promoting[n] /\ now < openNotBefore[n]
    /\ LET nextNow == now + 1
       IN
        /\ now' = nextNow
        /\ serving' = [m \in Nodes |-> IF nextNow >= localLeaseExpiry[m] THEN FALSE ELSE serving[m]]
        /\ localLeaseExpiry' = [m \in Nodes |-> IF nextNow >= localLeaseExpiry[m] THEN 0 ELSE localLeaseExpiry[m]]
        /\ openNotBefore' = [m \in Nodes |-> IF nextNow >= openNotBefore[m] THEN 0 ELSE openNotBefore[m]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, expandingBoot, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, localBoot, nodeTerm,
                   nodePrimary, appliedInSync, appliedExpanding, durableLog,
                   promoting, recovering, plannedTransfer, transferTarget,
                   partitioned, reportedTerm, reportedLSN, reportedBoot,
                   committed, faultBudget>>

\* Controller failover only when current primary is genuinely partitioned or
\* registered a new boot ID (matching controller.go:560-579 without omniscience).
LivenessElectPrimary(c, newISR) ==
    /\ (partitioned[primary] \/ (nodeBoot[primary] # primaryBoot))
    /\ ElectPrimary(c, newISR)

\* Primary shrinks a partitioned follower blocking barrier or writes.
LivenessShrinkDeadPeer(p, f) ==
    /\ partitioned[f]
    /\ ShrinkInSync(p, f)

\* Primary aborts an expanding peer whose boot ID changed or is partitioned.
LivenessAbortDeadExpand(p, f) ==
    /\ (partitioned[f] \/ expandingBoot[f] # nodeBoot[f])
    /\ AbortExpand(p, f)

LivenessNext ==
    \* Finite disruptive/fault actions (no fairness)
    \/ \E n \in Nodes : CausePartition(n)
    \/ \E n \in Nodes : BudgetedCrash(n)
    \/ \E from, to \in Nodes : BudgetedPrepareTransfer(from, to)
    \/ \E p, f \in Nodes : BudgetedBeginExpand(p, f)
    \/ BudgetedTick
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitRecord(p, idx)
    \* Fair protocol recovery actions
    \/ \E n \in Nodes : HealPartition(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E c \in Nodes, newISR \in SUBSET Nodes : LivenessElectPrimary(c, newISR)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : AbortTransfer(from)
    \/ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ \E p, f \in Nodes : LivenessAbortDeadExpand(p, f)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : StartRecoverTruncate(p, f)
    \/ \E f \in Nodes : FinishRecover(f)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p, f \in Nodes : LivenessShrinkDeadPeer(p, f)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ WaitLeaseTick

LivenessFairness ==
    /\ \A n \in Nodes : WF_vars(HealPartition(n))
    /\ \A n \in Nodes : WF_vars(RegisterNode(n))
    /\ \A n \in Nodes : WF_vars(DeliverTable(n))
    /\ \A n \in Nodes : WF_vars(SendReport(n))
    /\ WF_vars(\E c \in Nodes, newISR \in SUBSET Nodes : LivenessElectPrimary(c, newISR))
    /\ WF_vars(\E from, to \in Nodes : CommitTransferPrimary(from, to))
    /\ \A from \in Nodes : WF_vars(AbortTransfer(from))
    /\ \A p, f \in Nodes : WF_vars(CommitExpandInSync(p, f))
    /\ \A p, f \in Nodes : WF_vars(LivenessAbortDeadExpand(p, f))
    /\ \A p \in Nodes : WF_vars(PromoteAppendBarrier(p))
    /\ \A p, f \in Nodes : WF_vars(StartRecoverTruncate(p, f))
    /\ \A f \in Nodes : WF_vars(FinishRecover(f))
    /\ \A p, f \in Nodes : WF_vars(ReplicateRecord(p, f))
    /\ \A p, f \in Nodes : WF_vars(LivenessShrinkDeadPeer(p, f))
    /\ \A p \in Nodes : WF_vars(ConfirmTermBarrier(p))
    /\ WF_vars(WaitLeaseTick)

LivenessSpec == LivenessInit /\ [][LivenessNext]_vars /\ LivenessFairness

-----------------------------------------------------------------------------
\* Safety invariants (ZERO exceptions)

AtMostOneServingPrimary ==
    \A a, b \in Nodes : (serving[a] /\ serving[b]) => (a = b)

ServingPrimaryMatchesTable ==
    \A n \in Nodes :
        serving[n] =>
            /\ now < localLeaseExpiry[n]
            /\ nodePrimary[n] = n
            /\ ~promoting[n]
            /\ ~recovering[n]
            /\ ~plannedTransfer[n]
            /\ nodeTerm[n] <= term
            /\ (nodeTerm[n] = term =>
                    /\ n = primary
                    /\ localBoot[n] = primaryBoot
                    /\ nodeBoot[n] = primaryBoot
                    /\ minCommittedTerm = term)
            /\ (minCommittedTerm = term =>
                    /\ n = primary
                    /\ nodeTerm[n] = term
                    /\ localBoot[n] = primaryBoot
                    /\ nodeBoot[n] = primaryBoot)
            /\ ((n # primary \/ nodeTerm[n] < term) =>
                    /\ minCommittedTerm < term
                    /\ waitLeaseBeforeOpen
                    /\ (n # primary => ~serving[primary]))

LogMatching ==
    \A a, b \in Nodes :
        \A i \in 1..Len(durableLog[a]), j \in 1..Len(durableLog[b]) :
            (durableLog[a][i].term = durableLog[b][j].term /\
             durableLog[a][i].lsn  = durableLog[b][j].lsn) =>
                /\ i = j
                /\ \A k \in 1..i : durableLog[a][k] = durableLog[b][k]

LeaderCompleteness ==
    \A rec \in committed : LogContains(durableLog[primary], rec)

NoCommittedRecordLost ==
    \A n \in Nodes :
        serving[n] =>
            \A rec \in committed : LogContains(durableLog[n], rec)

TableStructuralInvariants ==
    /\ epoch >= 1
    /\ term >= 1
    /\ inSync # {}
    /\ inSync \subseteq Nodes
    /\ primary \in inSync
    /\ expanding \subseteq Nodes
    /\ (expanding \cap inSync) = {}
    /\ \A n \in Nodes : (n \in expanding) => (expandingBoot[n] \in 1..MaxBoot)
    /\ \A n \in Nodes : (n \notin expanding) => (expandingBoot[n] = 0)
    /\ (minCommittedTerm < term) => (expanding = {})
    /\ minCommittedTerm <= term
    /\ (minCommittedTerm = term) => (preBarrierInSync = {} /\ ~waitLeaseBeforeOpen)
    /\ \A n \in Nodes : nodeBoot[n] <= localBoot[n]
    /\ \A n \in Nodes : plannedTransfer[n] => (~serving[n] /\ ~promoting[n] /\ localLeaseExpiry[n] = 0 /\ transferTarget[n] \in Nodes \ {n})
    /\ \A n \in Nodes : (~plannedTransfer[n]) => (transferTarget[n] = "none")
    /\ \A n \in Nodes : recovering[n] => (~serving[n] /\ ~promoting[n] /\ localLeaseExpiry[n] = 0)
    /\ \A n \in Nodes : appliedExpanding[n] \subseteq Nodes

-----------------------------------------------------------------------------
\* Liveness properties

EventuallyServing ==
    <>(\E n \in Nodes : serving[n])

AlwaysRecoversToServing ==
    (\A n \in Nodes : ~serving[n]) ~> (\E n \in Nodes : serving[n])

=============================================================================
