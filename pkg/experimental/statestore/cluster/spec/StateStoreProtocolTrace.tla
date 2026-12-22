------------------------ MODULE StateStoreProtocolTrace ------------------------
(*
 * the spec for everystate conform on traces of the real cluster.
 *
 * the recorder in trace_conformance_test.go observes every table command,
 * every crash and partition that the test injects, and each replica action
 * that a trace event reports at the exact step.  EnvSchedule in
 * ConformSchedule lists these scheduled actions in trace order.  a scheduled
 * action can happen only as the next entry of EnvSchedule, so everystate
 * spends its unlogged steps only on actions that the real system takes
 * without a trace event (reports, ticks, replication, commits, table
 * delivery, promotion steps, catchup installs, and the fence and the
 * proposal of a transfer).  this changes no behaviour that matches the trace,
 * because the trace has every scheduled action in it.
 *)
EXTENDS Naturals, Sequences, FiniteSets, ConformSchedule

CONSTANTS Nodes, RF, MaxTerm, MaxEpoch, MaxLSN, MaxBoot, LeaseTTL, MaxTime, MaxFaults,
          Areas, Bugs

VARIABLES
    epoch, term, minCommittedTerm, primary, primaryBoot, inSync, expanding,
    preBarrierInSync, waitLeaseBeforeOpen, nodeBoot, transferCmds, now,
    localBoot, closedTerm, nodeTerm, completedTerm, nodePrimary, appliedInSync, appliedExpanding,
    durableLog, commitLSN, replCommit, serving, promoting, recovering,
    recoverAnchor, plannedTransfer, transferTarget, abortConfirmed,
    localLeaseExpiry, openNotBefore, acked,
    expandBoot, partitioned, reportedTerm, reportedLSN, reportedBoot,
    committed, faultBudget, ackBoot, transferTargetBoot,
    needsCatchup,
    envIdx            \* number of scheduled actions taken

P == INSTANCE StateStoreProtocol

traceVars == <<P!vars, envIdx>>

Scheduled(name) ==
    /\ envIdx < Len(EnvSchedule)
    /\ EnvSchedule[envIdx + 1] = name
    /\ envIdx' = envIdx + 1
    /\ UNCHANGED closedTerm

\* the traces have no reopen, so closedTerm stays 0.
Free == UNCHANGED <<envIdx, closedTerm>>

HasLater(name) ==
    \E i \in (envIdx + 1)..Len(EnvSchedule) : EnvSchedule[i] = name

\* actions that no trace event reports.

\* exact time-translation quotient of P!Tick for LeaseTTL = 1: every lease and
\* open deadline is either 0 or now + 1, and every guard and invariant compares
\* only now < localLeaseExpiry[n] and now >= openNotBefore[n].  keeping now = 0
\* collapses tick-count duplicates without dropping or adding any behaviour
\* (each Tick lifts 1-to-1 to P!Tick by shifting now by +1).
Tick ==
    /\ LeaseTTL = 1
    /\ \E n \in Nodes : localLeaseExpiry[n] > 0 \/ openNotBefore[n] > 0
    /\ serving' = [n \in Nodes |-> FALSE]
    /\ localLeaseExpiry' = [n \in Nodes |-> 0]
    /\ openNotBefore' = [n \in Nodes |-> 0]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   expanding, preBarrierInSync, waitLeaseBeforeOpen, nodeBoot,
                   transferCmds, now, localBoot, closedTerm, nodeTerm, completedTerm, nodePrimary,
                   appliedInSync, appliedExpanding, promoting, plannedTransfer,
                   transferTarget, abortConfirmed, acked, expandBoot, replCommit,
                   durableLog, commitLSN, recovering, recoverAnchor, partitioned,
                   reportedTerm, reportedLSN, reportedBoot, committed, faultBudget,
                   ackBoot, transferTargetBoot, needsCatchup,
                   envIdx>>
DeliverTable(n) == P!DeliverTable(n) /\ Free
\* a report that only updates reportedLSN (never read) or updates reportedTerm/
\* reportedBoot when no ElectPrimary or PrepareTransfer remains changes no
\* observable state.
SendReport(n) ==
    /\ P!SendReport(n)
    /\ \/ <<nodeTerm', completedTerm', nodePrimary', appliedInSync', appliedExpanding',
            serving', promoting', plannedTransfer', transferTarget',
            abortConfirmed', localLeaseExpiry', openNotBefore',
            acked', expandBoot', replCommit', ackBoot', transferTargetBoot'>>
          # <<nodeTerm, completedTerm, nodePrimary, appliedInSync, appliedExpanding,
              serving, promoting, plannedTransfer, transferTarget,
              abortConfirmed, localLeaseExpiry, openNotBefore,
              acked, expandBoot, replCommit, ackBoot, transferTargetBoot>>
       \/ /\ HasLater("ElectPrimary") \/ HasLater("PrepareTransfer")
          /\ (reportedTerm'[n] # reportedTerm[n] \/ reportedBoot'[n] # reportedBoot[n])
    /\ Free
ClientWrite(p) == P!ClientWrite(p) /\ Free
PromoteAppendBarrier(p) == P!PromoteAppendBarrier(p) /\ Free
ReplicateRecord(p, f) == P!ReplicateRecord(p, f) /\ Free
AdvanceFollowerCommit(p, f) == P!AdvanceFollowerCommit(p, f) /\ Free
CommitTo(p, idx) == P!CommitTo(p, idx) /\ Free
HeartbeatAck(p, f) == P!HeartbeatAck(p, f) /\ Free
TruncateUnapplied(p, f) == P!TruncateUnapplied(p, f) /\ Free
ExecRecoverTruncate(f) == P!ExecRecoverTruncate(f) /\ Free
\* only one of the two paths that end the truncate task emits a trace event.
FinishRecover(f) == P!FinishRecover(f) /\ Free
\* expandBoot is read only by BeginExpand and CommitExpandInSync, which require
\* f \notin inSync and expandBoot[p][f] = nodeBoot[f].  when no expand remains
\* in EnvSchedule or f is in inSync / unregistered, RegisterExpanding changes
\* only unobserved state.
RegisterExpanding(p, f) ==
    /\ f \notin inSync
    /\ localBoot[f] = nodeBoot[f]
    /\ HasLater("BeginExpand") \/ HasLater("CommitExpandInSync")
    /\ P!RegisterExpanding(p, f)
    /\ Free
\* the recorder reads the WAL after a RecShardReset as the prefix of the
\* primary up to the reset LSN, followed by the records after it.
CatchupInstall(p, f) == P!CatchupInstall(p, f) /\ Free
CompletePromotion(p) == P!CompletePromotion(p) /\ Free
PromotionFailed(p) == P!PromotionFailed(p) /\ Free
PromoteRefused(p) == P!PromoteRefused(p) /\ Free
FenceTransfer(from) == P!FenceTransfer(from) /\ Free
ProposeTransfer(from) == P!ProposeTransfer(from) /\ Free

\* actions that the trace reports at the step.
Crash(n) == P!Crash(n) /\ Scheduled("Crash")
TogglePartition(n) == P!TogglePartition(n) /\ Scheduled("TogglePartition")
EnterRecovering(p, f) == P!EnterRecovering(p, f) /\ Scheduled("EnterRecovering")
RegisterNode(n) == P!RegisterNode(n) /\ Scheduled("RegisterNode")
ShrinkInSync(p, f) == P!ShrinkInSync(p, f) /\ Scheduled("ShrinkInSync")
BeginExpand(p, f) == P!BeginExpand(p, f) /\ Scheduled("BeginExpand")
CommitExpandInSync(p, f) == P!CommitExpandInSync(p, f) /\ Scheduled("CommitExpandInSync")
AbortExpand(p, f) == P!AbortExpand(p, f) /\ Scheduled("AbortExpand")
ElectPrimary(c, newISR) == P!ElectPrimary(c, newISR) /\ Scheduled("ElectPrimary")
ConfirmTermBarrier(p) == P!ConfirmTermBarrier(p) /\ Scheduled("ConfirmTermBarrier")
PrepareTransfer(from, to) == P!PrepareTransfer(from, to) /\ Scheduled("PrepareTransfer")
CommitTransferPrimary(from, to) == P!CommitTransferPrimary(from, to) /\ Scheduled("CommitTransferPrimary")
AbortTransferPreFence(from) == P!AbortTransferPreFence(from) /\ Scheduled("AbortTransferPreFence")
ConfirmTransferAbort(from) == P!ConfirmTransferAbort(from) /\ Scheduled("ConfirmTransferAbort")
AbortTransfer(from) == P!AbortTransfer(from) /\ Scheduled("AbortTransfer")

TraceInit == P!Init /\ envIdx = 0

TraceNext ==
    \/ Tick
    \/ \E n \in Nodes : Crash(n)
    \/ \E n \in Nodes : TogglePartition(n)
    \/ \E n \in Nodes : DeliverTable(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p \in Nodes : PromoteAppendBarrier(p)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E p, f \in Nodes : AdvanceFollowerCommit(p, f)
    \/ \E p \in Nodes : \E idx \in 1..Len(durableLog[p]) : CommitTo(p, idx)
    \/ \E p, f \in Nodes : HeartbeatAck(p, f)
    \/ \E p, f \in Nodes : TruncateUnapplied(p, f)
    \/ \E p, f \in Nodes : EnterRecovering(p, f)
    \/ \E f \in Nodes : ExecRecoverTruncate(f)
    \/ \E f \in Nodes : FinishRecover(f)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E p, f \in Nodes : ShrinkInSync(p, f)
    \/ \E p, f \in Nodes : CatchupInstall(p, f)
    \/ \E p, f \in Nodes : RegisterExpanding(p, f)
    \/ \E p, f \in Nodes : BeginExpand(p, f)
    \/ \E p, f \in Nodes : CommitExpandInSync(p, f)
    \/ \E p, f \in Nodes : AbortExpand(p, f)
    \/ \E c \in Nodes, newISR \in SUBSET Nodes : ElectPrimary(c, newISR)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ \E p \in Nodes : CompletePromotion(p)
    \/ \E p \in Nodes : PromotionFailed(p)
    \/ \E p \in Nodes : PromoteRefused(p)
    \/ \E from, to \in Nodes : PrepareTransfer(from, to)
    \/ \E from \in Nodes : FenceTransfer(from)
    \/ \E from \in Nodes : ProposeTransfer(from)
    \/ \E from, to \in Nodes : CommitTransferPrimary(from, to)
    \/ \E from \in Nodes : AbortTransferPreFence(from)
    \/ \E from \in Nodes : ConfirmTransferAbort(from)
    \/ \E from \in Nodes : AbortTransfer(from)

TraceSpec == TraceInit /\ [][TraceNext]_traceVars

AtMostOneServingPrimary == P!AtMostOneServingPrimary
ServingPrimaryMatchesTable == P!ServingPrimaryMatchesTable
LogMatching == P!LogMatching
LeaderCompleteness == P!LeaderCompleteness
NoCommittedRecordLost == P!NoCommittedRecordLost
LocalCommitSound == P!LocalCommitSound
NoTruncateBelowCommit == P!NoTruncateBelowCommit
TableStructuralInvariants == P!TableStructuralInvariants
TransferCmdProposerFenced == P!TransferCmdProposerFenced
CommitOnEveryElectable == P!CommitOnEveryElectable
=============================================================================
