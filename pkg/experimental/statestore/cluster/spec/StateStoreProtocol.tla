--------------------------- MODULE StateStoreProtocol ---------------------------
(*
 * replication, lease and membership protocol of the replicated state store in
 * pkg/statestore/cluster.
 *
 * the table variables are the fields of ShardRow and NodeRow.BootID in
 * table.go.  every other variable is either state that one node keeps for
 * itself, the last report that the controller received from a node, or the
 * committed oracle.  a guard reads only the table, the local state of the
 * node that acts, or the reports.  a guard never compares the true logs of
 * two nodes, except where one message carries the log position of the
 * sender to the receiver in the same step.
 *
 * the commit rule.
 *   - a primary moves its commit point only on acks from the members of its
 *     replicator (applied InSync and Expanding), and only to an index at or
 *     above the barrier of its own term.  a primary that restores after a
 *     rejected transfer starts at the commit point it recorded when it
 *     fenced.
 *   - a follower moves its commit point to the lower of the leader commit
 *     point and the last index it verified against the leader.  while the
 *     leader promotes, it sends the commit point that it started at.
 *   - a truncate below the local commit point is refused.
 *
 * configs.  Areas names the parts of the protocol that Next explores.  each
 * focused config turns some parts off, so that TLC can explore the rest
 * exhaustively.
 *   - StateStoreProtocol_Failover.cfg checks elections, crashes, partitions
 *     and truncates, with no transfer and no expand.
 *   - StateStoreProtocol_Transfer.cfg checks planned transfers with delayed
 *     and duplicated CmdTransferPrimary, the abort confirm, elections, crashes
 *     and truncates.
 *   - StateStoreProtocol_ExpandShrink.cfg checks shrink, catchup and expand
 *     after one failover, with crashes.
 *   - StateStoreProtocol_Commit.cfg checks truncates and the commit rule
 *     with 3 terms and 2 data records.
 *   - StateStoreProtocol_DurableAcks.cfg and StateStoreProtocol_Expand.cfg
 *     turn every part on.  they are too large to finish, so run them with
 *     -simulate -depth 60.
 *   - StateStoreProtocol_BugSkipAbortConfirm.cfg and
 *     StateStoreProtocol_BugFollowerCommitBeforeConfirm.cfg must fail.  each
 *     one puts a known bug back.
 *   - StateStoreProtocol_Reach.cfg must fail on each of its invariants.  each
 *     invariant names a scenario that the bounds must reach, so run it with
 *     one invariant at a time.
 *   - StateStoreProtocol_DiskLoss.cfg and StateStoreProtocol_DiskLossElect.cfg
 *     check a replica that restarts on an empty disk and stays in InSync,
 *     with transfers or with elections.
 *     StateStoreProtocol_DiskLossLiveness.cfg checks that the shard serves
 *     again and that the empty replica gets back into InSync.
 *   - StateStoreProtocol_BugEmptyReplicaPromotion.cfg puts back the code
 *     before the three disk loss checks and must fail.
 *     StateStoreProtocol_BugDiskLossNoLatch.cfg and
 *     StateStoreProtocol_BugDiskLossNoTargetCheck.cfg each turn one check off
 *     and must fail.  StateStoreProtocol_DiskLossNoPromoteCheck.cfg turns the
 *     promotion check off and passes.
 *   - StateStoreProtocol_Reopen.cfg checks a replica that a full disk stopped
 *     and that the same process opens again, with elections, transfers,
 *     crashes, partitions, and truncates.
 *     StateStoreProtocol_ReopenLiveness.cfg checks that the shard serves again.
 *     StateStoreProtocol_BugReopenSameTerm.cfg lets the replica promote again at
 *     its old term (bypassing ClosedAt) and must fail on
 *     TransferCmdProposerFenced / AtMostOneServingPrimary.
 *   - StateStoreProtocol_Liveness.cfg checks liveness under finite faults.
 *   - StateStoreProtocol_Conformance.cfg is for everystate conform with
 *     StateStoreProtocolTrace.tla on traces of the real cluster.
 *
 * run one with TLC or everystate.
 *   everystate -workers auto -deadlock \
 *     -config StateStoreProtocol_Failover.cfg StateStoreProtocol.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences, TLC

CONSTANTS
    Nodes,            \* replica node IDs
    RF,               \* target replication factor
    MaxTerm,          \* bound on terms
    MaxEpoch,         \* bound on table epochs
    MaxLSN,           \* bound on client data records in one log
    MaxBoot,          \* bound on boot generations of one node
    LeaseTTL,         \* lease duration in ticks
    MaxTime,          \* bound on the clock
    MaxFaults,        \* fault budget of LivenessSpec
    Areas,            \* the parts of the protocol that Next explores
    Bugs              \* known bugs that a config puts back, to show that the checks fail

VARIABLES
    \* the table (ShardRow and NodeRow.BootID).
    epoch,
    term,
    minCommittedTerm,
    primary,
    primaryBoot,
    inSync,
    expanding,
    preBarrierInSync,
    waitLeaseBeforeOpen,
    nodeBoot,

    \* the CmdTransferPrimary commands in flight to the table.  the network
    \* can delay and duplicate a command, so a command stays here after its
    \* proposer stops waiting for it.  a command applies only at the epoch
    \* that it carries, so every step that moves the epoch drops all of them.
    transferCmds,

    \* the monotonic clock.
    now,

    \* local state of each node.
    localBoot,        \* boot generation of the running process
    \* the highest term that the running process closed the shard at before it
    \* opened the shard again (Replica.closedAtTerm).  0 when it did not.
    closedTerm,
    nodeTerm,         \* term of the last table the node applied
    completedTerm,    \* last term for which the node completed primary promotion (0 if deposed/crashed)
    nodePrimary,      \* the node itself while it runs a replicator, else "none"
    appliedInSync,    \* InSync members of the replicator of the node
    appliedExpanding, \* Expanding members of the replicator of the node
    durableLog,       \* the WAL of the node, one record per LSN
    commitLSN,        \* committed LSN of the engine of the node
    replCommit,       \* committed LSN of the replicator of the node, 0 when it has none
    serving,          \* ModePrimary and open
    promoting,        \* ModeInit and promoting (also the restore after a rejected transfer)
    recovering,       \* ModeRecovering
    recoverAnchor,    \* anchor LSN of the truncate that ModeRecovering runs
    plannedTransfer,  \* Replica.plannedTransfer
    transferTarget,   \* target of the planned transfer
    abortConfirmed,   \* the table applied the abort confirm of the node, which did not restore yet
    localLeaseExpiry, \* 0 when the lease is revoked or expired
    openNotBefore,    \* 0 when no WaitLeaseBeforeOpen wait is pending
    acked,            \* acked[p][m] is the LSN that m acked to the replicator of p
    \* ackBoot[p][m] is the boot of the process of m that sent acked[p][m].
    \* it is 0 when p presumes the ack and no ack came yet.
    ackBoot,
    expandBoot,       \* expandBoot[p][m] is the boot that the replicator of p bound to the catchup of m
    \* the boot of the target when the fence of a planned transfer checked
    \* the acks.  CmdTransferPrimary carries it.
    transferTargetBoot,
    needsCatchup,     \* the follower refuses batches until a catchup installs
    partitioned,

    \* the last report of each node that the controller received.
    reportedTerm,
    reportedLSN,
    reportedBoot,

    \* every record that was ever committed.
    committed,

    \* fault budget of LivenessSpec.
    faultBudget

tableVars == <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
               expanding, preBarrierInSync, waitLeaseBeforeOpen, nodeBoot,
               transferCmds>>

replVars == <<completedTerm, nodePrimary, appliedInSync, appliedExpanding, serving, promoting,
              plannedTransfer, transferTarget, abortConfirmed,
              localLeaseExpiry, openNotBefore, acked, expandBoot, replCommit,
              ackBoot, transferTargetBoot>>

reportVars == <<reportedTerm, reportedLSN, reportedBoot>>

protocolVars == <<tableVars, now, localBoot, nodeTerm, replVars, durableLog,
                  commitLSN, recovering, recoverAnchor, partitioned, reportVars,
                  committed, faultBudget, needsCatchup>>

vars == <<protocolVars, closedTerm>>

NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* helpers

Max2(a, b) == IF a >= b THEN a ELSE b
Min2(a, b) == IF a <= b THEN a ELSE b

LastTerm(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].term

LastLSN(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].lsn

LogContains(log, rec) ==
    \E i \in 1..Len(log) : log[i] = rec

DataRecordCount(log) ==
    Cardinality({i \in 1..Len(log) : ~log[i].isBarrier})

\* highest k such that log1 and log2 agree on 1..k.
MatchingPrefixLen(log1, log2) ==
    LET minLen   == IF Len(log1) <= Len(log2) THEN Len(log1) ELSE Len(log2)
        matching == {k \in 0..minLen : \A i \in 1..k : log1[i] = log2[i]}
    IN CHOOSE k \in matching : \A j \in matching : k >= j

\* the proposer boot and the table boot of p both match ShardRow.PrimaryBootID.
IsPrimaryBootCurrent(p) ==
    /\ p = primary
    /\ nodeBoot[p] = primaryBoot
    /\ localBoot[p] = primaryBoot

ReportBootMatches(n) ==
    reportedBoot[n] = nodeBoot[n]

HasTermBarrier(log, t) ==
    \E i \in 1..Len(log) : log[i].term = t /\ log[i].isBarrier

BarrierIdx(log, t) ==
    CHOOSE i \in 1..Len(log) : log[i].term = t /\ log[i].isBarrier

LogRecSet(log) ==
    {log[i] : i \in 1..Len(log)}

PrefixSet(log, k) ==
    {log[i] : i \in 1..k}

NoAcks == [m \in Nodes |-> 0]

NoBoots == [m \in Nodes |-> 0]

\* a new replicator that starts at commit point c presumes that each InSync
\* peer acked c.
FreshAcks(p, isr, c) ==
    [m \in Nodes |-> IF m \in isr \ {p} THEN c ELSE 0]

\* the peers whose acks count toward the commit point.
ReplMembers(p) ==
    (appliedInSync[p] \union appliedExpanding[p]) \ {p}

\* the peers that the replicator of p streams to.  NewReplicator starts a peer
\* loop for every replica in ShardRow.Replicas, not only InSync and Expanding
\* members, so a promoted primary can replicate to or truncate a non-InSync
\* replica even before RegisterExpanding.  only ReplMembers(p) count toward
\* commit quorum and FlushLSN.
ReplPeers(p) ==
    Nodes \ {p}

QuorumAcked(p, idx) ==
    \A m \in ReplMembers(p) : acked[p][m] >= idx

\* highest LSN that every member of the replicator acked
\* (Replicator.FlushPeers waits for InSync and Expanding peers).
FlushLSN(p) ==
    LET peers == ReplMembers(p)
        len   == Len(durableLog[p])
    IN IF peers = {} THEN len
       ELSE Min2(len, CHOOSE a \in {acked[p][m] : m \in peers} :
                          \A m \in peers : a <= acked[p][m])

\* p runs a replicator.  setupPromotionReplicator appends the barrier of the
\* term before it starts the replicator, so a promoting primary sends nothing
\* before its barrier is in its WAL.
Streaming(p) ==
    /\ nodePrimary[p] = p
    /\ ~recovering[p]
    /\ HasTermBarrier(durableLog[p], nodeTerm[p])

\* VerifyPrimaryLease in replica.go.
CanCommitAsPrimary(p) ==
    /\ nodePrimary[p] = p
    /\ ~recovering[p]
    /\ \/ promoting[p]
       \/ serving[p] /\ now < localLeaseExpiry[p]
       \/ plannedTransfer[p] /\ now < localLeaseExpiry[p]

\* the three checks against a replica that restarts on an empty disk.  each
\* bug name turns one check off, which is the code before the check.
\*   - NoEmptyRestartLatch.  a restart with an empty WAL while the shard has
\*     committed data does not latch NeedsCatchup.
\*   - NoTransferTargetCheck.  the controller does not compare the report of
\*     the target with MinCommittedTerm, FlushPeers counts acks of a peer
\*     process that a restart ended, and CmdTransferPrimary names the target
\*     boot that the table has when the proposer sends it.
\*   - NoPromoteCommitCheck.  a new primary does not compare its WAL with
\*     MinCommittedTerm and its local commit point before it appends its
\*     barrier.
Fix(bug) == bug \notin Bugs

\* the last report of n comes from its running process and says
\* NeedsCatchup.  the controller does not elect n or pick n as a transfer
\* target then.
ReportsNeedsCatchup(n) ==
    needsCatchup[n] /\ reportedBoot[n] = localBoot[n]

\* a process that starts with an empty WAL while the table says the shard has
\* committed data latches NeedsCatchup.  without the latch it takes batches
\* from LSN 1 and reports a last term that the controller can elect.
RestartNeedsCatchup(log) ==
    /\ Fix("NoEmptyRestartLatch")
    /\ Len(log) = 0
    /\ minCommittedTerm > 0

\* the WAL of a new primary before it appends its barrier
\* (Replica.setupPromotionReplicator).  a WAL below MinCommittedTerm or below
\* the local commit point lost committed records, so the promotion fails.
PromoteWALOK(p) ==
    \/ ~Fix("NoPromoteCommitCheck")
    \/ /\ LastTerm(durableLog[p]) >= minCommittedTerm
       /\ LastLSN(durableLog[p]) >= commitLSN[p]

\* the checks of Table.applyTransferPrimary.  the table cannot see the local
\* state of the proposer, so a delayed copy of m applies whenever these conditions are true.
\* the spec has no degraded, draining or removed flags on the target.
TransferCmdApplies(m) ==
    /\ m.term = term
    /\ m.from = primary
    /\ m.to # m.from
    /\ m.epoch = epoch
    /\ m.fromBoot = primaryBoot
    /\ nodeBoot[m.from] = primaryBoot
    /\ minCommittedTerm = term
    /\ m.to \in inSync
    /\ m.toBoot = nodeBoot[m.to]

On(area) == area \in Areas

\* n opened the shard again after it closed it at this term or later, so it
\* does not promote or renew its lease until a new term is elected.
ClosedAt(n) ==
    /\ Fix("NoReopenTermGate")
    /\ closedTerm[n] > 0
    /\ term <= closedTerm[n]

-----------------------------------------------------------------------------
\* initial states

InitBarrier == [term |-> 1, lsn |-> 1, isBarrier |-> TRUE]

\* the term 1 barrier is committed on all nodes and p0 serves.
InitWithPrimary(p0) ==
    /\ epoch = 1
    /\ term = 1
    /\ minCommittedTerm = 1
    /\ primary = p0
    /\ primaryBoot = 1
    /\ inSync = Nodes
    /\ expanding = {}
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ transferCmds = {}
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ closedTerm = [n \in Nodes |-> 0]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ completedTerm = [n \in Nodes |-> IF n = p0 THEN 1 ELSE 0]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ appliedExpanding = [n \in Nodes |-> {}]
    /\ durableLog = [n \in Nodes |-> <<InitBarrier>>]
    /\ commitLSN = [n \in Nodes |-> 1]
    /\ replCommit = [n \in Nodes |-> IF n = p0 THEN 1 ELSE 0]
    /\ serving = [n \in Nodes |-> n = p0]
    /\ promoting = [n \in Nodes |-> FALSE]
    /\ recovering = [n \in Nodes |-> FALSE]
    /\ recoverAnchor = [n \in Nodes |-> 0]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ transferTarget = [n \in Nodes |-> "none"]
    /\ abortConfirmed = [n \in Nodes |-> FALSE]
    /\ localLeaseExpiry = [n \in Nodes |-> IF n = p0 THEN LeaseTTL ELSE 0]
    /\ openNotBefore = [n \in Nodes |-> 0]
    /\ acked = [n \in Nodes |-> IF n = p0 THEN [m \in Nodes |-> IF m = p0 THEN 0 ELSE 1] ELSE NoAcks]
    /\ expandBoot = [n \in Nodes |-> NoBoots]
    /\ ackBoot = [n \in Nodes |-> IF n = p0 THEN [m \in Nodes |-> IF m = p0 THEN 0 ELSE 1] ELSE NoBoots]
    /\ transferTargetBoot = [n \in Nodes |-> 0]
    /\ needsCatchup = [n \in Nodes |-> FALSE]
    /\ partitioned = [n \in Nodes |-> FALSE]
    /\ reportedTerm = [n \in Nodes |-> 1]
    /\ reportedLSN = [n \in Nodes |-> 1]
    /\ reportedBoot = [n \in Nodes |-> 1]
    /\ committed = {InitBarrier}
    /\ faultBudget = MaxFaults

Init == \E p0 \in Nodes : InitWithPrimary(p0)

\* CmdInit on empty logs.  p0 promotes for term 1.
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
    /\ preBarrierInSync = {}
    /\ waitLeaseBeforeOpen = FALSE
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ transferCmds = {}
    /\ now = 0
    /\ localBoot = [n \in Nodes |-> 1]
    /\ closedTerm = [n \in Nodes |-> 0]
    /\ nodeTerm = [n \in Nodes |-> 1]
    /\ completedTerm = [n \in Nodes |-> 0]
    /\ nodePrimary = [n \in Nodes |-> IF n = p0 THEN p0 ELSE "none"]
    /\ appliedInSync = [n \in Nodes |-> IF n = p0 THEN Nodes ELSE {}]
    /\ appliedExpanding = [n \in Nodes |-> {}]
    /\ durableLog = [n \in Nodes |-> <<>>]
    /\ commitLSN = [n \in Nodes |-> 0]
    /\ replCommit = [n \in Nodes |-> 0]
    /\ serving = [n \in Nodes |-> FALSE]
    /\ promoting = [n \in Nodes |-> n = p0]
    /\ recovering = [n \in Nodes |-> FALSE]
    /\ recoverAnchor = [n \in Nodes |-> 0]
    /\ plannedTransfer = [n \in Nodes |-> FALSE]
    /\ transferTarget = [n \in Nodes |-> "none"]
    /\ abortConfirmed = [n \in Nodes |-> FALSE]
    /\ localLeaseExpiry = [n \in Nodes |-> IF n = p0 THEN LeaseTTL ELSE 0]
    /\ openNotBefore = [n \in Nodes |-> 0]
    /\ acked = [n \in Nodes |-> NoAcks]
    /\ expandBoot = [n \in Nodes |-> NoBoots]
    /\ ackBoot = [n \in Nodes |-> NoBoots]
    /\ transferTargetBoot = [n \in Nodes |-> 0]
    /\ needsCatchup = [n \in Nodes |-> FALSE]
    /\ partitioned = [n \in Nodes |-> FALSE]
    /\ reportedTerm = [n \in Nodes |-> 0]
    /\ reportedLSN = [n \in Nodes |-> 0]
    /\ reportedBoot = [n \in Nodes |-> 1]
    /\ committed = {}
    /\ faultBudget = MaxFaults

-----------------------------------------------------------------------------
\* the clock

\* one tick.  a node closes as soon as its lease expires (Replica.checkPrimary).
\* an expired lease or open deadline becomes 0.
TickStep ==
    /\ now < MaxTime
    /\ LET nextNow == now + 1
       IN
        /\ now' = nextNow
        /\ serving' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN FALSE ELSE serving[n]]
        /\ localLeaseExpiry' = [n \in Nodes |-> IF nextNow >= localLeaseExpiry[n] THEN 0 ELSE localLeaseExpiry[n]]
        /\ openNotBefore' = [n \in Nodes |-> IF nextNow >= openNotBefore[n] THEN 0 ELSE openNotBefore[n]]
    /\ UNCHANGED <<tableVars, localBoot, nodeTerm, completedTerm, nodePrimary, appliedInSync,
                   appliedExpanding, promoting, plannedTransfer, transferTarget,
                   abortConfirmed, acked, expandBoot, replCommit, durableLog,
                   commitLSN, recovering, recoverAnchor, partitioned, reportVars,
                   committed, ackBoot, transferTargetBoot, needsCatchup>>

-----------------------------------------------------------------------------
\* table delivery and reports

\* local state of n when the table says n is the primary and n starts a
\* replicator (Replica.startPromotionLocked).
StartPromotionLocal(n, leaseExpiry) ==
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = term]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = n]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = inSync]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = expanding]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![n] = "none"]
    /\ abortConfirmed' = [abortConfirmed EXCEPT ![n] = FALSE]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = TRUE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = leaseExpiry]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = IF waitLeaseBeforeOpen THEN now + LeaseTTL ELSE 0]
    /\ acked' = [acked EXCEPT ![n] = FreshAcks(n, inSync, commitLSN[n])]
    /\ ackBoot' = [ackBoot EXCEPT ![n] = NoBoots]
    /\ expandBoot' = [expandBoot EXCEPT ![n] = NoBoots]
    /\ replCommit' = [replCommit EXCEPT ![n] = commitLSN[n]]
    /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![n] = 0]
    /\ UNCHANGED completedTerm

\* the term that n takes from a table that does not make it the primary.  a
\* rebooted node that the table still lists as primary keeps its term until
\* a new term is elected (Replica.applyTableLocked).  a node that opened the
\* shard again does the same.
DeposedTerm(n) ==
    IF n = primary /\ (localBoot[n] # primaryBoot \/ ClosedAt(n)) THEN nodeTerm[n] ELSE term

\* local state of n when the table says n is not the primary.  n closes,
\* revokes its lease and stops its replicator.  its WAL stays as it is.
DeposeLocal(n) ==
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = DeposedTerm(n)]
    /\ completedTerm' = [completedTerm EXCEPT ![n] = 0]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = {}]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![n] = "none"]
    /\ abortConfirmed' = [abortConfirmed EXCEPT ![n] = FALSE]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ acked' = [acked EXCEPT ![n] = NoAcks]
    /\ ackBoot' = [ackBoot EXCEPT ![n] = NoBoots]
    /\ expandBoot' = [expandBoot EXCEPT ![n] = NoBoots]
    /\ replCommit' = [replCommit EXCEPT ![n] = 0]
    /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![n] = 0]

DeposeNeeded(n) ==
    \/ nodeTerm[n] # DeposedTerm(n)
    \/ completedTerm[n] > 0
    \/ nodePrimary[n] # "none"
    \/ appliedInSync[n] # {}
    \/ appliedExpanding[n] # {}
    \/ plannedTransfer[n]
    \/ abortConfirmed[n]
    \/ serving[n]
    \/ promoting[n]
    \/ localLeaseExpiry[n] > 0
    \/ openNotBefore[n] > 0
    \/ replCommit[n] > 0

\* n applies the current table (Replica.applyTableLocked).  a node in a
\* planned transfer at the same term keeps its state.  a recovering node
\* does not start a promotion.
DeliverTable(n) ==
    /\ ~partitioned[n]
    /\ LET isAuthPrimary == n = primary /\ localBoot[n] = primaryBoot /\ ~ClosedAt(n)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer /\ ~recovering[n]
           startsPromotion == effectivePrimary /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
       IN
        /\ ~fencedTransfer
        /\ IF startsPromotion THEN
               StartPromotionLocal(n, 0)
           ELSE IF effectivePrimary THEN
               /\ appliedInSync[n] # inSync \/ appliedExpanding[n] # expanding
               /\ appliedInSync' = [appliedInSync EXCEPT ![n] = inSync]
               /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = expanding]
               /\ UNCHANGED <<nodeTerm, completedTerm, nodePrimary, serving, promoting,
                              plannedTransfer, transferTarget, abortConfirmed,
                              localLeaseExpiry, openNotBefore, acked,
                              expandBoot, replCommit, ackBoot,
                              transferTargetBoot>>
           ELSE
               /\ DeposeNeeded(n)
               /\ DeposeLocal(n)
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   needsCatchup>>

\* n sends a report and the controller answers (Node.reportOnce and
\* CoordinatorLeaseBook.RecordReport).  the controller records the report.  it
\* renews the lease only of the primary of the table with the current boot.
\* a node in a planned transfer at the same term gets no renewal.  every
\* other node is closed and gets the current table.
SendReport(n) ==
    /\ ~partitioned[n]
    /\ localBoot[n] = nodeBoot[n]
    /\ LET isAuthPrimary == IsPrimaryBootCurrent(n) /\ ~ClosedAt(n)
           fencedTransfer == isAuthPrimary /\ plannedTransfer[n] /\ nodeTerm[n] = term
           effectivePrimary == isAuthPrimary /\ ~fencedTransfer /\ ~recovering[n]
           startsPromotion == effectivePrimary /\ (nodeTerm[n] < term \/ nodePrimary[n] # n)
           canReopen ==
               /\ effectivePrimary
               /\ ~startsPromotion
               /\ ~promoting[n]
               /\ ~plannedTransfer[n]
               /\ minCommittedTerm = term
               /\ Fix("OpenBeforeInherited") =>
                      /\ HasTermBarrier(durableLog[n], nodeTerm[n])
                      /\ commitLSN[n] >= BarrierIdx(durableLog[n], nodeTerm[n])
           curTerm == LastTerm(durableLog[n])
           curLSN  == LastLSN(durableLog[n])
           reportChanged == reportedTerm[n] # curTerm \/ reportedLSN[n] # curLSN \/ reportedBoot[n] # localBoot[n]
       IN
        /\ reportedTerm' = [reportedTerm EXCEPT ![n] = curTerm]
        /\ reportedLSN' = [reportedLSN EXCEPT ![n] = curLSN]
        /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
        /\ IF fencedTransfer THEN
               /\ reportChanged
               /\ UNCHANGED <<nodeTerm, replVars>>
           ELSE IF startsPromotion THEN
               StartPromotionLocal(n, now + LeaseTTL)
           ELSE IF effectivePrimary THEN
               /\ \/ reportChanged
                  \/ localLeaseExpiry[n] < now + LeaseTTL
                  \/ appliedInSync[n] # inSync
                  \/ appliedExpanding[n] # expanding
                  \/ canReopen /\ ~serving[n]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = now + LeaseTTL]
               /\ appliedInSync' = [appliedInSync EXCEPT ![n] = inSync]
               /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = expanding]
               /\ serving' = [serving EXCEPT ![n] = IF canReopen THEN TRUE ELSE @]
               /\ UNCHANGED <<nodeTerm, completedTerm, nodePrimary, promoting, plannedTransfer,
                              transferTarget, abortConfirmed, openNotBefore,
                              acked, expandBoot, replCommit, ackBoot,
                              transferTargetBoot>>
           ELSE
               /\ reportChanged \/ DeposeNeeded(n)
               /\ DeposeLocal(n)
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, committed, needsCatchup>>

-----------------------------------------------------------------------------
\* the data plane

\* p appends a client record.  a write that was admitted before p closed for a
\* planned transfer can still land until p fences its store.
ClientWrite(p) ==
    /\ nodePrimary[p] = p
    /\ serving[p] \/ plannedTransfer[p]
    /\ ~recovering[p]
    /\ now < localLeaseExpiry[p]
    /\ DataRecordCount(durableLog[p]) < MaxLSN
    /\ LET nextRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> FALSE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, nextRec)]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* a promoting primary appends RecTermBarrier once per term
\* (Replica.setupPromotionReplicator).  the commit point does not move.  a
\* WAL that fails PromoteWALOK gets no barrier, and PromoteRefused ends the
\* promotion.
PromoteAppendBarrier(p) ==
    /\ promoting[p]
    /\ ~recovering[p]
    /\ nodePrimary[p] = p
    /\ LastTerm(durableLog[p]) < nodeTerm[p]
    /\ PromoteWALOK(p)
    /\ LET barrierRec == [term |-> nodeTerm[p], lsn |-> LastLSN(durableLog[p]) + 1, isBarrier |-> TRUE]
       IN durableLog' = [durableLog EXCEPT ![p] = Append(@, barrierRec)]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* the replicator of p sends the next record to f.  f checks that the record
\* follows its own last record, appends it and acks it.  a batch at a higher
\* term deposes f without a rollback.  the commit point that the batch carries
\* is a separate step, AdvanceFollowerCommit.
ReplicateRecord(p, f) ==
    /\ Streaming(p)
    /\ f \in ReplPeers(p)
    /\ ~recovering[f]
    /\ ~needsCatchup[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ nodeTerm[p] = nodeTerm[f] => nodePrimary[f] # f
    /\ Len(durableLog[f]) < Len(durableLog[p])
    /\ MatchingPrefixLen(durableLog[p], durableLog[f]) = Len(durableLog[f])
    /\ LET nextRec == durableLog[p][Len(durableLog[f]) + 1]
           newLen  == Len(durableLog[f]) + 1
           deposes == nodeTerm[p] > nodeTerm[f]
       IN
        /\ durableLog' = [durableLog EXCEPT ![f] = Append(@, nextRec)]
        /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
        /\ IF deposes THEN
               /\ completedTerm' = [completedTerm EXCEPT ![f] = 0]
               /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
               /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
               /\ appliedExpanding' = [appliedExpanding EXCEPT ![f] = {}]
               /\ serving' = [serving EXCEPT ![f] = FALSE]
               /\ promoting' = [promoting EXCEPT ![f] = FALSE]
               /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = FALSE]
               /\ transferTarget' = [transferTarget EXCEPT ![f] = "none"]
               /\ abortConfirmed' = [abortConfirmed EXCEPT ![f] = FALSE]
               /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
               /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
               /\ acked' = [acked EXCEPT ![p][f] = newLen, ![f] = NoAcks]
               /\ ackBoot' = [ackBoot EXCEPT ![p][f] = localBoot[f], ![f] = NoBoots]
               /\ expandBoot' = [expandBoot EXCEPT ![f] = NoBoots]
               /\ replCommit' = [replCommit EXCEPT ![f] = 0]
               /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![f] = 0]
           ELSE
               /\ acked' = [acked EXCEPT ![p][f] = newLen]
               /\ ackBoot' = [ackBoot EXCEPT ![p][f] = localBoot[f]]
               /\ UNCHANGED <<completedTerm, nodePrimary, appliedInSync, appliedExpanding,
                              serving, promoting, plannedTransfer,
                              transferTarget, abortConfirmed, localLeaseExpiry,
                              openNotBefore, expandBoot, replCommit,
                              transferTargetBoot>>
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   needsCatchup>>

\* the commit point that the replicator of p sends to followers.  while p
\* promotes, it sends the commit point that it started at, because the table
\* can still elect a PreBarrierInSync member that does not have the records
\* above it.  with the bug FollowerCommitBeforeConfirm, p sends the commit
\* point of its replicator, which can cover its barrier before the confirm.
SentCommit(p) ==
    IF promoting[p] /\ "FollowerCommitBeforeConfirm" \notin Bugs
    THEN Min2(commitLSN[p], replCommit[p])
    ELSE replCommit[p]

\* a batch or heartbeat at the same term carries a commit point of p to f,
\* whose log is a prefix of the log of p.  f moves its commit point to the
\* lower of that commit point and its last verified LSN.  the batch can carry
\* an older commit point of p, so f can stop below the current one.
AdvanceFollowerCommit(p, f) ==
    /\ Streaming(p)
    /\ f \in ReplPeers(p)
    /\ ~recovering[f]
    /\ ~needsCatchup[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] = nodeTerm[f]
    /\ nodePrimary[f] # f
    /\ MatchingPrefixLen(durableLog[p], durableLog[f]) = Len(durableLog[f])
    /\ \E c \in (commitLSN[f] + 1)..Min2(SentCommit(p), Len(durableLog[f])) :
           commitLSN' = [commitLSN EXCEPT ![f] = c]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars, durableLog,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* the replicator of p moves its commit point to idx when every member acked
\* idx (Replicator.recomputeCommittedLocked).  idx is at or above the barrier
\* of the term of p, so a new primary commits the records of older terms only
\* together with its own barrier.  while p promotes, the engine commit point
\* does not move, and a commit before the table confirms the barrier is not
\* final, because the controller can still elect a PreBarrierInSync member or
\* a later term.
CommitTo(p, idx) ==
    /\ CanCommitAsPrimary(p)
    /\ idx > replCommit[p]
    /\ idx <= Len(durableLog[p])
    /\ HasTermBarrier(durableLog[p], nodeTerm[p])
    /\ idx >= BarrierIdx(durableLog[p], nodeTerm[p])
    /\ QuorumAcked(p, idx)
    /\ replCommit' = [replCommit EXCEPT ![p] = idx]
    /\ commitLSN' = [commitLSN EXCEPT ![p] = IF promoting[p] THEN @ ELSE Max2(@, idx)]
    /\ committed' = IF promoting[p] /\ minCommittedTerm # nodeTerm[p]
                    THEN committed
                    ELSE committed \union PrefixSet(durableLog[p], idx)
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, serving, promoting,
                   plannedTransfer, transferTarget, abortConfirmed, localLeaseExpiry,
                   openNotBefore, acked, expandBoot, durableLog, recovering,
                   recoverAnchor, partitioned, reportVars, ackBoot,
                   transferTargetBoot, needsCatchup>>

\* the replicator of p gets the first heartbeat reply from the running process
\* of f.  p binds the boot of that process to its ack.  an ack above the
\* durable LSN of the reply goes down to it, so the reply of an empty process
\* sets the ack to 0.  until this reply, p counts the ack of the earlier
\* process.  a reply to an ack of 0 changes no ack, and the next
\* ReplicateRecord binds the boot, so the spec skips that reply.
HeartbeatAck(p, f) ==
    /\ Streaming(p)
    /\ f \in ReplPeers(p)
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ acked[p][f] > 0
    /\ ackBoot[p][f] # localBoot[f]
    /\ ackBoot' = [ackBoot EXCEPT ![p][f] = localBoot[f]]
    /\ acked' = [acked EXCEPT ![p][f] = Min2(@, Len(durableLog[f]))]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm,
                   completedTerm, nodePrimary, appliedInSync, appliedExpanding, serving,
                   promoting, plannedTransfer, transferTarget, abortConfirmed,
                   localLeaseExpiry, openNotBefore, expandBoot, replCommit,
                   transferTargetBoot, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   needsCatchup>>

-----------------------------------------------------------------------------
\* ModeRecovering

\* f gets a batch from p that conflicts with the suffix of f.  f enters
\* ModeRecovering for the anchor that the probe found
\* (Replica.handleTruncateApplied).  the WAL is not changed yet.
EnterRecovering(p, f) ==
    /\ Streaming(p)
    /\ f \in ReplPeers(p)
    /\ ~recovering[f]
    /\ ~needsCatchup[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ nodeTerm[p] = nodeTerm[f] => (nodePrimary[f] # f /\ ~promoting[f])
    /\ LET anchorIdx == MatchingPrefixLen(durableLog[p], durableLog[f])
       IN
        /\ anchorIdx < Len(durableLog[f])
        /\ recovering' = [recovering EXCEPT ![f] = TRUE]
        /\ recoverAnchor' = [recoverAnchor EXCEPT ![f] = anchorIdx]
        /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
        /\ completedTerm' = [completedTerm EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN 0 ELSE @]
        /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
        /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
        /\ appliedExpanding' = [appliedExpanding EXCEPT ![f] = {}]
        /\ serving' = [serving EXCEPT ![f] = FALSE]
        /\ promoting' = [promoting EXCEPT ![f] = FALSE]
        /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN FALSE ELSE @]
        /\ transferTarget' = [transferTarget EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN "none" ELSE @]
        /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN 0 ELSE @]
        /\ abortConfirmed' = [abortConfirmed EXCEPT ![f] = IF nodeTerm[p] > nodeTerm[f] THEN FALSE ELSE @]
        /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
        /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
        /\ acked' = [acked EXCEPT ![f] = NoAcks]
        /\ ackBoot' = [ackBoot EXCEPT ![f] = NoBoots]
        /\ expandBoot' = [expandBoot EXCEPT ![f] = NoBoots]
        /\ replCommit' = [replCommit EXCEPT ![f] = 0]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, durableLog, commitLSN,
                   partitioned, reportVars, committed, needsCatchup>>

\* f gets a batch from p that conflicts with a suffix of f that f did not
\* apply.  f truncates its WAL to the anchor in the same step, without
\* ModeRecovering (Follower.executeTruncationLocked).  the WAL refuses a
\* truncate below the local commit point.  a batch at a higher term deposes f.
TruncateUnapplied(p, f) ==
    /\ Streaming(p)
    /\ f \in ReplPeers(p)
    /\ ~recovering[f]
    /\ ~needsCatchup[f]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ nodeTerm[p] >= nodeTerm[f]
    /\ nodeTerm[p] >= LastTerm(durableLog[f])
    /\ nodeTerm[p] = nodeTerm[f] => (nodePrimary[f] # f /\ ~promoting[f])
    /\ LET anchorIdx == MatchingPrefixLen(durableLog[p], durableLog[f])
       IN
        /\ anchorIdx < Len(durableLog[f])
        /\ anchorIdx >= commitLSN[f]
        /\ durableLog' = [durableLog EXCEPT ![f] = SubSeq(@, 1, anchorIdx)]
    /\ nodeTerm' = [nodeTerm EXCEPT ![f] = nodeTerm[p]]
    /\ IF nodeTerm[p] > nodeTerm[f] THEN
           /\ completedTerm' = [completedTerm EXCEPT ![f] = 0]
           /\ nodePrimary' = [nodePrimary EXCEPT ![f] = "none"]
           /\ appliedInSync' = [appliedInSync EXCEPT ![f] = {}]
           /\ appliedExpanding' = [appliedExpanding EXCEPT ![f] = {}]
           /\ serving' = [serving EXCEPT ![f] = FALSE]
           /\ promoting' = [promoting EXCEPT ![f] = FALSE]
           /\ plannedTransfer' = [plannedTransfer EXCEPT ![f] = FALSE]
           /\ transferTarget' = [transferTarget EXCEPT ![f] = "none"]
           /\ abortConfirmed' = [abortConfirmed EXCEPT ![f] = FALSE]
           /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![f] = 0]
           /\ openNotBefore' = [openNotBefore EXCEPT ![f] = 0]
           /\ acked' = [acked EXCEPT ![f] = NoAcks]
           /\ ackBoot' = [ackBoot EXCEPT ![f] = NoBoots]
           /\ expandBoot' = [expandBoot EXCEPT ![f] = NoBoots]
           /\ replCommit' = [replCommit EXCEPT ![f] = 0]
           /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![f] = 0]
       ELSE
           UNCHANGED replVars
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   needsCatchup>>

\* f appends RecShardTruncate before it rebuilds memory
\* (Replica.runTruncateTask).  the WAL refuses a truncate below the local
\* commit point, so this step does not happen then.
ExecRecoverTruncate(f) ==
    /\ recovering[f]
    /\ recoverAnchor[f] < Len(durableLog[f])
    /\ recoverAnchor[f] >= commitLSN[f]
    /\ durableLog' = [durableLog EXCEPT ![f] = SubSeq(@, 1, recoverAnchor[f])]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* the truncate task ends, with or without the truncate, and f is a follower
\* again (Replica.handleTruncateDone).
FinishRecover(f) ==
    /\ recovering[f]
    /\ recovering' = [recovering EXCEPT ![f] = FALSE]
    /\ recoverAnchor' = [recoverAnchor EXCEPT ![f] = 0]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars, durableLog,
                   commitLSN, partitioned, reportVars, committed, needsCatchup>>

-----------------------------------------------------------------------------
\* faults

\* local state of n after it opens the shard.  it has applied no table, so its
\* term is 0.
OpenLocal(n, log) ==
    /\ needsCatchup' = [needsCatchup EXCEPT ![n] = RestartNeedsCatchup(log)]
    /\ nodeTerm' = [nodeTerm EXCEPT ![n] = 0]
    /\ completedTerm' = [completedTerm EXCEPT ![n] = 0]
    /\ nodePrimary' = [nodePrimary EXCEPT ![n] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![n] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![n] = {}]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ promoting' = [promoting EXCEPT ![n] = FALSE]
    /\ recovering' = [recovering EXCEPT ![n] = FALSE]
    /\ recoverAnchor' = [recoverAnchor EXCEPT ![n] = 0]
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![n] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![n] = "none"]
    /\ abortConfirmed' = [abortConfirmed EXCEPT ![n] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![n] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![n] = 0]
    /\ acked' = [acked EXCEPT ![n] = NoAcks]
    /\ ackBoot' = [ackBoot EXCEPT ![n] = NoBoots]
    /\ expandBoot' = [expandBoot EXCEPT ![n] = NoBoots]
    /\ replCommit' = [replCommit EXCEPT ![n] = 0]
    /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![n] = 0]
    /\ UNCHANGED <<tableVars, now, partitioned, reportVars, committed>>

\* local state of the next process of n.  the table and the reports do not
\* change until RegisterNode.  the replicator of every other node keeps the ack
\* of the earlier process until HeartbeatAck.
RestartLocal(n, log) ==
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
    /\ OpenLocal(n, log)

\* a full disk stopped the shard on n, and the same process opens it again
\* after space returns (Node.closeForQueueReopen).  the WAL stays, and the
\* engine starts at the persisted commit point.  the boot does not change, so
\* the table and the other nodes see no restart.
ReopenStep(n) ==
    /\ OpenLocal(n, durableLog[n])
    /\ closedTerm' = [closedTerm EXCEPT ![n] = Max2(@, nodeTerm[n])]
    /\ \E c \in 0..commitLSN[n] : commitLSN' = [commitLSN EXCEPT ![n] = c]
    /\ UNCHANGED <<durableLog, localBoot>>

\* the process of n stops and starts again on the same disk.  the WAL stays.
\* the new engine starts at the persisted commit point, which can be lower
\* than the commit point before the crash.  n keeps its place in InSync.
CrashStep(n) ==
    /\ RestartLocal(n, durableLog[n])
    /\ \E c \in 0..commitLSN[n] : commitLSN' = [commitLSN EXCEPT ![n] = c]
    /\ UNCHANGED durableLog

\* the process of n starts again on a new empty disk.  the WAL and the engine
\* are empty.  the table still lists n in InSync with no change.
DiskLossStep(n) ==
    /\ RestartLocal(n, <<>>)
    /\ durableLog' = [durableLog EXCEPT ![n] = <<>>]
    /\ commitLSN' = [commitLSN EXCEPT ![n] = 0]

\* CmdRegisterNode commits the new boot of n and n reports again.
RegisterNode(n) ==
    /\ localBoot[n] > nodeBoot[n]
    /\ ~partitioned[n]
    /\ nodeBoot' = [nodeBoot EXCEPT ![n] = localBoot[n]]
    /\ reportedTerm' = [reportedTerm EXCEPT ![n] = LastTerm(durableLog[n])]
    /\ reportedLSN' = [reportedLSN EXCEPT ![n] = LastLSN(durableLog[n])]
    /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
    /\ UNCHANGED <<faultBudget, epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, preBarrierInSync, waitLeaseBeforeOpen, transferCmds,
                   now, localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, committed, needsCatchup>>

TogglePartitionStep(n) ==
    /\ partitioned' = [partitioned EXCEPT ![n] = ~@]
    /\ UNCHANGED <<tableVars, now, localBoot, nodeTerm, replVars, durableLog,
                   commitLSN, recovering, recoverAnchor, reportVars,
                   committed, needsCatchup>>

-----------------------------------------------------------------------------
\* commands that the primary proposes to the table

\* CmdShrinkInSync.  the proposer checks its lease when it proposes, but the
\* command can commit after that, so the table checks only the proposer term
\* and boot.
ShrinkInSync(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ ~partitioned[p]
    /\ f \in inSync \ {p}
    /\ Cardinality(inSync) > 1
    /\ inSync' = inSync \ {f}
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ UNCHANGED <<faultBudget, term, minCommittedTerm, primary, primaryBoot, expanding,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* a follower f outside InSync installs a catchup from the open primary p
\* (Replica.runCatchup).  p waits until it committed the snapshot LSN, so the
\* snapshot is a committed prefix of the log of p.  the install writes
\* RecShardReset, after which the WAL of f contains that prefix and f starts at
\* its end as the commit point.  the spec takes the snapshot at the commit
\* point of p.  a delta catchup ends with the same log and commit point.  a
\* follower that latched NeedsCatchup runs a catchup also while it is in
\* InSync (Node.maybeStartCatchup), and the install clears the latch.
CatchupInstall(p, f) ==
    /\ serving[p]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ f # p
    /\ f \notin inSync \/ needsCatchup[f]
    /\ nodePrimary[f] # f
    /\ ~promoting[f]
    /\ ~recovering[f]
    /\ ~plannedTransfer[f]
    /\ nodeTerm[f] = nodeTerm[p]
    /\ acked[p][f] <= replCommit[p]
    /\ LET snap == SubSeq(durableLog[p], 1, replCommit[p])
       IN
        /\ durableLog[f] # snap \/ commitLSN[f] # replCommit[p]
        /\ durableLog' = [durableLog EXCEPT ![f] = snap]
        /\ commitLSN' = [commitLSN EXCEPT ![f] = replCommit[p]]
    /\ needsCatchup' = [needsCatchup EXCEPT ![f] = FALSE]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, replVars,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed>>

\* f finished catchup from p and p starts to stream to f after the LSN that f
\* reported (Replica.HandleCatchupDone and Replicator.RegisterExpanding).  p
\* is in ModePrimary and the table names p at its term.  p binds the boot of
\* f, also when f is in InSync.  the reported LSN is at most the last LSN
\* where the logs of f and p agree.  a later batch truncates any suffix of f
\* above it.
RegisterExpanding(p, f) ==
    /\ nodePrimary[p] = p
    /\ ~promoting[p]
    /\ ~recovering[p]
    /\ primary = p
    /\ nodeTerm[p] = term
    /\ f \in Nodes \ {p}
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ ~recovering[f]
    /\ ~needsCatchup[f]
    /\ nodePrimary[f] # f
    /\ LET from == MatchingPrefixLen(durableLog[p], durableLog[f])
       IN
        /\ expandBoot[p][f] # localBoot[f] \/ acked[p][f] # from
        /\ expandBoot' = [expandBoot EXCEPT ![p][f] = localBoot[f]]
        /\ acked' = [acked EXCEPT ![p][f] = from]
        /\ ackBoot' = [ackBoot EXCEPT ![p][f] = localBoot[f]]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, serving, promoting,
                   plannedTransfer, transferTarget, abortConfirmed, localLeaseExpiry,
                   openNotBefore, replCommit, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, transferTargetBoot, needsCatchup>>

\* CmdBeginExpand.  the replicator of p saw f ack at or above the commit
\* point.  the table checks the bound boot against NodeRow.BootID.
BeginExpandStep(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ ~promoting[p]
    /\ ~plannedTransfer[p]
    /\ ~partitioned[p]
    /\ minCommittedTerm = term
    /\ f \in Nodes \ (inSync \union expanding)
    /\ expandBoot[p][f] # 0
    /\ expandBoot[p][f] = nodeBoot[f]
    /\ acked[p][f] >= replCommit[p]
    /\ expanding' = expanding \union {f}
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* CmdExpandInSync.  the replicator of p applied f as Expanding (so f already
\* gates every quorum commit) and saw f ack through replCommit[p] (Go also
\* requires f to ack the headLSN snapshotted when entering Expanding).
CommitExpandInSync(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ nodePrimary[p] = p
    /\ ~promoting[p]
    /\ ~plannedTransfer[p]
    /\ ~partitioned[p]
    /\ minCommittedTerm = term
    /\ f \in expanding
    /\ f \notin inSync
    /\ f \in appliedExpanding[p]
    /\ expandBoot[p][f] = nodeBoot[f]
    /\ acked[p][f] >= replCommit[p]
    /\ inSync' = inSync \union {f}
    /\ expanding' = expanding \ {f}
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ UNCHANGED <<faultBudget, term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

\* CmdAbortExpand.
AbortExpand(p, f) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ nodeTerm[p] = term
    /\ ~partitioned[p]
    /\ f \in expanding
    /\ expanding' = expanding \ {f}
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ UNCHANGED <<faultBudget, term, minCommittedTerm, primary, primaryBoot, inSync,
                   preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, now,
                   localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   committed, needsCatchup>>

-----------------------------------------------------------------------------
\* election and promotion

\* a candidate that Controller.PlanElect can pick.  the controller sees only
\* the table and the reports.  it can think that any node is live or dead,
\* so it can pick any candidate from the first or the second pass.  it skips
\* a candidate whose report says NeedsCatchup.
ElectEligible(c) ==
    /\ ReportBootMatches(c)
    /\ reportedTerm[c] >= minCommittedTerm
    /\ ~ReportsNeedsCatchup(c)
    /\ \/ c \in inSync
       \/ minCommittedTerm < term /\ c \in preBarrierInSync

\* NewInSync keeps the candidate and the InSync peers whose report boot
\* matches the table.  an authoritative restart keeps only the candidate.
ValidNewISR(c, newISR) ==
    /\ c \in newISR
    /\ IF c \notin inSync THEN
           newISR = {c}
       ELSE
           /\ newISR \subseteq inSync
           /\ \A m \in newISR \ {c} :
                  /\ m # primary
                  /\ ReportBootMatches(m)

\* CmdElectPrimary.  it does not read the local state of any node.
ElectPrimary(c, newISR) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ ElectEligible(c)
    /\ ValidNewISR(c, newISR)
    /\ preBarrierInSync' =
           IF minCommittedTerm = term \/ preBarrierInSync = {}
           THEN inSync
           ELSE preBarrierInSync
    /\ primary' = c
    /\ primaryBoot' = nodeBoot[c]
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ inSync' = newISR
    /\ expanding' = {}
    /\ waitLeaseBeforeOpen' = TRUE
    /\ transferCmds' = {}
    /\ UNCHANGED <<faultBudget, minCommittedTerm, nodeBoot, now, localBoot, nodeTerm,
                   replVars, durableLog, commitLSN, recovering, recoverAnchor,
                   partitioned, reportVars, committed,
                   needsCatchup>>

\* CmdConfirmTermBarrier.  p waited for openNotBefore and its replicator
\* committed the barrier of the term (Replica.completePromotion).
ConfirmTermBarrier(p) ==
    /\ epoch < MaxEpoch
    /\ IsPrimaryBootCurrent(p)
    /\ promoting[p]
    /\ nodePrimary[p] = p
    /\ ~recovering[p]
    /\ ~partitioned[p]
    /\ nodeTerm[p] = term
    /\ minCommittedTerm < term
    /\ now >= openNotBefore[p]
    /\ HasTermBarrier(durableLog[p], term)
    /\ replCommit[p] >= BarrierIdx(durableLog[p], term)
    /\ minCommittedTerm' = term
    /\ preBarrierInSync' = {}
    /\ waitLeaseBeforeOpen' = FALSE
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ committed' = committed \union PrefixSet(durableLog[p], replCommit[p])
    /\ UNCHANGED <<faultBudget, term, primary, primaryBoot, inSync, expanding, nodeBoot,
                   now, localBoot, nodeTerm, replVars, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars, needsCatchup>>

\* the promotion task ends (Replica.handlePromoteComplete).  the table confirmed
\* the barrier of the term of p and no later barrier.  on an uncompleted
\* promotion or same-term promotion retry (completedTerm[p] # nodeTerm[p]), p
\* must have committed its own WAL tip (covering all inherited records and the
\* term barrier) even when minCommittedTerm already equals nodeTerm[p].  on a
\* restore after AbortTransfer at a term p already completed
\* (completedTerm[p] = nodeTerm[p]), p only requires its term barrier to be
\* committed (matching cluster/replica.go:2662).  p opens only with a valid lease.
CompletePromotion(p) ==
    /\ promoting[p]
    /\ nodePrimary[p] = p
    /\ ~recovering[p]
    /\ minCommittedTerm = nodeTerm[p]
    /\ HasTermBarrier(durableLog[p], nodeTerm[p])
    /\ Fix("OpenBeforeInherited") =>
           IF completedTerm[p] # nodeTerm[p]
           THEN replCommit[p] >= Len(durableLog[p])
           ELSE replCommit[p] >= BarrierIdx(durableLog[p], nodeTerm[p])
    /\ promoting' = [promoting EXCEPT ![p] = FALSE]
    /\ serving' = [serving EXCEPT ![p] = now < localLeaseExpiry[p]]
    /\ commitLSN' = [commitLSN EXCEPT ![p] = Max2(@, replCommit[p])]
    /\ completedTerm' = [completedTerm EXCEPT ![p] = nodeTerm[p]]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, nodePrimary,
                   appliedInSync, appliedExpanding, plannedTransfer,
                   transferTarget, abortConfirmed, localLeaseExpiry, openNotBefore, acked,
                   expandBoot, replCommit, durableLog, recovering,
                   recoverAnchor, partitioned, reportVars, committed, ackBoot,
                   transferTargetBoot, needsCatchup>>

\* the promotion task fails (Replica.handlePromoteFailed).  p stops its
\* replicator and stays closed until the next table starts a new promotion.
PromotionFailed(p) ==
    /\ promoting[p]
    /\ nodePrimary[p] = p
    /\ promoting' = [promoting EXCEPT ![p] = FALSE]
    /\ nodePrimary' = [nodePrimary EXCEPT ![p] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![p] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![p] = {}]
    /\ acked' = [acked EXCEPT ![p] = NoAcks]
    /\ ackBoot' = [ackBoot EXCEPT ![p] = NoBoots]
    /\ expandBoot' = [expandBoot EXCEPT ![p] = NoBoots]
    /\ replCommit' = [replCommit EXCEPT ![p] = 0]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, serving,
                   plannedTransfer, transferTarget, abortConfirmed, localLeaseExpiry,
                   openNotBefore, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   transferTargetBoot, needsCatchup>>

\* the new primary p refuses its promotion because its WAL fails
\* PromoteWALOK, and the promotion task fails.  without the refusal, a
\* primary that promotes from a WAL without the committed records drops them
\* from every follower that takes its log.
PromoteRefused(p) ==
    /\ Fix("NoPromoteCommitCheck")
    /\ ~recovering[p]
    /\ ~PromoteWALOK(p)
    /\ PromotionFailed(p)

-----------------------------------------------------------------------------
\* planned transfer (Replica.handleTransferPrimary and runTransferTask)

\* from closes and marks the transfer.  it is still ModePrimary and keeps its
\* lease and its replicator.  the controller does not pick a target whose
\* report says NeedsCatchup or ends below MinCommittedTerm
\* (Controller.isHealthyFollowerForTransfer).  the spec has no reported
\* commit point, so it omits the check of the reported durable LSN, which
\* lets more targets through.
PrepareTransferStep(from, to) ==
    /\ nodePrimary[from] = from
    /\ ~promoting[from]
    /\ ~plannedTransfer[from]
    /\ ~recovering[from]
    /\ ~partitioned[from]
    /\ to \in appliedInSync[from] \ {from}
    /\ ~ReportsNeedsCatchup(to)
    /\ Fix("NoTransferTargetCheck") => reportedTerm[to] >= minCommittedTerm
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = TRUE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = to]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ UNCHANGED <<tableVars, now, localBoot, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, promoting,
                   abortConfirmed, localLeaseExpiry, openNotBefore, acked, expandBoot,
                   replCommit, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed, ackBoot,
                   transferTargetBoot, needsCatchup>>

\* the fence point of the planned transfer of from.
FencedLSN(from) ==
    Max2(replCommit[from], FlushLSN(from))

\* FlushPeers returns only when each member acked the fence point from the
\* process that the table registers for it.  without the check, FlushPeers
\* counts the ack of a process that restarted on an empty disk.
FenceCheckOK(from) ==
    Fix("NoTransferTargetCheck") =>
        \A m \in ReplMembers(from) :
            /\ ackBoot[from][m] = nodeBoot[m]
            /\ acked[from][m] >= FencedLSN(from)

\* FlushPeers returned at some earlier head, then from fences its store,
\* revokes its lease, stops its replicator and becomes a follower
\* (Replica.enterFencedTransferFollower).  the recorded commit point is the
\* higher of the commit point and the flushed LSN.  from records the boot
\* that the table has for the target when FlushPeers checks the acks.
FenceTransfer(from) ==
    /\ plannedTransfer[from]
    /\ nodePrimary[from] = from
    /\ FenceCheckOK(from)
    /\ LET fenced == FencedLSN(from)
       IN
        /\ replCommit' = [replCommit EXCEPT ![from] = fenced]
        /\ committed' = committed \union PrefixSet(durableLog[from], fenced)
    /\ transferTargetBoot' =
           [transferTargetBoot EXCEPT ![from] = nodeBoot[transferTarget[from]]]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = "none"]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = {}]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![from] = {}]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ acked' = [acked EXCEPT ![from] = NoAcks]
    /\ ackBoot' = [ackBoot EXCEPT ![from] = NoBoots]
    /\ expandBoot' = [expandBoot EXCEPT ![from] = NoBoots]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, promoting,
                   plannedTransfer, transferTarget, abortConfirmed, durableLog, commitLSN,
                   recovering, recoverAnchor, partitioned, reportVars,
                   needsCatchup>>

\* the fenced from proposes CmdTransferPrimary at the epoch, term and boot of
\* the table that it reads (Replica.runTransferTask).  the command goes into
\* the network and the proposer does not wait for it here.  the target boot
\* is the boot that the fence checked, so the table refuses the command after
\* the target restarts.  without the check, it is the boot that the table has
\* when from proposes.
ProposeTransfer(from) ==
    /\ plannedTransfer[from]
    /\ nodePrimary[from] = "none"
    /\ ~abortConfirmed[from]
    /\ ~partitioned[from]
    /\ IsPrimaryBootCurrent(from)
    /\ nodeTerm[from] = term
    /\ transferTarget[from] \in inSync
    /\ LET cmd == [from     |-> from,
                   to       |-> transferTarget[from],
                   epoch    |-> epoch,
                   term     |-> term,
                   fromBoot |-> localBoot[from],
                   toBoot   |-> IF Fix("NoTransferTargetCheck")
                                THEN transferTargetBoot[from]
                                ELSE nodeBoot[transferTarget[from]]]
       IN
        /\ cmd \notin transferCmds
        /\ transferCmds' = transferCmds \union {cmd}
    /\ UNCHANGED <<faultBudget, epoch, term, minCommittedTerm, primary,
                   primaryBoot, inSync, expanding, preBarrierInSync,
                   waitLeaseBeforeOpen, nodeBoot, now, localBoot, nodeTerm,
                   replVars, durableLog, commitLSN, recovering, recoverAnchor,
                   partitioned, reportVars, committed,
                   needsCatchup>>

\* the table applies one copy of a CmdTransferPrimary from the network.  it
\* checks only the command and the table, so a delayed or duplicated copy
\* applies whenever TransferCmdApplies is true.
CommitTransferPrimary(from, to) ==
    /\ term < MaxTerm
    /\ epoch < MaxEpoch
    /\ \E m \in transferCmds :
           /\ m.from = from
           /\ m.to = to
           /\ TransferCmdApplies(m)
    /\ preBarrierInSync' =
           IF minCommittedTerm = term \/ preBarrierInSync = {}
           THEN inSync
           ELSE preBarrierInSync
    /\ primary' = to
    /\ primaryBoot' = nodeBoot[to]
    /\ waitLeaseBeforeOpen' = FALSE
    /\ expanding' = {}
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ UNCHANGED <<faultBudget, minCommittedTerm, inSync, nodeBoot, now, localBoot,
                   nodeTerm, replVars, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed,
                   needsCatchup>>

\* the transfer fails before the fence.  from reopens if its lease is valid
\* (Replica.handleTransferPreFenceAbort).
AbortTransferPreFence(from) ==
    /\ plannedTransfer[from]
    /\ nodePrimary[from] = from
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = "none"]
    /\ serving' = [serving EXCEPT ![from] = now < localLeaseExpiry[from]]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, promoting,
                   abortConfirmed, localLeaseExpiry, openNotBefore, acked, expandBoot,
                   replCommit, durableLog, commitLSN, recovering,
                   recoverAnchor, partitioned, reportVars, committed, ackBoot,
                   transferTargetBoot, needsCatchup>>

\* the fenced transfer did not commit, or its result is not known.  from
\* proposes CmdConfirmTermBarrier at its own term (Replica.confirmTransferAbort).
\* the table applies it only while the row names from at that term with the
\* current boot.  the barrier of the term is already confirmed, so the command
\* changes only the epoch, and every CmdTransferPrimary in the network can no
\* longer apply.  when the result does not reach from, from stays fenced and
\* never restores, which is a behaviour where AbortTransfer does not happen.
ConfirmTransferAbort(from) ==
    /\ epoch < MaxEpoch
    /\ plannedTransfer[from]
    /\ nodePrimary[from] = "none"
    /\ ~abortConfirmed[from]
    /\ ~partitioned[from]
    /\ IsPrimaryBootCurrent(from)
    /\ nodeTerm[from] = term
    /\ minCommittedTerm' = Max2(minCommittedTerm, term)
    /\ preBarrierInSync' = {}
    /\ waitLeaseBeforeOpen' = FALSE
    /\ epoch' = epoch + 1
    /\ transferCmds' = {}
    /\ abortConfirmed' = [abortConfirmed EXCEPT ![from] = TRUE]
    /\ UNCHANGED <<faultBudget, term, primary, primaryBoot, inSync, expanding,
                   nodeBoot, now, localBoot, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, serving, promoting,
                   plannedTransfer, transferTarget, localLeaseExpiry,
                   openNotBefore, acked, expandBoot, replCommit, durableLog,
                   commitLSN, recovering, recoverAnchor, partitioned,
                   reportVars, committed, ackBoot,
                   transferTargetBoot, needsCatchup>>

\* the table applied the abort confirm and still lists from as the primary of
\* the term.  from restores as a closed, promoting primary at the same term
\* (Replica.handleTransferRejected).  its commit point stays at the point it
\* recorded when it fenced, and its engine takes that commit point.  with the
\* bug SkipAbortConfirm, from restores without the abort confirm.
AbortTransfer(from) ==
    /\ plannedTransfer[from]
    /\ nodePrimary[from] = "none"
    /\ abortConfirmed[from] \/ "SkipAbortConfirm" \in Bugs
    /\ ~partitioned[from]
    /\ IsPrimaryBootCurrent(from)
    /\ nodeTerm[from] = term
    /\ plannedTransfer' = [plannedTransfer EXCEPT ![from] = FALSE]
    /\ transferTarget' = [transferTarget EXCEPT ![from] = "none"]
    /\ abortConfirmed' = [abortConfirmed EXCEPT ![from] = FALSE]
    /\ nodePrimary' = [nodePrimary EXCEPT ![from] = from]
    /\ appliedInSync' = [appliedInSync EXCEPT ![from] = inSync]
    /\ appliedExpanding' = [appliedExpanding EXCEPT ![from] = expanding]
    /\ promoting' = [promoting EXCEPT ![from] = TRUE]
    /\ serving' = [serving EXCEPT ![from] = FALSE]
    /\ localLeaseExpiry' = [localLeaseExpiry EXCEPT ![from] = 0]
    /\ openNotBefore' = [openNotBefore EXCEPT ![from] = 0]
    /\ acked' = [acked EXCEPT ![from] = FreshAcks(from, inSync, replCommit[from])]
    /\ ackBoot' = [ackBoot EXCEPT ![from] = NoBoots]
    /\ transferTargetBoot' = [transferTargetBoot EXCEPT ![from] = 0]
    /\ commitLSN' = [commitLSN EXCEPT ![from] = Max2(@, replCommit[from])]
    /\ UNCHANGED <<faultBudget, tableVars, now, localBoot, nodeTerm, completedTerm, expandBoot,
                   replCommit, durableLog, recovering, recoverAnchor,
                   partitioned, reportVars, committed, needsCatchup>>

-----------------------------------------------------------------------------
\* safety specification

Tick == TickStep /\ UNCHANGED faultBudget
Crash(n) == CrashStep(n) /\ UNCHANGED faultBudget
DiskLoss(n) == DiskLossStep(n) /\ UNCHANGED faultBudget
TogglePartition(n) == TogglePartitionStep(n) /\ UNCHANGED faultBudget
PrepareTransfer(from, to) == PrepareTransferStep(from, to) /\ UNCHANGED faultBudget
BeginExpand(p, f) == BeginExpandStep(p, f) /\ UNCHANGED faultBudget

\* each area of Areas turns on the actions that start it.  the steps that
\* only continue an area, such as FenceTransfer or ExecRecoverTruncate, need
\* no switch.
ProtocolNext ==
    \/ Tick
    \/ On("crash") /\ \E n \in Nodes : Crash(n)
    \/ On("crash") /\ \E n \in Nodes : RegisterNode(n)
    \/ On("diskloss") /\ \E n \in Nodes : DiskLoss(n)
    \/ On("diskloss") /\ \E n \in Nodes : RegisterNode(n)
    \/ On("partition") /\ \E n \in Nodes : TogglePartition(n)
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p, f \in Nodes : AdvanceFollowerCommit(p, f)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitTo(p, idx)
    \/ \E p, f \in Nodes : HeartbeatAck(p, f)
    \/ On("truncate") /\ \E p, f \in Nodes : TruncateUnapplied(p, f)
    \/ On("truncate") /\ \E p, f \in Nodes : EnterRecovering(p, f)
    \/ \E f \in Nodes : ExecRecoverTruncate(f)
    \/ \E f \in Nodes : FinishRecover(f)
    \/ On("shrink") /\ \E p, f \in Nodes : ShrinkInSync(p, f)
    \/ On("catchup") /\ \E p, f \in Nodes : CatchupInstall(p, f)
    \/ On("expand") /\ \E p, f \in Nodes : RegisterExpanding(p, f)
    \/ On("expand") /\ \E p, f \in Nodes : BeginExpand(p, f)
    \/ On("expand") /\ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ On("expand") /\ \E p, f \in Nodes : AbortExpand(p, f)
    \/ On("elect") /\ \E c \in Nodes, newISR \in SUBSET Nodes : ElectPrimary(c, newISR)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ \E p \in Nodes : CompletePromotion(p)
    \/ On("promotefail") /\ \E p \in Nodes : PromotionFailed(p)
    \/ \E p \in Nodes : PromoteRefused(p)
    \/ On("transfer") /\ \E from, to \in Nodes : PrepareTransfer(from, to)
    \/ \E from \in Nodes : FenceTransfer(from)
    \/ \E from \in Nodes : ProposeTransfer(from)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : AbortTransferPreFence(from)
    \/ \E from \in Nodes : ConfirmTransferAbort(from)
    \/ \E from \in Nodes : AbortTransfer(from)

\* closedTerm is in memory, so a new process starts at 0.
KeepClosedTerm ==
    closedTerm' = [n \in Nodes |-> IF localBoot'[n] = localBoot[n] THEN closedTerm[n] ELSE 0]

Next ==
    \/ ProtocolNext /\ KeepClosedTerm
    \/ On("reopen") /\ \E n \in Nodes : ReopenStep(n) /\ UNCHANGED faultBudget

Spec == Init /\ [][Next]_vars

\* each table change and crash spends from a budget of MaxEpoch - 1, and each
\* data record spends from a budget of MaxEpoch.  MaxTime bounds the clock on
\* its own.  with MaxEpoch 5, failover then expand (4 table changes and 1
\* tick) and transfer then shrink then tick (3 table changes and 1 tick) are
\* both in reach.  StateStoreProtocol_Reach.cfg checks that.
StateConstraint ==
    /\ epoch <= MaxEpoch
    /\ Cardinality({n \in Nodes : partitioned[n]}) <= 1
    /\ Cardinality({n \in Nodes : closedTerm[n] > 0}) <= 1
    /\ Cardinality({n \in Nodes : localBoot[n] > 1}) <= 1
    /\ (epoch - 1) + Cardinality({n \in Nodes : localBoot[n] > 1 \/ closedTerm[n] > 0}) <= MaxEpoch - 1
    /\ (epoch - 1) + Cardinality({n \in Nodes : localBoot[n] > 1 \/ closedTerm[n] > 0})
       + Cardinality({r \in UNION {LogRecSet(durableLog[n]) : n \in Nodes} : ~r.isBarrier}) <= MaxEpoch

-----------------------------------------------------------------------------
\* liveness specification (finite faults and weak fairness on recovery)

Spend(A) == faultBudget > 0 /\ A /\ faultBudget' = faultBudget - 1

CausePartition(n) ==
    Spend(~partitioned[n] /\ TogglePartitionStep(n))

BudgetedCrash(n) == Spend(CrashStep(n))

\* one replica at a time loses its disk, and another InSync replica keeps
\* the committed records.  when the last such replica loses its disk, the
\* controller can elect no node and the shard stays without a primary.
BudgetedDiskLoss(n) ==
    /\ \A m \in Nodes : ~needsCatchup[m]
    /\ inSync \ {n} # {}
    /\ Spend(DiskLossStep(n))

BudgetedPrepareTransfer(from, to) == Spend(PrepareTransferStep(from, to))

BudgetedBeginExpand(p, f) == Spend(BeginExpandStep(p, f))

BudgetedTick == Spend(TickStep)

HealPartition(n) ==
    partitioned[n] /\ TogglePartition(n)

\* a tick that only serves a pending WaitLeaseBeforeOpen wait.
WaitLeaseTick ==
    /\ \E n \in Nodes : promoting[n] /\ now < openNotBefore[n]
    /\ Tick

\* the controller deposes a primary only when it is partitioned, rebooted, or
\* closed after a reopen.
LivenessElectPrimary(c, newISR) ==
    /\ partitioned[primary] \/ nodeBoot[primary] # primaryBoot \/ ClosedAt(primary)
    /\ ElectPrimary(c, newISR)

LivenessShrinkDeadPeer(p, f) ==
    /\ partitioned[f]
    /\ ShrinkInSync(p, f)

LivenessAbortDeadExpand(p, f) ==
    /\ partitioned[f] \/ expandBoot[p][f] # nodeBoot[f]
    /\ AbortExpand(p, f)

\* a planned transfer whose fence check fails times out before the fence
\* (Replica.handleTransferPreFenceAbort).
LivenessAbortBlockedTransfer(from) ==
    /\ ~FenceCheckOK(from)
    /\ AbortTransferPreFence(from)

\* p gets no ack from a latched follower and proposes a hard AckTimeout
\* shrink, also while p promotes (Controller.ProposeTimeoutShrink).  a
\* catchup needs an open primary, so without the shrink a new primary with a
\* latched InSync follower never commits its barrier.
LivenessShrinkLatchedPeer(p, f) ==
    /\ needsCatchup[f]
    /\ acked[p][f] < Len(durableLog[p])
    /\ ShrinkInSync(p, f)

\* a follower that latched NeedsCatchup runs a catchup until it installs.
LivenessCatchup(p, f) ==
    /\ needsCatchup[f]
    /\ CatchupInstall(p, f)

\* the primary takes a caught up replica outside InSync back through
\* Expanding.  only the disk loss configs need it, because only a replica
\* that lost its disk must come back.
LivenessRegisterRejoin(p, f) ==
    /\ On("diskloss")
    /\ f \notin inSync
    /\ RegisterExpanding(p, f)

\* the replicator checks an expand step only when an ack with the boot it
\* registered arrives.  an ack that the earlier process sent before a disk
\* loss can arrive once, and the next ack carries the new boot and aborts the
\* expand.  the liveness steps use only an ack of the current process, so a
\* stale ack cannot add and remove the replica until the epochs run out.
LivenessBeginRejoin(p, f) ==
    /\ On("diskloss")
    /\ ackBoot[p][f] = localBoot[f] \/ "RejoinOnStaleAck" \in Bugs
    /\ BeginExpand(p, f)

LivenessExpandInSync(p, f) ==
    /\ ackBoot[p][f] = localBoot[f] \/ "RejoinOnStaleAck" \in Bugs
    /\ CommitExpandInSync(p, f)

\* Areas turns the faults and the planned operations on, as in Next.
LivenessProtocolNext ==
    \/ On("partition") /\ \E n \in Nodes : CausePartition(n)
    \/ On("crash") /\ \E n \in Nodes : BudgetedCrash(n)
    \/ On("diskloss") /\ \E n \in Nodes : BudgetedDiskLoss(n)
    \/ On("transfer") /\ \E from, to \in Nodes : BudgetedPrepareTransfer(from, to)
    \/ On("expand") /\ \E p, f \in Nodes : BudgetedBeginExpand(p, f)
    \/ BudgetedTick
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E n \in Nodes : HealPartition(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E c \in Nodes, newISR \in SUBSET Nodes : LivenessElectPrimary(c, newISR)
    \/ \E from \in Nodes : FenceTransfer(from)
    \/ \E from \in Nodes : ProposeTransfer(from)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : ConfirmTransferAbort(from)
    \/ \E from \in Nodes : AbortTransfer(from)
    \/ \E p, f \in Nodes : RegisterExpanding(p, f)
    \/ \E p, f \in Nodes : LivenessExpandInSync(p, f)
    \/ \E p, f \in Nodes : LivenessAbortDeadExpand(p, f)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : TruncateUnapplied(p, f)
    \/ \E p, f \in Nodes : EnterRecovering(p, f)
    \/ \E f \in Nodes : ExecRecoverTruncate(f)
    \/ \E f \in Nodes : FinishRecover(f)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p, f \in Nodes : AdvanceFollowerCommit(p, f)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitTo(p, idx)
    \/ \E p, f \in Nodes : LivenessShrinkDeadPeer(p, f)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ \E p \in Nodes : CompletePromotion(p)
    \/ WaitLeaseTick
    \/ \E p, f \in Nodes : HeartbeatAck(p, f)
    \/ \E p \in Nodes : PromoteRefused(p)
    \/ \E from \in Nodes : LivenessAbortBlockedTransfer(from)
    \/ \E p, f \in Nodes : LivenessShrinkLatchedPeer(p, f)
    \/ \E p, f \in Nodes : LivenessCatchup(p, f)
    \/ \E p, f \in Nodes : LivenessRegisterRejoin(p, f)
    \/ \E p, f \in Nodes : LivenessBeginRejoin(p, f)

LivenessNext ==
    \/ LivenessProtocolNext /\ KeepClosedTerm
    \/ On("reopen") /\ \E n \in Nodes : Spend(ReopenStep(n))

\* no step of the protocol changes only closedTerm, so protocolVars is enough.
LivenessFairness ==
    /\ \A n \in Nodes : WF_protocolVars(HealPartition(n))
    /\ \A n \in Nodes : WF_protocolVars(RegisterNode(n))
    /\ \A n \in Nodes : WF_protocolVars(DeliverTable(n))
    /\ \A n \in Nodes : WF_protocolVars(SendReport(n))
    /\ WF_protocolVars(\E c \in Nodes, newISR \in SUBSET Nodes : LivenessElectPrimary(c, newISR))
    /\ \A from \in Nodes : WF_protocolVars(FenceTransfer(from))
    /\ \A from \in Nodes : WF_protocolVars(ProposeTransfer(from))
    /\ WF_protocolVars(\E from, to \in Nodes : CommitTransferPrimary(from, to))
    /\ \A from \in Nodes : WF_protocolVars(ConfirmTransferAbort(from))
    /\ \A from \in Nodes : WF_protocolVars(AbortTransfer(from))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessExpandInSync(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessAbortDeadExpand(p, f))
    /\ \A p \in Nodes : WF_protocolVars(PromoteAppendBarrier(p))
    /\ \A p, f \in Nodes : WF_protocolVars(TruncateUnapplied(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(EnterRecovering(p, f))
    \* FinishRecover can end the task before the truncate, so the truncate is
    \* enabled only now and then.  strong fairness says the task does not end
    \* that way forever.
    /\ \A f \in Nodes : SF_protocolVars(ExecRecoverTruncate(f))
    /\ \A f \in Nodes : WF_protocolVars(FinishRecover(f))
    /\ \A p, f \in Nodes : WF_protocolVars(ReplicateRecord(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(AdvanceFollowerCommit(p, f))
    /\ \A p \in Nodes : WF_protocolVars(\E idx \in 1..Len(durableLog[p]) : CommitTo(p, idx))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessShrinkDeadPeer(p, f))
    /\ \A p \in Nodes : WF_protocolVars(ConfirmTermBarrier(p))
    /\ \A p \in Nodes : WF_protocolVars(CompletePromotion(p))
    /\ WF_protocolVars(WaitLeaseTick)
    /\ \A p, f \in Nodes : WF_protocolVars(HeartbeatAck(p, f))
    /\ \A p \in Nodes : WF_protocolVars(PromoteRefused(p))
    /\ \A from \in Nodes : WF_protocolVars(LivenessAbortBlockedTransfer(from))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessShrinkLatchedPeer(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessCatchup(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessRegisterRejoin(p, f))
    /\ \A p, f \in Nodes : WF_protocolVars(LivenessBeginRejoin(p, f))

LivenessSpec == LivenessInit /\ [][LivenessNext]_vars /\ LivenessFairness

-----------------------------------------------------------------------------
\* safety invariants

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

\* a primary whose process restarted cannot act until a new term names its
\* new boot, so only the process that the table names must have the records.
LeaderCompleteness ==
    localBoot[primary] = primaryBoot =>
        \A rec \in committed : LogContains(durableLog[primary], rec)

NoCommittedRecordLost ==
    \A n \in Nodes :
        serving[n] =>
            \A rec \in committed : LogContains(durableLog[n], rec)

\* the engine commit point of a serving primary covers only final records.
LocalCommitSound ==
    \A n \in Nodes :
        /\ commitLSN[n] <= Len(durableLog[n])
        /\ serving[n] => \A i \in 1..commitLSN[n] : durableLog[n][i] \in committed

\* a node that the table can elect, now or after a fresh report.  an election
\* of a process that stopped names a primary that never acts.  a node that
\* latched NeedsCatchup reports it, and the controller skips it.
CouldElect(c) ==
    /\ localBoot[c] = nodeBoot[c]
    /\ ~needsCatchup[c]
    /\ \/ c \in inSync
       \/ minCommittedTerm < term /\ c \in preBarrierInSync
    /\ \/ reportedTerm[c] >= minCommittedTerm
       \/ LastTerm(durableLog[c]) >= minCommittedTerm

\* every record at or below the commit point of any node is in the log of
\* every node that the table can elect.  if a node commits a record that an
\* electable node does not have, the election of that node drops the record,
\* and the WAL of the first node refuses the truncate.
CommitOnEveryElectable ==
    \A n, c \in Nodes :
        CouldElect(c) =>
            \A i \in 1..commitLSN[n] : LogContains(durableLog[c], durableLog[n][i])

\* the protocol never asks a node to truncate below its commit point.  if it
\* did, the WAL would refuse and the node would need a full catchup.
NoTruncateBelowCommit ==
    \A n \in Nodes : recovering[n] => recoverAnchor[n] >= commitLSN[n]

\* a CmdTransferPrimary that the table can still apply comes from a proposer
\* that is not primary any more.  a restored primary that left a copy that
\* can apply in the network serves next to the target of that copy.
TransferCmdProposerFenced ==
    \A m \in transferCmds :
        TransferCmdApplies(m) => nodePrimary[m.from] # m.from

\* a serving primary has committed and applied its log at least through the
\* barrier of its own term (covering every record inherited from prior terms).
OpenCoversInherited ==
    \A n \in Nodes :
        serving[n] =>
            /\ HasTermBarrier(durableLog[n], nodeTerm[n])
            /\ commitLSN[n] >= BarrierIdx(durableLog[n], nodeTerm[n])

TableStructuralInvariants ==
    /\ epoch >= 1
    /\ term >= 1
    /\ inSync # {}
    /\ inSync \subseteq Nodes
    /\ primary \in inSync
    /\ expanding \subseteq Nodes
    /\ (expanding \cap inSync) = {}
    /\ (minCommittedTerm < term) => (expanding = {})
    /\ minCommittedTerm <= term
    /\ (minCommittedTerm = term) => (preBarrierInSync = {} /\ ~waitLeaseBeforeOpen)
    /\ \A n \in Nodes : nodeBoot[n] <= localBoot[n]
    /\ \A n \in Nodes : plannedTransfer[n] => (~serving[n] /\ ~promoting[n] /\ transferTarget[n] \in Nodes \ {n})
    /\ \A n \in Nodes : (plannedTransfer[n] /\ nodePrimary[n] # n) => localLeaseExpiry[n] = 0
    /\ \A n \in Nodes : (~plannedTransfer[n]) => (transferTarget[n] = "none")
    /\ \A n \in Nodes : recovering[n] => (~serving[n] /\ ~promoting[n] /\ localLeaseExpiry[n] = 0)
    /\ \A n \in Nodes : appliedExpanding[n] \subseteq Nodes
    /\ \A n \in Nodes : abortConfirmed[n] => (plannedTransfer[n] /\ nodePrimary[n] # n)
    /\ \A m \in transferCmds : m.epoch = epoch

-----------------------------------------------------------------------------
\* reachability checks.  StateStoreProtocol_Reach.cfg lists each one as an
\* invariant.  TLC must report a violation for each, which shows that the
\* bounds of the safety config reach the scenario.

\* an election that shrank InSync, the barrier confirm, then a full expand.
NotFailoverThenExpand ==
    ~(/\ term = 2
      /\ epoch >= 5
      /\ minCommittedTerm = term
      /\ inSync = Nodes
      /\ waitLeaseBeforeOpen = FALSE
      /\ \E n \in Nodes : localBoot[n] = 1 /\ LastTerm(durableLog[n]) = 2)

\* a term change, the barrier confirm and a shrink, after the clock ticked.
NotTransferShrinkTick ==
    ~(/\ term = 2
      /\ epoch = 4
      /\ minCommittedTerm = term
      /\ Cardinality(inSync) = 2
      /\ now >= 1)

\* a data record committed in term 2.
NotCommitAfterFailover ==
    ~(\E r \in committed : r.term = 2 /\ ~r.isBarrier)

\* a restore after a rejected transfer.
NotRestore ==
    ~(\E n \in Nodes : promoting[n] /\ minCommittedTerm = term /\ nodeTerm[n] = term)

\* a CmdTransferPrimary that can apply is in the network while its proposer
\* can still propose the abort confirm.  both orders of the race follow.
NotTransferRace ==
    ~(\E m \in transferCmds :
          /\ TransferCmdApplies(m)
          /\ plannedTransfer[m.from]
          /\ ~abortConfirmed[m.from]
          /\ nodeTerm[m.from] = term)

\* a restored primary that serves again at the term of its transfer.
NotReopenAfterAbort ==
    ~(\E n \in Nodes : serving[n] /\ term = 1 /\ minCommittedTerm = 1 /\ epoch = 2 /\ inSync = Nodes)

\* the table can elect a PreBarrierInSync member outside InSync, which is
\* the second pass of Controller.PlanElect.  it needs 3 terms, so check it
\* with the bounds of StateStoreProtocol_Commit.cfg.
NotPreBarrierElection ==
    ~(/\ term < MaxTerm
      /\ epoch < MaxEpoch
      /\ \E c \in preBarrierInSync \ inSync :
             ElectEligible(c) /\ ValidNewISR(c, {c}))

\* a rebooted follower outside InSync that has the log of the primary of
\* term 2 up to the commit point of that primary.
NotCatchupInstall ==
    ~(\E n \in Nodes :
          /\ n \notin inSync
          /\ localBoot[n] = 2
          /\ commitLSN[n] = Len(durableLog[n])
          /\ LastTerm(durableLog[n]) = 2)

-----------------------------------------------------------------------------
\* liveness properties

EventuallyServing ==
    <>(\E n \in Nodes : serving[n])

AlwaysRecoversToServing ==
    (\A n \in Nodes : ~serving[n]) ~> (\E n \in Nodes : serving[n])

\* a replica that restarts on an empty disk installs a catchup and is in
\* InSync again.
EmptyReplicaRejoins ==
    \A n \in Nodes : needsCatchup[n] ~> (~needsCatchup[n] /\ n \in inSync)

=============================================================================
