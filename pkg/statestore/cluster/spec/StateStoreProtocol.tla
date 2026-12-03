--------------------------- MODULE StateStoreProtocol ---------------------------
(*
 * Full PacificA TLA+ specification of the Inngest State Store durable-only
 * replication, lease, and membership protocol.
 *
 * Fidelity guarantees (1:1 with table.go, controller.go, replica.go, lease.go,
 * node.go, follower.go):
 *   1. Per-node asynchronous table views (nodeTerm, nodePrimary, appliedInSync)
 *      updated via DeliverTable(n) or SendReport(n) replies, so a stale
 *      primary may attempt ClientWrite, ReplicateRecord, or CommitRecord
 *      before observing a newer routing table.
 *   2. Explicit discrete monotonic clock (now \in 0..MaxTime, LeaseTTL, Tick)
 *      and table-gated coordinator lease renewal (SendReport). ElectPrimary
 *      has NO omniscient ~leaseHeld[primary] guard: AtMostOneServingPrimary
 *      is proven strictly from table-gated renewal + WaitLeaseBeforeOpen
 *      (openNotBefore[c] = now + LeaseTTL) + split planned transfer
 *      (PrepareTransfer -> CommitTransferPrimary / AbortTransfer) with
 *      same-term plannedTransfer fencing across DeliverTable and SendReport.
 *   3. Explicit RecTermBarrier (PromoteAppendBarrier + ConfirmTermBarrier),
 *      non-shrinking RF=3 ElectPrimary(c, newISR) keeping live followers,
 *      uncommitted writes on partitioned primaries, in-band follower suffix
 *      truncation (TruncateFollowerSuffix), contiguous CommitLevelAll across
 *      appliedInSync[p] \union expandHold[p], strictly primary-proposed
 *      ShrinkInSync and split ProposeExpand/CommitExpandInSync/AbortExpandInSync
 *      with commit-hold tracking (expandHold), and split Crash(n)/RegisterNode(n)
 *      exposing the pre-registration stale-report window.
 *   4. Strong safety invariants hold UNCONDITIONALLY with zero exceptions:
 *      AtMostOneServingPrimary, ServingPrimaryMatchesTable, LogMatching,
 *      LeaderCompleteness, NoCommittedRecordLost, TableStructuralInvariants.
 *   5. Companion liveness specification (LivenessSpec) with weak fairness
 *      under finite faults verifying EventuallyServing and
 *      AlwaysRecoversToServing.
 *
 * Run Safety with TLC:
 *   java -XX:+UseParallelGC -cp tla2tools.jar tlc2.TLC -workers auto \
 *     -deadlock -config StateStoreProtocol_DurableAcks.cfg StateStoreProtocol.tla
 *
 * Run Liveness with TLC:
 *   java -XX:+UseParallelGC -cp tla2tools.jar tlc2.TLC -workers auto \
 *     -deadlock -config StateStoreProtocol_Liveness.cfg StateStoreProtocol.tla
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
    durableLog,       \* [Nodes -> Seq([term: Nat, lsn: Nat, isBarrier: BOOLEAN])]
    serving,          \* [Nodes -> BOOLEAN] (ModePrimary && open && lease valid)
    promoting,        \* [Nodes -> BOOLEAN] (ModeInit && actively promoting for nodeTerm[n])
    plannedTransfer,  \* [Nodes -> BOOLEAN] (Replica.plannedTransfer: self-fenced for same-term transfer)
    expandHold,       \* [Nodes -> SUBSET Nodes] (Replicator expandProposed commit-hold peers)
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
    preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now, localBoot,
    nodeTerm, nodePrimary, appliedInSync, durableLog, serving, promoting,
    plannedTransfer, expandHold, localLeaseExpiry, openNotBefore, partitioned,
    reportedTerm, reportedLSN, reportedBoot, committed, faultBudget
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

\* Primary boot currency against the authoritative Raft table.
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
\* Initial state (symmetric across Nodes for Safety; matches CmdInit in
\* table.go: Term=1, MinCommittedTerm=0, empty durable logs, initial primary
\* entering promotion with WaitLeaseBeforeOpen=FALSE and an initial lease).

InitBarrier == [term |-> 1, lsn |-> 1, isBarrier |-> TRUE]

\* Post-bootstrap steady-state initial predicate (symmetric across Nodes for
\* Safety with SYMMETRY NodeSymmetry): Term=1 barrier already confirmed across
\* all RF=3 replicas so every safety epoch exercises writes, failovers,
\* transfers, shrink/expand, crashes, partitions, and suffix truncations.
InitWithPrimary(p0) ==
    /\ epoch = 1
    /\ term = 1
    /\ minCommittedTerm = 1
    /\ primary = p0
    /\ primaryBoot = 1
    /\ inSync = Nodes
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ durableLog = [n \in Nodes |-> <<InitBarrier>>]
    /\ serving = [n \in Nodes |-> n = p0]
    /\ promoting = [n \in Nodes |-> FALSE]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ expandHold = [n \in Nodes |-> {}]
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
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ durableLog = [n \in Nodes |-> <<>>]
    /\ serving = [n \in Nodes |-> FALSE]
    /\ promoting = [n \in Nodes |-> n = p0]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ expandHold = [n \in Nodes |-> {}]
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
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog, promoting,
                   plannedTransfer, expandHold, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

-----------------------------------------------------------------------------
\* Asynchronous table delivery & table-gated heartbeat renewal

\* Node n asynchronously observes the current authoritative Raft table
\* (Replica.ApplyTable). On term transition to primary, records openNotBefore
\* if waitLeaseBeforeOpen is set and clears any old-term lease.
\* Preserves same-term plannedTransfer fencing across unrelated epoch bumps
\* (H1 fix), and drops expandHold[n] members only once they enter appliedInSync[n].
DeliverTable(n) ==
    /\ ~partitioned[n]
    /\ LET isAuthPrimary == (n = primary /\ localBoot[n] = primaryBoot)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer
           enteringNewPromotion == effectivePrimary /\ minCommittedTerm < term /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
           targetPrimaryView == IF effectivePrimary THEN n ELSE "none"
           targetAppliedISR == IF effectivePrimary THEN inSync ELSE {}
           targetPlannedTransfer == fencedTransfer
           targetExpandHold == IF effectivePrimary /\ ~enteringNewPromotion THEN expandHold[n] \ targetAppliedISR ELSE {}
           needsUpdate ==
               \/ nodeTerm[n] # term
               \/ nodePrimary[n] # targetPrimaryView
               \/ appliedInSync[n] # targetAppliedISR
               \/ plannedTransfer[n] # targetPlannedTransfer
               \/ expandHold[n] # targetExpandHold
               \/ (~effectivePrimary /\ (serving[n] \/ promoting[n] \/ localLeaseExpiry[n] > 0 \/ openNotBefore[n] > 0))
       IN
        /\ needsUpdate
        /\ nodeTerm' = [nodeTerm EXCEPT ![n] = term]
        /\ nodePrimary' = [nodePrimary EXCEPT ![n] = targetPrimaryView]
        /\ appliedInSync' = [appliedInSync EXCEPT ![n] = targetAppliedISR]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = targetPlannedTransfer]
        /\ expandHold' = [expandHold EXCEPT ![n] = targetExpandHold]
        /\ IF enteringNewPromotion THEN
               /\ serving' = [serving EXCEPT ![n] = FALSE]
               /\ promoting' = [promoting EXCEPT ![n] = TRUE]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![n] = IF waitLeaseBeforeOpen THEN now + LeaseTTL ELSE 0]
           ELSE IF effectivePrimary THEN
               /\ UNCHANGED <<serving, promoting, localLeaseExpiry, openNotBefore>>
           ELSE
               \* Follower, deposed/rebooted primary, or fenced planned transfer:
               \* immediately close & revoke.
               /\ serving' = [serving EXCEPT ![n] = FALSE]
               /\ promoting' = [promoting EXCEPT ![n] = FALSE]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, durableLog, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Table-gated heartbeat report to coordinator (CoordinatorLeaseBook.RecordReport
\* + Node.reportOnce):
\*   - Records (LastTerm, DurableLSN, BootID) when localBoot[n] = nodeBoot[n].
\*   - Grants localLeaseExpiry'[n] = now + LeaseTTL ONLY if n is authoritative
\*     un-rebooted primary in Raft Table AND NOT fenced by same-term plannedTransfer.
\*   - Otherwise immediately revokes localLeaseExpiry'[n] = 0, closes serving[n],
\*     and delivers the latest table (RevokeIfDeposedBy).
\*   - Re-opens an already-confirmed primary whose lease temporarily expired
\*     without failover (or after AbortTransfer cleared plannedTransfer).
SendReport(n) ==
    /\ ~partitioned[n]
    /\ localBoot[n] = nodeBoot[n]
    /\ LET isAuthPrimary == IsPrimaryBootCurrent(n)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer
           enteringNewPromotion == effectivePrimary /\ minCommittedTerm < term /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
           canReopen == effectivePrimary /\ ~enteringNewPromotion /\ ~promoting[n] /\ minCommittedTerm = term
           targetPrimaryView == IF effectivePrimary THEN n ELSE "none"
           targetAppliedISR == IF effectivePrimary THEN inSync ELSE {}
           targetPlannedTransfer == fencedTransfer
           targetExpandHold == IF effectivePrimary /\ ~enteringNewPromotion THEN expandHold[n] \ targetAppliedISR ELSE {}
           curTerm == LastTerm(durableLog[n])
           curLSN  == LastLSN(durableLog[n])
           reportChanged == (reportedTerm[n] # curTerm) \/ (reportedLSN[n] # curLSN) \/ (reportedBoot[n] # localBoot[n])
           leaseNeedsUpdate ==
               IF effectivePrimary
               THEN (localLeaseExpiry[n] < now + LeaseTTL) \/ enteringNewPromotion \/ (nodeTerm[n] # term) \/ (nodePrimary[n] # targetPrimaryView) \/ (appliedInSync[n] # targetAppliedISR) \/ (plannedTransfer[n] # targetPlannedTransfer) \/ (expandHold[n] # targetExpandHold) \/ (canReopen /\ ~serving[n])
               ELSE (localLeaseExpiry[n] > 0) \/ serving[n] \/ promoting[n] \/ (nodeTerm[n] # term) \/ (nodePrimary[n] # targetPrimaryView) \/ (appliedInSync[n] # targetAppliedISR) \/ (plannedTransfer[n] # targetPlannedTransfer) \/ (expandHold[n] # targetExpandHold)
       IN
        /\ (reportChanged \/ leaseNeedsUpdate)
        /\ reportedTerm' = [reportedTerm EXCEPT ![n] = curTerm]
        /\ reportedLSN' = [reportedLSN EXCEPT ![n] = curLSN]
        /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
        /\ nodeTerm' = [nodeTerm EXCEPT ![n] = term]
        /\ nodePrimary' = [nodePrimary EXCEPT ![n] = targetPrimaryView]
        /\ appliedInSync' = [appliedInSync EXCEPT ![n] = targetAppliedISR]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = targetPlannedTransfer]
        /\ expandHold' = [expandHold EXCEPT ![n] = targetExpandHold]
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
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, durableLog, partitioned, committed, faultBudget>>

-----------------------------------------------------------------------------
\* Data-plane & promotion WAL actions

\* ClientWrite(p): allowed whenever p believes it is serving with an unexpired
\* monotonic lease, EVEN IF p is partitioned or stale in Raft Table!
ClientWrite(p) ==
    /\ serving[p]
    /\ now < localLeaseExpiry[p]
    /\ nodePrimary[p] = p
    /\ DataRecordCount(durableLog[p]) < MaxLSN
    /\ LET nextRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> FALSE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, nextRec)]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, serving,
                   promoting, plannedTransfer, expandHold, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* Newly promoted primary durably appends RecTermBarrier(nodeTerm[p]) once per term
\* (Replica.setupPromotionReplicator: if walPrevTerm < shard.Term).
PromoteAppendBarrier(p) ==
    /\ promoting[p]
    /\ ~serving[p]
    /\ nodePrimary[p] = p
    /\ LastTerm(durableLog[p]) < nodeTerm[p]
    /\ LET barrierRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> TRUE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, barrierRec)]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, serving,
                   promoting, plannedTransfer, expandHold, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* In-band follower suffix truncation: if follower f holds a conflicting
\* uncommitted suffix relative to higher/current-term primary p, truncate
\* durableLog[f] back to the highest matching prefix (anchorIdx) and depose f
\* if it was a stale primary/promoting replica.
TruncateFollowerSuffix(p, f) ==
    /\ (serving[p] /\ now < localLeaseExpiry[p]) \/ promoting[p]
    /\ nodePrimary[p] = p
    /\ f \in Nodes \ {p}
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ (nodeTerm[p] = nodeTerm[f]) => (~serving[f] /\ ~promoting[f])
    /\ LET anchorIdx == MatchingPrefixLen(durableLog[p], durableLog[f])
       IN
        /\ anchorIdx < Len(durableLog[f])
        /\ durableLog' = [durableLog EXCEPT ![f] = SubSeq(@, 1, anchorIdx)]
        /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
        /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
        /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
        /\ serving' = [serving EXCEPT ![f] = FALSE]
        /\ promoting' = [promoting EXCEPT ![f] = FALSE]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN FALSE ELSE @]
        /\ expandHold' = [expandHold EXCEPT ![f] = {}]
        /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
        /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* Durable follower replication: appends the next contiguous record from p to f
\* when durableLog[f] is a strict prefix of durableLog[p] and f's term allows it
\* (Follower.HandleBatch: batch.Term >= f.term && batch.Term >= f.lastTerm).
\* A higher-term batch also deposes f if f still believed it was primary.
ReplicateRecord(p, f) ==
    /\ (serving[p] /\ now < localLeaseExpiry[p]) \/ promoting[p]
    /\ nodePrimary[p] = p
    /\ f \in Nodes \ {p}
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
               /\ serving' = [serving EXCEPT ![f] = FALSE]
               /\ promoting' = [promoting EXCEPT ![f] = FALSE]
               /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = FALSE]
               /\ expandHold' = [expandHold EXCEPT ![f] = {}]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
           ELSE
               /\ UNCHANGED <<appliedInSync, serving, promoting, plannedTransfer, expandHold, localLeaseExpiry, openNotBefore>>
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* Contiguous prefix CommitLevelAll across primary's local appliedInSync[p]
\* union expandHold[p] (C4/R3-5 commit hold: never commit ahead of a follower
\* whose CmdExpandInSync is in flight until it enters appliedInSync[p] or is
\* confirmed absent on a definitive rejection).
CommitRecord(p, idx) ==
    /\ serving[p]
    /\ now < localLeaseExpiry[p]
    /\ nodePrimary[p] = p
    /\ idx \in 1..Len(durableLog[p])
    /\ LET rec == durableLog[p][idx]
       IN
        /\ rec \notin committed
        /\ \A j \in 1..(idx - 1) : durableLog[p][j] \in committed
        /\ \A m \in (appliedInSync[p] \union expandHold[p]) : LogContains(durableLog[m], rec)
        /\ committed' = committed \union {rec}
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, faultBudget>>

-----------------------------------------------------------------------------
\* Fault actions (Crash split from RegisterNode)

\* Step 1 of crash: process dies and restarts locally with localBoot+1.
\* Volatile state (serving, promoting, plannedTransfer, expandHold, lease,
\* openNotBefore, volatile nodeTerm, appliedInSync) is lost, while durableLog
\* survives on NVMe. Table.Nodes[n].BootID (nodeBoot) and controller's stale
\* reportedTerm/LSN/Boot have NOT updated yet.
Crash(n) ==
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ expandHold' = [expandHold EXCEPT ![n] = {}]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   durableLog, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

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
                   preBarrierInSync, waitLeaseBeforeOpen, now, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog, serving,
                   promoting, plannedTransfer, expandHold, localLeaseExpiry,
                   openNotBefore, partitioned, committed, faultBudget>>

TogglePartition(n) ==
    /\ partitioned' = [partitioned EXCEPT ![n] = ~@]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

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
    /\ (serving[p] \/ promoting[p])
    /\ now < localLeaseExpiry[p]
    /\ ~partitioned[p]
    /\ f \in inSync \ {p}
    /\ Cardinality(inSync) > 1
    /\ inSync' = inSync \ {f}
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Split ExpandInSync modeling Replicator.expandProposed commit hold (C4/R3-5):
\*   1. ProposeExpand(p, f): follower f catches up to primary p's log; p sets
\*      expandHold'[p] = expandHold[p] \union {f} before sending CmdExpandInSync,
\*      holding CommitRecord at f's durable log.
\*   2. CommitExpandInSync(p, f): Raft Table.Apply adds f to inSync and bumps
\*      epoch without immediately updating appliedInSync[p]; expandHold[p] keeps
\*      holding commits until DeliverTable(p)/SendReport(p) delivers f in inSync.
\*   3. AbortExpandInSync(p, f): clears expandHold[p] ONLY on definitive
\*      rejection when f is confirmed NOT in inSync on Raft Table (never on an
\*      ambiguous error while f might have committed or could still commit).
ProposeExpand(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ appliedInSync[p] = inSync
    /\ minCommittedTerm = term
    /\ serving[p]
    /\ now < localLeaseExpiry[p]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ f \in Nodes \ appliedInSync[p]
    /\ f \notin inSync
    /\ f \notin expandHold[p]
    /\ localBoot[f] = nodeBoot[f]
    /\ durableLog[f] = durableLog[p]
    /\ expandHold' = [expandHold EXCEPT ![p] = @ \union {f}]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

CommitExpandInSync(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ minCommittedTerm = term
    /\ f \in expandHold[p]
    /\ f \in Nodes \ inSync
    /\ localBoot[f] = nodeBoot[f]
    /\ inSync' = inSync \union {f}
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

AbortExpandInSync(p, f) ==
    /\ f \in expandHold[p]
    /\ ~partitioned[p]
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ f \notin inSync
    /\ expandHold' = [expandHold EXCEPT ![p] = @ \ {f}]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

\* PacificA candidate eligibility and ranking matching Controller.selectElectCandidate
\* and BetterElectCandidate (controller.go:693-827).
Pass1Eligible(n) ==
    /\ n \in inSync \ {primary}
    /\ ~partitioned[n]
    /\ ReportBootMatches(n)
    /\ reportedTerm[n] >= minCommittedTerm

Pass2Eligible(n) ==
    /\ ~partitioned[n]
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
\* non-shrinking RF=3 elections keeping live un-rebooted prior InSync peers.
ValidNewISR(c, newISR) ==
    /\ c \in newISR
    /\ IF c \notin inSync THEN
           newISR = {c}
       ELSE
           /\ newISR \subseteq inSync
           /\ \A m \in newISR \ {c} :
                  /\ m # primary
                  /\ ~partitioned[m]
                  /\ ReportBootMatches(m)

\* Unplanned CmdElectPrimary: NO omniscient ~leaseHeld[primary] or
\* ~serving[primary] guard! May fire whenever primary is partitioned, rebooted,
\* or neither serving nor actively promoting (matching controller.go:560-585
\* excluding healthy in-progress lease-drain promotions). Sets
\* WaitLeaseBeforeOpen = TRUE; does NOT touch any node's local state directly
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
    /\ waitLeaseBeforeOpen' = TRUE
    /\ UNCHANGED <<minCommittedTerm, nodeBoot, now, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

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
    /\ UNCHANGED <<term, primary, primaryBoot, inSync, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   plannedTransfer, expandHold, localLeaseExpiry, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, faultBudget>>

\* Split zero-RF-dip planned transfer (Replica.PrepareTransfer ->
\* Table.applyTransferPrimary / Replica.AbortTransfer, closing H1):
\*   1. PrepareTransfer(from, to): primary from atomically self-fences
\*      (plannedTransfer'[from] = TRUE, serving'[from] = FALSE,
\*      localLeaseExpiry'[from] = 0, ModeFollower) WITHOUT mutating Raft Table.
\*      DeliverTable and SendReport MUST keep from fenced at the same term.
\*   2. CommitTransferPrimary(from, to): Raft Table.Apply commits the transfer
\*      (primary' = to, term' = term + 1, waitLeaseBeforeOpen' = FALSE) so to
\*      can open without waiting LeaseTTL.
\*   3. AbortTransfer(from): unwinds a deterministically rejected transfer
\*      proposal ONLY when from is still primary at the same term (never after
\*      CommitTransferPrimary committed), clearing plannedTransfer'[from] so
\*      from can cleanly renew its lease and re-open.
PrepareTransfer(from, to) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(from)
    /\ serving[from]
    /\ now < localLeaseExpiry[from]
    /\ nodeTerm[from] = term
    /\ nodePrimary[from] = from
    /\ appliedInSync[from] = inSync
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ localBoot[to] = nodeBoot[to]
    /\ ~partitioned[from]
    /\ ~partitioned[to]
    /\ ~serving[to]
    /\ ~promoting[to]
    /\ durableLog[to] = durableLog[from]
    /\ ~plannedTransfer[from]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = TRUE]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = {}]
    /\ expandHold' = [expandHold EXCEPT ![from] = {}]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ promoting' = [promoting EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, durableLog, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

CommitTransferPrimary(from, to) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ plannedTransfer[from]
    /\ IsPrimaryBootCurrent(from)
    /\ nodeTerm[from] = term
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ localBoot[to] = nodeBoot[to]
    /\ ~partitioned[to]
    /\ ~serving[to]
    /\ ~promoting[to]
    /\ durableLog[to] = durableLog[from]
    /\ preBarrierInSync' =
           IF (minCommittedTerm = term) \/ (preBarrierInSync = {})
           THEN inSync
           ELSE preBarrierInSync
    /\ primary' = to
    /\ primaryBoot' = nodeBoot[to]
    /\ waitLeaseBeforeOpen' = FALSE
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<minCommittedTerm, inSync, nodeBoot, now, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog, serving,
                   promoting, plannedTransfer, expandHold, localLeaseExpiry,
                   openNotBefore, partitioned, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

AbortTransfer(from) ==
    /\ plannedTransfer[from]
    /\ IsPrimaryBootCurrent(from)
    /\ nodeTerm[from] = term
    /\ ~partitioned[from]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = FALSE]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, expandHold, localLeaseExpiry,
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
    \/ \E p, f \in Nodes : TruncateFollowerSuffix(p, f)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitRecord(p, idx)
    \/ \E n \in Nodes : Crash(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : TogglePartition(n)
    \/ \E p, f \in Nodes : ShrinkInSync(p, f)
    \/ \E p, f \in Nodes : ProposeExpand(p, f)
    \/ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ \E p, f \in Nodes : AbortExpandInSync(p, f)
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

-----------------------------------------------------------------------------
\* Liveness specification (finite faults + weak fairness on protocol recovery)

\* Finite-budget fault actions (no fairness; eventually stop).
CausePartition(n) ==
    /\ faultBudget > 0
    /\ ~partitioned[n]
    /\ partitioned' = [partitioned EXCEPT ![n] = TRUE]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, reportedTerm, reportedLSN,
                   reportedBoot, committed>>

BudgetedCrash(n) ==
    /\ faultBudget > 0
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ expandHold' = [expandHold EXCEPT ![n] = {}]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   durableLog, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed>>

BudgetedPrepareTransfer(from, to) ==
    /\ faultBudget > 0
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(from)
    /\ serving[from]
    /\ now < localLeaseExpiry[from]
    /\ nodeTerm[from] = term
    /\ nodePrimary[from] = from
    /\ appliedInSync[from] = inSync
    /\ minCommittedTerm = term
    /\ to \in inSync \ {from}
    /\ localBoot[to] = nodeBoot[to]
    /\ ~partitioned[from]
    /\ ~partitioned[to]
    /\ ~serving[to]
    /\ ~promoting[to]
    /\ durableLog[to] = durableLog[from]
    /\ ~plannedTransfer[from]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = TRUE]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = {}]
    /\ expandHold' = [expandHold EXCEPT ![from] = {}]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ promoting' = [promoting EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ faultBudget' = faultBudget - 1
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, durableLog, partitioned, reportedTerm,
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
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog, promoting,
                   plannedTransfer, expandHold, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed>>

\* Fair protocol recovery actions.
HealPartition(n) ==
    /\ partitioned[n]
    /\ partitioned' = [partitioned EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, nodePrimary, appliedInSync, durableLog,
                   serving, promoting, plannedTransfer, expandHold,
                   localLeaseExpiry, openNotBefore, reportedTerm, reportedLSN,
                   reportedBoot, committed, faultBudget>>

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
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, localBoot,
                   nodeTerm, nodePrimary, appliedInSync, durableLog, promoting,
                   plannedTransfer, expandHold, partitioned, reportedTerm,
                   reportedLSN, reportedBoot, committed, faultBudget>>

\* Controller failover only when current primary is genuinely partitioned or
\* registered a new boot ID (matching controller.go:560-579 without omniscience).
LivenessElectPrimary(c, newISR) ==
    /\ (partitioned[primary] \/ (nodeBoot[primary] # primaryBoot))
    /\ ElectPrimary(c, newISR)

\* Primary shrinks a partitioned follower blocking barrier or writes.
LivenessShrinkDeadPeer(p, f) ==
    /\ partitioned[f]
    /\ ShrinkInSync(p, f)

LivenessNext ==
    \* Finite disruptive/fault actions (no fairness)
    \/ \E n \in Nodes : CausePartition(n)
    \/ \E n \in Nodes : BudgetedCrash(n)
    \/ \E from, to \in Nodes : BudgetedPrepareTransfer(from, to)
    \/ BudgetedTick
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitRecord(p, idx)
    \/ \E p, f \in Nodes : ProposeExpand(p, f)
    \/ \E p, f \in Nodes : AbortExpandInSync(p, f)
    \* Fair protocol recovery actions
    \/ \E n \in Nodes : HealPartition(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E c \in Nodes, newISR \in SUBSET Nodes : LivenessElectPrimary(c, newISR)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : AbortTransfer(from)
    \/ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : TruncateFollowerSuffix(p, f)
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
    /\ \A p \in Nodes : WF_vars(PromoteAppendBarrier(p))
    /\ \A p, f \in Nodes : WF_vars(TruncateFollowerSuffix(p, f))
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
    /\ minCommittedTerm <= term
    /\ (minCommittedTerm = term) => (preBarrierInSync = {} /\ ~waitLeaseBeforeOpen)
    /\ \A n \in Nodes : nodeBoot[n] <= localBoot[n]
    /\ \A n \in Nodes : plannedTransfer[n] => (~serving[n] /\ ~promoting[n] /\ localLeaseExpiry[n] = 0)
    /\ \A n \in Nodes : expandHold[n] \subseteq Nodes

-----------------------------------------------------------------------------
\* Liveness properties

EventuallyServing ==
    <>(\E n \in Nodes : serving[n])

AlwaysRecoversToServing ==
    (\A n \in Nodes : ~serving[n]) ~> (\E n \in Nodes : serving[n])

=============================================================================
