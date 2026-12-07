------------------------------ MODULE ReplicatorPeer ------------------------------
(*
 * Per-peer replication state machine and follower apply protocol in
 * replicator.go, follower.go, catchup.go, table.go, and replica.go.
 *
 * Models one primary Replicator (pinned to PrimTerm = 2, with BarrierLSN = 2
 * separating inherited term-1 records from new-term records) and two peer
 * followers:
 *   - "f1": initially InSync, exercising pre-barrier writes,
 *           divergent uncommitted suffix detection (overlap + boundary hash),
 *           in-band truncation, restart, idle-follower commit heartbeat,
 *           full-overlap commit, delayed truncate, and wrong-term acks.
 *   - "f2": initially outside quorum (exercising catchup live streams,
 *           RegisterExpanding resetGen invalidation, tableExpanding commit
 *           quorum inclusion, unverified commit-heartbeat rejection,
 *           higher-term WAL rejection, and idle-shard dead-peer
 *           expand-readiness gating).
 * Also models the same-term CmdConfirmTermBarrier epoch bump on planned
 * transfer abort against a delayed CmdTransferPrimary.
 *
 * Log abstraction:
 *   Each log is a sequence of terms (index = LSN).  Because PrefixHash is a
 *   collision-free rolling hash over log[1..LSN], SubSeq(log, 1, k) models
 *   PrefixHash(k) exactly without hash collisions.
 *
 * Idle-follower commit heartbeat (replicator.go:1192-1209, 1323-1331,
 * 1624-1638; follower.go:873-918):
 *   SendCommitHeartbeat sends periodic empty heartbeats when primCommit > 0,
 *   carrying PrevLSN/PrevPrefixHash for anchorLSN = min(primCommit, ackedLSN).
 *   Follower.HandleBatch verifies PrevPrefixHash -> markVerifiedLocked ->
 *   commitLimitLocked = min(leaderCommit, verifiedLSN), and raises
 *   store.CommittedLSN() even when applied >= commitLimit > commit (a
 *   restarted follower on an idle shard).  BugNoIdleCommitHeartbeat disables this
 *   path and breaks liveness property IdleRestartedFollowerLearnsCommit.
 *
 * Future `everystate conform` trace mapping:
 *   Spec variable / action       -> Go struct / function
 *   primLog                      -> Tail / primary WAL shard records
 *   primCommit                   -> Replicator.committedLSN
 *   primEpoch                    -> ShardRow.Epoch (replicator.go / table.go)
 *   peer[p].inSync/tableExpanding-> peerState.inSync / peerState.tableExpanding
 *   peer[p].expanding/resetGen   -> peerState.expanding / peerState.resetGen
 *   peer[p].nextLSN/ackedLSN     -> peerState.nextLSN / peerState.ackedLSN
 *   peer[p].hasTrunc/truncLSN    -> peerState.hasPendingTruncate / pendingTruncateLSN
 *   fol[p].term/log              -> Follower.term / follower durable WAL records
 *   fol[p].applied/commit        -> Follower.appliedLSN / store.CommittedLSN()
 *   fol[p].verifiedTerm/LSN      -> Follower.verifiedTerm / Follower.verifiedLSN
 *   PrimaryAppend                -> Replicator.OnMutationWithLocalSync / SetHeadLSN
 *   SendBatch                    -> Replicator.sendOneBatch (non-empty)
 *   SendCommitHeartbeat          -> Replicator.sendCommitHeartbeat (empty)
 *   DeliverBatch                 -> Follower.HandleBatch
 *   DeliverAck                   -> Replicator.sendOneBatch / sendCommitHeartbeat ack path
 *   CatchupLiveAndReset          -> catchup live stream + Replicator.RegisterExpanding
 *   BeginExpand                  -> Replicator.UpdateMembers (tableExpanding = true)
 *   FollowerRestart              -> Follower.SyncFromStore after crash/restart
 *   AbortTransferConfirm         -> Replica.confirmTransferAbort -> applyConfirmTermBarrier
 *
 * each Bug* constant TRUE adds one wrong behaviour.
 * With every Bug* constant FALSE, everystate must exit 0.
 *   ReplicatorPeer.cfg            every Bug* constant FALSE (must pass, exit 0).
 *   ReplicatorPeer_Bug<Name>.cfg  one Bug* constant TRUE (must fail, exit 12 or 13).
 *
 * Run with everystate:
 *   everystate -workers auto -deadlock -config ReplicatorPeer.cfg ReplicatorPeer.tla
 *   everystate -workers auto -deadlock -config ReplicatorPeer_BugBoundarySkipsPrefixHash.cfg ReplicatorPeer.tla
 *   everystate conform -config ReplicatorPeer.cfg -trace <run.jsonl> ReplicatorPeer.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  MaxLSN,                      \* 3: LSN 1 (term 1), LSN 2 (term 2 barrier), LSN 3 (term 2 write)
  MaxTerm,                     \* 3: term 1 (old), term 2 (current primary), term 3 (newer WAL)
  MaxEpoch,                    \* 2: epoch 1 -> 2 on same-term CmdConfirmTermBarrier
  MaxResetGen,                 \* 2: peer resetGen generations across RegisterExpanding
  MaxFaults,                   \* 2: bound on injected faults/restarts/drops (CONSTRAINT Bounds)
  BugBoundarySkipsPrefixHash,  \* follower.go:939  boundary PrevPrefixHash check off
  BugTruncateKeepsAckCredit,   \* replicator.go:1283 tryScheduleTruncate keeps ackedLSN > anchor
  BugCommitPastVerifiedPrefix, \* follower.go:569  heartbeat commits without verifiedTerm/verifiedLSN
  BugCommitBelowBarrier,       \* replicator.go:1074 recomputeCommittedLocked ignores BarrierLSN
  BugTruncateRaisesCommit,     \* follower.go:837  TruncateToLSN raises follower commit to anchor
  BugTruncateBelowCommit,      \* follower.go:757  truncation permitted below persisted fol.commit
  BugAbortSkipsEpochBump,      \* replica.go:2949  transfer abort restores without same-term confirm epoch bump
  BugWrongTermAck,             \* replicator.go:1859 Replicator credits wrong-term ReplAck
  BugStaleTermBatch,           \* follower.go:739  Follower omits batch.Term < f.lastTerm check
  BugStaleResetGen,            \* replicator.go:1941 Replicator credits pre-resetGen ReplAck
  BugExpandingQuorum,          \* replicator.go:1036 tableExpanding peer excluded from commit quorum
  BugIdleExpandDeadPeer,       \* replicator.go:1619 idle shard fires OnExpandingReady without live probe ack
  BugOverlapMissesCommit,      \* follower.go:996  full-overlap non-empty batch omits SetCommittedLSN on restarted follower
  BugNoIdleCommitHeartbeat,    \* replicator.go:1627 / follower.go:905 idle-follower commit heartbeat / SetCommittedLSN off
  BugStaleSameTermTrunc,       \* follower.go:787  delayed same-term TruncateToLSN truncates records already written in batch.Term
  BugExpandRequiresHead        \* replicator.go:4092 checkExpandLocked requires ackedLSN >= headLSN instead of committedLSN

VARIABLES
  primLog,             \* primary WAL/Tail sequence of terms (index = LSN)
  primCommit,          \* Replicator.committedLSN
  primEpoch,           \* ShardRow.Epoch
  xferState,           \* "none" | "pending" | "aborted" | "stolen"
  peer,                \* [Peers -> per-peer Replicator peerState]
  fol,                 \* [Peers -> Follower + local store state]
  batchCh,             \* [Peers -> <<>> or <<BatchMsg>>]
  ackCh,               \* [Peers -> <<>> or <<AckMsg>>]
  dupTrunc,            \* <<>> or <<[p, msg]>>: one delayed duplicate truncate batch
  staleAck,            \* <<>> or <<[p, ack]>>: one delayed pre-resetGen / wrong-term ack
  faults,              \* count of fault/restart/drop/injection actions (bounded by MaxFaults)
  badStaleTerm,        \* ghost: follower accepted batch with term < fol.term \/ term < fol.lastTerm
  badTruncBelowCommit, \* ghost: follower truncated WAL below persisted fol.commit
  badOverlapCommit     \* ghost: restarted follower missed SetCommittedLSN on verified full-overlap batch

vars == <<primLog, primCommit, primEpoch, xferState,
          peer, fol, batchCh, ackCh, dupTrunc, staleAck, faults,
          badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

Peers == {"f1", "f2"}
PrimTerm == 2
BarrierLSN == 2

Min(a, b) == IF a < b THEN a ELSE b
Max(a, b) == IF a > b THEN a ELSE b

LastTerm(log) == IF Len(log) = 0 THEN 0 ELSE log[Len(log)]

PrefixMatches(l1, l2, k) ==
  /\ k <= Len(l1)
  /\ k <= Len(l2)
  /\ SubSeq(l1, 1, k) = SubSeq(l2, 1, k)

CommonAnchor(l1, l2) ==
  LET m == Min(Len(l1), Len(l2))
      cs == {k \in 0..m : SubSeq(l1, 1, k) = SubSeq(l2, 1, k)}
  IN CHOOSE k \in cs : \A j \in cs : j <= k

InQuorum(p) == peer[p].inSync \/ peer[p].tableExpanding

\* Replicator.recomputeCommittedLocked (replicator.go:1028-1124).
RecomputeCommit(pMap, logLen, curCommit) ==
  LET qPeers == {p \in Peers : pMap[p].inSync \/ (~BugExpandingQuorum /\ pMap[p].tableExpanding)}
      quorumMin == IF qPeers = {} THEN logLen
                   ELSE LET acks == {pMap[p].ackedLSN : p \in qPeers}
                        IN CHOOSE a \in acks : \A b \in acks : a <= b
      target == Min(logLen, quorumMin)
  IN IF target <= curCommit \/ (~BugCommitBelowBarrier /\ target < BarrierLSN)
     THEN curCommit
     ELSE target

InitPeer(inSync, nextLSN) ==
  [inSync         |-> inSync,
   expanding      |-> FALSE,
   tableExpanding |-> FALSE,
   liveAcked      |-> FALSE,
   expandReady    |-> FALSE,
   resetGen       |-> 1,
   nextLSN        |-> nextLSN,
   ackedLSN       |-> 0,
   sentCommit     |-> 0,
   hasTrunc       |-> FALSE,
   truncLSN       |-> 0]

InitFol ==
  [term         |-> 1,
   log          |-> <<1, 1>>,   \* LSN 1 matches primary; LSN 2 is divergent uncommitted term-1 suffix
   applied      |-> 2,
   commit       |-> 0,
   verifiedTerm |-> 0,
   verifiedLSN  |-> 0,
   alive        |-> TRUE]

Init ==
  /\ primLog = <<1, 2>>         \* LSN 1 inherited from term 1; LSN 2 is term-2 RecTermBarrier
  /\ primCommit = 0
  /\ primEpoch = 1
  /\ xferState = "none"
  /\ \E f1Next \in {1, 3} :
       peer = [p \in Peers |-> IF p = "f1" THEN InitPeer(TRUE, f1Next) ELSE InitPeer(FALSE, 1)]
  /\ fol      = [p \in Peers |-> InitFol]
  /\ batchCh  = [p \in Peers |-> <<>>]
  /\ ackCh    = [p \in Peers |-> <<>>]
  /\ dupTrunc = <<>>
  /\ staleAck = <<>>
  /\ faults = 0
  /\ badStaleTerm = FALSE
  /\ badTruncBelowCommit = FALSE
  /\ badOverlapCommit = FALSE

\* Bound concurrent in-flight RPCs to 1 peer at a time to keep state space
\* compact without hiding any per-peer or quorum interleaving.
NoOtherInFlight(p) ==
  \A q \in Peers : q # p => batchCh[q] = <<>> /\ ackCh[q] = <<>>

-----------------------------------------------------------------------------
\* 1. Primary write append (Replicator.OnMutationWithLocalSync / SetHeadLSN)

PrimaryAppend ==
  /\ xferState \notin {"pending", "stolen"}
  /\ Len(primLog) < MaxLSN
  /\ primLog' = Append(primLog, PrimTerm)
  /\ UNCHANGED <<primCommit, primEpoch, xferState,
                 peer, fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

-----------------------------------------------------------------------------
\* 2. Replicator send actions (sendOneBatch & sendCommitHeartbeat)

\* Replicator.sendOneBatch (replicator.go:1555-1725): non-empty record batch.
SendBatch(p) ==
  /\ batchCh[p] = <<>> /\ ackCh[p] = <<>>
  /\ NoOtherInFlight(p)
  /\ LET ps == peer[p]
     IN /\ ps.nextLSN <= Len(primLog)
        /\ \E endLSN \in {ps.nextLSN, Len(primLog)} :
             LET prevLSN == ps.nextLSN - 1
                 msg == [term         |-> PrimTerm,
                         gen          |-> ps.resetGen,
                         firstLSN     |-> ps.nextLSN,
                         lastLSN      |-> endLSN,
                         prevLSN      |-> prevLSN,
                         leaderCommit |-> primCommit,
                         hasTrunc     |-> ps.hasTrunc,
                         truncLSN     |-> ps.truncLSN]
             IN /\ batchCh' = [batchCh EXCEPT ![p] = <<msg>>]
                /\ dupTrunc' = IF p = "f1" /\ ps.hasTrunc /\ ps.truncLSN > 0 /\ dupTrunc = <<>>
                               THEN <<[p |-> p, msg |-> [msg EXCEPT !.firstLSN = 0, !.lastLSN = 0]]>>
                               ELSE dupTrunc
                /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                               peer, fol, ackCh, staleAck, faults,
                               badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Replicator.sendCommitHeartbeat (replicator.go:1296-1355, 1608-1639):
\* empty batch carrying LeaderCommittedLSN, optional TruncateToLSN, and
\* PrevLSN/PrevPrefixHash for anchorLSN = min(leaderCommitted, p.ackedLSN).
\* Models periodic idle commit heartbeats (replicator.go:1624-1638).
SendCommitHeartbeat(p) ==
  /\ batchCh[p] = <<>> /\ ackCh[p] = <<>>
  /\ NoOtherInFlight(p)
  /\ LET ps == peer[p]
         needCommitHB == primCommit > ps.sentCommit
         needExpandProbe == (ps.expanding \/ ps.tableExpanding) /\ ~ps.inSync /\ ~ps.liveAcked
         needIdleHB == ~BugNoIdleCommitHeartbeat /\ primCommit > 0 /\ ps.nextLSN > Len(primLog)
     IN /\ (needCommitHB \/ ps.hasTrunc \/ needExpandProbe \/ needIdleHB)
        /\ LET anchorLSN == Min(primCommit, ps.ackedLSN)
               msg == [term         |-> PrimTerm,
                       gen          |-> ps.resetGen,
                       firstLSN     |-> 0,
                       lastLSN      |-> 0,
                       prevLSN      |-> anchorLSN,
                       leaderCommit |-> primCommit,
                       hasTrunc     |-> ps.hasTrunc,
                       truncLSN     |-> ps.truncLSN]
           IN /\ batchCh' = [batchCh EXCEPT ![p] = <<msg>>]
              /\ dupTrunc' = IF p = "f1" /\ ps.hasTrunc /\ ps.truncLSN > 0 /\ dupTrunc = <<>>
                             THEN <<[p |-> p, msg |-> msg]>>
                             ELSE dupTrunc
              /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                             peer, fol, ackCh, staleAck, faults,
                             badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Network RPC timeout / loss of an in-flight batch or ack.
DropInFlight(p) ==
  /\ (batchCh[p] # <<>> \/ ackCh[p] # <<>>)
  /\ batchCh' = [batchCh EXCEPT ![p] = <<>>]
  /\ ackCh'   = [ackCh   EXCEPT ![p] = <<>>]
  /\ faults'  = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, fol, dupTrunc, staleAck,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

-----------------------------------------------------------------------------
\* 3. Follower batch handling (follower.go HandleBatch)

MarkVerified(f, t, lsn) ==
  LET base == IF t # f.verifiedTerm THEN 0 ELSE f.verifiedLSN
  IN [f EXCEPT !.verifiedTerm = t, !.verifiedLSN = Max(base, Min(lsn, Len(f.log)))]

\* commit limit (follower.go:569-574).
CommitLimit(f, bTerm, leaderCommit) ==
  IF BugCommitPastVerifiedPrefix THEN Min(leaderCommit, Len(f.log))
  ELSE IF f.verifiedTerm # bTerm THEN 0
       ELSE Min(leaderCommit, f.verifiedLSN)

\* Core follower HandleBatch transition returning [f, ack, bStale, bTrunc, bOverlap].
EvalHandleBatch(f0, msg) ==
  LET fLastTerm == LastTerm(f0.log)
      staleTermReject ==
        \/ msg.term < f0.term
        \/ (~BugStaleTermBatch /\ msg.term < fLastTerm)
      actuallyStale == msg.term < f0.term \/ msg.term < fLastTerm
      isEmpty == msg.firstLSN = 0
      recs == IF isEmpty THEN <<>> ELSE SubSeq(primLog, msg.firstLSN, msg.lastLSN)
      prevPrefix == IF msg.prevLSN = 0 THEN <<>> ELSE SubSeq(primLog, 1, msg.prevLSN)
      truncPrefix == IF msg.hasTrunc /\ msg.truncLSN > 0
                     THEN SubSeq(primLog, 1, msg.truncLSN) ELSE <<>>
      MkAck(ok, nt, anc, f) ==
        [term       |-> f.term,
         gen        |-> msg.gen,
         ok         |-> ok,
         lastSent   |-> msg.lastLSN,
         durableLSN |-> Len(f.log),
         sentCommit |-> msg.leaderCommit,
         hadTrunc   |-> msg.hasTrunc,
         needTrunc  |-> nt,
         anchorLSN  |-> anc]
  IN
  IF staleTermReject THEN
    [f |-> f0, ack |-> MkAck(FALSE, FALSE, 0, f0),
     bStale |-> FALSE, bTrunc |-> FALSE, bOverlap |-> FALSE]
  ELSE
    \* Step A: explicit in-band suffix truncation (follower.go:756-843).
    LET explicitTrunc     == msg.hasTrunc /\ msg.truncLSN > 0
        truncFailLeader   == explicitTrunc /\ msg.truncLSN < msg.leaderCommit
        truncFailExceed   == explicitTrunc /\ msg.truncLSN > Len(f0.log)
        truncFailAnchor   == explicitTrunc /\ msg.truncLSN <= Len(f0.log)
                             /\ ~PrefixMatches(f0.log, truncPrefix, msg.truncLSN)
        skipSameTermTrunc == explicitTrunc /\ msg.truncLSN < Len(f0.log)
                             /\ ~BugStaleSameTermTrunc
                             /\ (fLastTerm = msg.term \/ (f0.verifiedTerm = msg.term /\ f0.verifiedLSN > msg.truncLSN))
        didTrunc          == explicitTrunc /\ msg.truncLSN < Len(f0.log) /\ ~skipSameTermTrunc
        truncFailCommit   == didTrunc /\ ~BugTruncateBelowCommit /\ msg.truncLSN < f0.commit
    IN
    IF truncFailLeader \/ truncFailExceed \/ truncFailAnchor \/ truncFailCommit THEN
      [f |-> f0, ack |-> MkAck(FALSE, FALSE, 0, f0),
       bStale |-> actuallyStale, bTrunc |-> FALSE, bOverlap |-> FALSE]
    ELSE
      LET truncViolatedCommit == didTrunc /\ msg.truncLSN < f0.commit
          f1 == IF ~explicitTrunc THEN f0
                ELSE LET newLog == IF didTrunc THEN SubSeq(f0.log, 1, msg.truncLSN) ELSE f0.log
                         newApp == IF didTrunc THEN Min(f0.applied, msg.truncLSN) ELSE f0.applied
                         newCom == IF BugTruncateRaisesCommit THEN Max(f0.commit, msg.truncLSN) ELSE f0.commit
                     IN [f0 EXCEPT !.log = newLog, !.applied = newApp, !.commit = newCom,
                                   !.verifiedTerm = msg.term, !.verifiedLSN = msg.truncLSN]
      IN
      \* Step B: empty commit heartbeat (follower.go:873-918).
      IF isEmpty THEN
        LET f2 == [f1 EXCEPT !.term = Max(@, msg.term)]
            prevMatch == msg.prevLSN > 0 /\ PrefixMatches(f2.log, prevPrefix, msg.prevLSN)
            f3 == IF prevMatch THEN MarkVerified(f2, msg.term, msg.prevLSN) ELSE f2
            cLim == CommitLimit(f3, msg.term, msg.leaderCommit)
            newApp == Max(f3.applied, cLim)
            newCom == IF BugNoIdleCommitHeartbeat
                      THEN (IF cLim > f3.applied THEN Max(f3.commit, cLim) ELSE f3.commit)
                      ELSE Max(f3.commit, Min(cLim, newApp))
            f4 == [f3 EXCEPT !.applied = newApp, !.commit = newCom]
        IN [f |-> f4, ack |-> MkAck(TRUE, FALSE, 0, f4),
            bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> FALSE]
      ELSE
        \* Step C: non-empty batch contiguity, boundary hash, overlap, and append.
        LET dur == Len(f1.log) IN
        IF msg.firstLSN > dur + 1 THEN
          [f |-> f1, ack |-> MkAck(FALSE, FALSE, 0, f1),
           bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> FALSE]
        ELSE
          \* Boundary prefix-hash check at firstLSN == durableLSN + 1 (follower.go:939).
          IF ~BugBoundarySkipsPrefixHash /\ msg.firstLSN = dur + 1 /\ msg.prevLSN = dur /\ dur > 0
             /\ ~PrefixMatches(f1.log, prevPrefix, dur) THEN
            [f |-> f1, ack |-> MkAck(FALSE, TRUE, CommonAnchor(f1.log, primLog), f1),
             bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> FALSE]
          ELSE
            \* Overlap verification for records with LSN <= dur (follower.go:962-995).
            LET overlapCount == IF msg.firstLSN > dur THEN 0
                                ELSE Min(Len(recs), dur - msg.firstLSN + 1)
                overlapOK == \A i \in 1..overlapCount :
                               f1.log[msg.firstLSN + i - 1] = recs[i]
            IN
            IF overlapCount > 0 /\ ~overlapOK THEN
              [f |-> f1, ack |-> MkAck(FALSE, TRUE, CommonAnchor(f1.log, primLog), f1),
               bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> FALSE]
            ELSE
              LET f2 == IF overlapCount > 0
                        THEN MarkVerified(f1, msg.term, msg.firstLSN + overlapCount - 1)
                        ELSE f1
              IN
              \* Full-overlap non-empty batch (follower.go:996-1033).
              IF overlapCount = Len(recs) THEN
                LET f3 == [f2 EXCEPT !.term = Max(@, msg.term)]
                    cLim == CommitLimit(f3, msg.term, msg.leaderCommit)
                    newApp == Max(f3.applied, cLim)
                    missed == BugOverlapMissesCommit /\ cLim <= f3.applied /\ cLim > f3.commit
                    newCom == IF BugOverlapMissesCommit
                              THEN (IF cLim > f3.applied THEN Max(f3.commit, cLim) ELSE f3.commit)
                              ELSE Max(f3.commit, Min(cLim, newApp))
                    f4 == [f3 EXCEPT !.applied = newApp, !.commit = newCom]
                IN [f |-> f4, ack |-> MkAck(TRUE, FALSE, 0, f4),
                    bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> missed]
              ELSE
                \* Append non-overlapping suffix (follower.go:1034-1147).
                LET suffix == SubSeq(recs, overlapCount + 1, Len(recs))
                    newLog == f2.log \o suffix
                    cLim == Min(msg.leaderCommit, Len(newLog))
                    newApp == Max(f2.applied, cLim)
                    newCom == Max(f2.commit, Min(cLim, newApp))
                    f3 == [f2 EXCEPT !.log = newLog, !.applied = newApp, !.commit = newCom,
                                     !.term = Max(@, msg.term)]
                    f4 == MarkVerified(f3, msg.term, Len(newLog))
                IN [f |-> f4, ack |-> MkAck(TRUE, FALSE, 0, f4),
                    bStale |-> actuallyStale, bTrunc |-> truncViolatedCommit, bOverlap |-> FALSE]

DeliverBatch(p) ==
  /\ batchCh[p] # <<>>
  /\ fol[p].alive
  /\ LET res == EvalHandleBatch(fol[p], Head(batchCh[p]))
     IN /\ fol' = [fol EXCEPT ![p] = res.f]
        /\ batchCh' = [batchCh EXCEPT ![p] = <<>>]
        /\ ackCh'   = [ackCh   EXCEPT ![p] = <<res.ack>>]
        /\ badStaleTerm' = (badStaleTerm \/ res.bStale)
        /\ badTruncBelowCommit' = (badTruncBelowCommit \/ res.bTrunc)
        /\ badOverlapCommit' = (badOverlapCommit \/ res.bOverlap)
        /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                       peer, dupTrunc, staleAck, faults>>

\* Deliver a delayed duplicate of an earlier truncate batch (exercises
\* BugStaleSameTermTrunc when delivered at PrimTerm after term-2 records landed).
DeliverDupTrunc ==
  /\ dupTrunc # <<>>
  /\ LET item == Head(dupTrunc)
         p == item.p
     IN /\ fol[p].alive
        /\ LET res == EvalHandleBatch(fol[p], item.msg)
           IN /\ fol' = [fol EXCEPT ![p] = res.f]
              /\ dupTrunc' = <<>>
              /\ faults' = faults + 1
              /\ badStaleTerm' = (badStaleTerm \/ res.bStale)
              /\ badTruncBelowCommit' = (badTruncBelowCommit \/ res.bTrunc)
              /\ badOverlapCommit' = (badOverlapCommit \/ res.bOverlap)
              /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                             peer, batchCh, ackCh, staleAck>>

\* the WAL refuses a truncate below the committed LSN with
\* wal.ErrTruncateBelowCommitted.  so a higher-term (MaxTerm) truncate
\* instruction with anchor < fol.commit and LeaderCommittedLSN = 0 must fail.
DeliverHigherTermTruncBelowCommit ==
  /\ fol["f1"].alive
  /\ fol["f1"].commit > 1
  /\ LET msg == [term         |-> MaxTerm,
                 gen          |-> peer["f1"].resetGen,
                 firstLSN     |-> 0,
                 lastLSN      |-> 0,
                 prevLSN      |-> 0,
                 leaderCommit |-> 0,
                 hasTrunc     |-> TRUE,
                 truncLSN     |-> 1]
         res == EvalHandleBatch(fol["f1"], msg)
     IN /\ fol' = [fol EXCEPT !["f1"] = res.f]
        /\ badStaleTerm' = (badStaleTerm \/ res.bStale)
        /\ badTruncBelowCommit' = (badTruncBelowCommit \/ res.bTrunc)
        /\ badOverlapCommit' = (badOverlapCommit \/ res.bOverlap)
        /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                       peer, batchCh, ackCh, dupTrunc, staleAck, faults>>

-----------------------------------------------------------------------------
\* 4. Replicator ack handling (replicator.go:1400-1553, 1770-2033)

ApplyAckToPeer(ps, ack) ==
  IF ~BugStaleResetGen /\ ack.gen # ps.resetGen THEN ps
  ELSE IF ~ack.ok THEN
    IF ack.needTrunc /\ ack.anchorLSN >= primCommit THEN
      \* Replicator.tryScheduleTruncate (replicator.go:1262-1294).
      [ps EXCEPT !.hasTrunc   = TRUE,
                 !.truncLSN   = ack.anchorLSN,
                 !.nextLSN    = ack.anchorLSN + 1,
                 !.ackedLSN   = IF BugTruncateKeepsAckCredit THEN @ ELSE Min(@, ack.anchorLSN),
                 !.sentCommit = Min(@, ack.anchorLSN)]
    ELSE ps
  ELSE IF ~BugWrongTermAck /\ ack.term # 0 /\ ack.term # PrimTerm THEN ps
  ELSE
    LET isHB == ack.lastSent = 0
        credited == IF isHB THEN ps.ackedLSN ELSE Min(ack.lastSent, ack.durableLSN)
        newAcked == IF isHB THEN (IF (ps.expanding \/ ps.tableExpanding) /\ ack.durableLSN < ps.ackedLSN
                                  THEN ack.durableLSN ELSE ps.ackedLSN)
                    ELSE Max(ps.ackedLSN, credited)
        newNext == IF isHB THEN (IF (ps.expanding \/ ps.tableExpanding) /\ ack.durableLSN < ps.ackedLSN
                                 THEN ack.durableLSN + 1 ELSE ps.nextLSN)
                   ELSE IF ack.durableLSN < ack.lastSent THEN ack.durableLSN + 1
                   ELSE Max(ps.nextLSN, credited + 1)
        newLive == ps.liveAcked \/ ps.expanding \/ ps.tableExpanding
        \* checkExpandLocked (replicator.go): only fires after a live ack once
        \* the peer acks the current commit point (or live head with BugExpandRequiresHead).
        readyNow == ps.expandReady \/ (ps.tableExpanding /\ ~ps.inSync /\ newLive
                                       /\ newAcked >= primCommit
                                       /\ (~BugExpandRequiresHead \/ newAcked >= Len(primLog)))
    IN [ps EXCEPT !.hasTrunc    = IF ack.hadTrunc THEN FALSE ELSE @,
                  !.truncLSN    = IF ack.hadTrunc THEN 0     ELSE @,
                  !.ackedLSN    = newAcked,
                  !.nextLSN     = newNext,
                  !.sentCommit  = Max(@, ack.sentCommit),
                  !.liveAcked   = newLive,
                  !.expandReady = readyNow]

DeliverAck(p) ==
  /\ ackCh[p] # <<>>
  /\ LET ps2 == ApplyAckToPeer(peer[p], Head(ackCh[p]))
         pMap2 == [peer EXCEPT ![p] = ps2]
         c2 == RecomputeCommit(pMap2, Len(primLog), primCommit)
     IN /\ peer' = pMap2
        /\ primCommit' = c2
        /\ ackCh' = [ackCh EXCEPT ![p] = <<>>]
        /\ UNCHANGED <<primLog, primEpoch, xferState,
                       fol, batchCh, dupTrunc, staleAck, faults,
                       badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Deliver a delayed pre-resetGen or wrong-term ack from staleAck.
DeliverStaleAck ==
  /\ staleAck # <<>>
  /\ LET item == Head(staleAck)
         p == item.p
         ps2 == ApplyAckToPeer(peer[p], item.ack)
         pMap2 == [peer EXCEPT ![p] = ps2]
         c2 == RecomputeCommit(pMap2, Len(primLog), primCommit)
     IN /\ peer' = pMap2
        /\ primCommit' = c2
        /\ staleAck' = <<>>
        /\ UNCHANGED <<primLog, primEpoch, xferState,
                       fol, batchCh, ackCh, dupTrunc, faults,
                       badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

-----------------------------------------------------------------------------
\* 5. Catchup, RegisterExpanding, BeginExpand, and Expand-Readiness

\* Catchup live stream + RegisterExpanding("f2", fromLSN):
\*   - Unconditionally propagates primCommit on CatchupLiveBatch.
\*   - Installs committed snapshot snapLSN <= primCommit + live suffix up to liveEnd.
\*   - Bumps peer.resetGen (replicator.go:672), preserving any in-flight ack as
\*     staleAck to verify resetGen filtering (BugStaleResetGen).
CatchupLiveAndReset ==
  /\ ~peer["f2"].inSync /\ ~peer["f2"].tableExpanding
  /\ fol["f2"].alive
  /\ peer["f2"].resetGen < MaxResetGen
  /\ \E snapLSN \in {0, primCommit} :
     \E liveEnd \in {snapLSN, Len(primLog)} :
       LET savedStale == IF ackCh["f2"] # <<>>
                         THEN <<[p |-> "f2", ack |-> Head(ackCh["f2"])]>>
                         ELSE staleAck
           newLog == IF liveEnd = 0 THEN <<>> ELSE SubSeq(primLog, 1, liveEnd)
           newCom == Min(Max(snapLSN, primCommit), liveEnd)
           newApp == Max(snapLSN, newCom)
       IN /\ fol' = [fol EXCEPT !["f2"].log          = newLog,
                                !["f2"].term         = PrimTerm,
                                !["f2"].applied      = newApp,
                                !["f2"].commit       = newCom,
                                !["f2"].verifiedTerm = 0,
                                !["f2"].verifiedLSN  = 0]
          /\ peer' = [peer EXCEPT !["f2"].resetGen    = @ + 1,
                                  !["f2"].expanding   = TRUE,
                                  !["f2"].liveAcked   = FALSE,
                                  !["f2"].expandReady = FALSE,
                                  !["f2"].nextLSN     = liveEnd + 1,
                                  !["f2"].ackedLSN    = liveEnd,
                                  !["f2"].sentCommit  = 0,
                                  !["f2"].hasTrunc    = FALSE,
                                  !["f2"].truncLSN    = 0]
          /\ batchCh' = [batchCh EXCEPT !["f2"] = <<>>]
          /\ ackCh'   = [ackCh   EXCEPT !["f2"] = <<>>]
          /\ staleAck' = savedStale
          /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                         dupTrunc, faults, badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Coordinator commits CmdBeginExpand -> Replicator.UpdateMembers sets
\* tableExpanding = TRUE (replicator.go:607-613, 2070-2080).
BeginExpand ==
  /\ peer["f2"].expanding /\ ~peer["f2"].tableExpanding /\ ~peer["f2"].inSync
  /\ peer["f2"].liveAcked
  /\ peer["f2"].ackedLSN >= primCommit
  /\ peer' = [peer EXCEPT !["f2"].tableExpanding = TRUE,
                          !["f2"].liveAcked      = FALSE]
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* with BugIdleExpandDeadPeer, an idle shard fires OnExpandingReady without
\* waiting for a live probe ack.
IdleCheckExpandReady ==
  /\ BugIdleExpandDeadPeer
  /\ peer["f2"].tableExpanding /\ ~peer["f2"].inSync /\ ~peer["f2"].expandReady
  /\ peer["f2"].ackedLSN >= primCommit
  /\ (~BugExpandRequiresHead \/ peer["f2"].ackedLSN >= Len(primLog))
  /\ peer' = [peer EXCEPT !["f2"].expandReady = TRUE]
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

-----------------------------------------------------------------------------
\* 6. Faults, restarts, stale injections, and planned transfer abort

\* Follower crashes and restarts (Follower.SyncFromStore): WAL replay applies all
\* durable records in memory (applied = Len(log)), persisted commit stays at
\* fol.commit, and verifiedTerm/verifiedLSN reset to 0.
FollowerRestart(p) ==
  /\ fol[p].alive
  /\ (fol[p].verifiedTerm # 0 \/ fol[p].applied < Len(fol[p].log))
  /\ fol' = [fol EXCEPT ![p].applied      = Len(fol[p].log),
                        ![p].verifiedTerm = 0,
                        ![p].verifiedLSN  = 0]
  /\ faults' = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, batchCh, ackCh, dupTrunc, staleAck,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Peer "f2" becomes unreachable while tableExpanding (for BugIdleExpandDeadPeer).
PeerFail ==
  /\ fol["f2"].alive
  /\ peer["f2"].tableExpanding
  /\ fol' = [fol EXCEPT !["f2"].alive = FALSE]
  /\ faults' = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, batchCh, ackCh, dupTrunc, staleAck,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Uncommitted suffix truncation request from an in-sync follower that already
\* acked above primCommit (TestReplicatorDropsAckCreditAboveTruncateAnchor).
PeerRequestTruncate ==
  /\ batchCh["f1"] = <<>> /\ ackCh["f1"] = <<>>
  /\ NoOtherInFlight("f1")
  /\ primCommit > 0
  /\ peer["f1"].ackedLSN > primCommit
  /\ ~peer["f1"].hasTrunc
  /\ ackCh' = [ackCh EXCEPT !["f1"] =
                 <<[term       |-> PrimTerm,
                    gen        |-> peer["f1"].resetGen,
                    ok         |-> FALSE,
                    lastSent   |-> peer["f1"].ackedLSN,
                    durableLSN |-> Len(fol["f1"].log),
                    sentCommit |-> primCommit,
                    hadTrunc   |-> FALSE,
                    needTrunc  |-> TRUE,
                    anchorLSN  |-> primCommit]>>]
  /\ faults' = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, fol, batchCh, dupTrunc, staleAck,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Inject one stale wrong-term ReplAck (term = 1 # PrimTerm) into staleAck.
InjectWrongTermAck ==
  /\ staleAck = <<>>
  /\ peer["f1"].ackedLSN < Len(primLog)
  /\ staleAck' = <<[p |-> "f1",
                    ack |-> [term       |-> 1,
                             gen        |-> peer["f1"].resetGen,
                             ok         |-> TRUE,
                             lastSent   |-> Len(primLog),
                             durableLSN |-> Len(primLog),
                             sentCommit |-> 0,
                             hadTrunc   |-> FALSE,
                             needTrunc  |-> FALSE,
                             anchorLSN  |-> 0]]>>
  /\ faults' = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, fol, batchCh, ackCh, dupTrunc,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Non-quorum follower "f2" persists a higher-term (MaxTerm = 3) record in its
\* WAL before membership updates fol.term (fol.term < PrimTerm < fol.lastTerm,
\* exercising follower.go:739 / BugStaleTermBatch).
FollowerWALHigherTerm ==
  /\ ~InQuorum("f2")
  /\ fol["f2"].alive
  /\ fol["f2"].term < PrimTerm
  /\ LastTerm(fol["f2"].log) < MaxTerm
  /\ Len(fol["f2"].log) < MaxLSN
  /\ fol' = [fol EXCEPT !["f2"].log          = Append(@, MaxTerm),
                        !["f2"].verifiedTerm = 0,
                        !["f2"].verifiedLSN  = 0]
  /\ faults' = faults + 1
  /\ UNCHANGED <<primLog, primCommit, primEpoch, xferState,
                 peer, batchCh, ackCh, dupTrunc, staleAck,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* Planned primary transfer starts at epoch 1 (once barrier committed),
\* aborts via same-term CmdConfirmTermBarrier (bumping primEpoch), and a delayed
\* copy of the aborted CmdTransferPrimary(ExpectedEpoch = 1) arrives at the table.
StartPlannedTransfer ==
  /\ xferState = "none"
  /\ primCommit >= BarrierLSN
  /\ primEpoch = 1 /\ primEpoch < MaxEpoch
  /\ xferState' = "pending"
  /\ UNCHANGED <<primLog, primCommit, primEpoch, peer, fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

AbortTransferConfirm ==
  /\ xferState = "pending"
  /\ xferState' = "aborted"
  /\ primEpoch' = IF BugAbortSkipsEpochBump THEN primEpoch ELSE primEpoch + 1
  /\ UNCHANGED <<primLog, primCommit, peer, fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

DeliverDelayedTransfer ==
  /\ xferState = "aborted"
  /\ primEpoch = 1
  /\ xferState' = "stolen"
  /\ UNCHANGED <<primLog, primCommit, primEpoch, peer, fol, batchCh, ackCh, dupTrunc, staleAck, faults,
                 badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

-----------------------------------------------------------------------------
Next ==
  \/ PrimaryAppend
  \/ \E p \in Peers :
       \/ SendBatch(p)
       \/ SendCommitHeartbeat(p)
       \/ DropInFlight(p)
       \/ DeliverBatch(p)
       \/ DeliverAck(p)
       \/ FollowerRestart(p)
  \/ DeliverDupTrunc
  \/ DeliverHigherTermTruncBelowCommit
  \/ DeliverStaleAck
  \/ CatchupLiveAndReset
  \/ BeginExpand
  \/ IdleCheckExpandReady
  \/ PeerFail
  \/ PeerRequestTruncate
  \/ InjectWrongTermAck
  \/ FollowerWALHigherTerm
  \/ StartPlannedTransfer
  \/ AbortTransferConfirm
  \/ DeliverDelayedTransfer

Spec == Init /\ [][Next]_vars

Bounds == faults <= MaxFaults

-----------------------------------------------------------------------------
\* Liveness specification for idle-follower commit heartbeats.
\* Starts from an idle committed shard where "f1" restarted with applied = 2
\* above its persisted commit = 0 (and verifiedTerm = 0, sentCommit = 2).
\* Under weak fairness on heartbeat send/deliver/ack, "f1" must eventually
\* advance fol["f1"].commit to primCommit (= 2).

InitIdleRestart ==
  /\ primLog = <<1, 2>>
  /\ primCommit = 2
  /\ primEpoch = 1
  /\ xferState = "none"
  /\ peer = [p \in Peers |->
               IF p = "f1"
               THEN [inSync |-> TRUE, expanding |-> FALSE, tableExpanding |-> FALSE,
                     liveAcked |-> TRUE, expandReady |-> FALSE, resetGen |-> 1,
                     nextLSN |-> 3, ackedLSN |-> 2, sentCommit |-> 2,
                     hasTrunc |-> FALSE, truncLSN |-> 0]
               ELSE InitPeer(FALSE, 1)]
  /\ fol = [p \in Peers |->
              IF p = "f1"
              THEN [term |-> PrimTerm, log |-> <<1, 2>>, applied |-> 2, commit |-> 0,
                    verifiedTerm |-> 0, verifiedLSN |-> 0, alive |-> TRUE]
              ELSE InitFol]
  /\ batchCh  = [p \in Peers |-> <<>>]
  /\ ackCh    = [p \in Peers |-> <<>>]
  /\ dupTrunc = <<>>
  /\ staleAck = <<>>
  /\ faults = 0
  /\ badStaleTerm = FALSE
  /\ badTruncBelowCommit = FALSE
  /\ badOverlapCommit = FALSE

NextIdle ==
  \/ SendCommitHeartbeat("f1")
  \/ DeliverBatch("f1")
  \/ DeliverAck("f1")

IdleLivenessSpec ==
  /\ InitIdleRestart
  /\ [][NextIdle]_vars
  /\ WF_vars(SendCommitHeartbeat("f1"))
  /\ WF_vars(DeliverBatch("f1"))
  /\ WF_vars(DeliverAck("f1"))

IdleRestartedFollowerLearnsCommit ==
  <>(fol["f1"].commit = primCommit)

-----------------------------------------------------------------------------
\* Dedicated continuous-write expansion liveness sub-spec.
\* Models a busy primary where an uncommitted write is always staged while
\* each replication batch to tableExpanding peer "f2" is in flight, so
\* Len(primLog) stays one record ahead of f2's ackedLSN across every RTT.
\* Under BugExpandRequiresHead = FALSE, f2 becomes expandReady after acking
\* the commit point; under BugExpandRequiresHead = TRUE, f2 starves forever.

InitExpandContinuous ==
  /\ primLog = <<1, 2, 2>>
  /\ primCommit = 2
  /\ primEpoch = 1
  /\ xferState = "none"
  /\ peer = [p \in Peers |->
               IF p = "f1"
               THEN [inSync |-> TRUE, expanding |-> FALSE, tableExpanding |-> FALSE,
                     liveAcked |-> TRUE, expandReady |-> FALSE, resetGen |-> 1,
                     nextLSN |-> 4, ackedLSN |-> 3, sentCommit |-> 2,
                     hasTrunc |-> FALSE, truncLSN |-> 0]
               ELSE [inSync |-> FALSE, expanding |-> TRUE, tableExpanding |-> TRUE,
                     liveAcked |-> FALSE, expandReady |-> FALSE, resetGen |-> 1,
                     nextLSN |-> 3, ackedLSN |-> 2, sentCommit |-> 2,
                     hasTrunc |-> FALSE, truncLSN |-> 0]]
  /\ fol = [p \in Peers |->
              IF p = "f1"
              THEN [term |-> PrimTerm, log |-> <<1, 2, 2>>, applied |-> 3, commit |-> 2,
                    verifiedTerm |-> PrimTerm, verifiedLSN |-> 3, alive |-> TRUE]
              ELSE [term |-> PrimTerm, log |-> <<1, 2>>, applied |-> 2, commit |-> 2,
                    verifiedTerm |-> PrimTerm, verifiedLSN |-> 2, alive |-> TRUE]]
  /\ batchCh  = [p \in Peers |-> <<>>]
  /\ ackCh    = [p \in Peers |-> <<>>]
  /\ dupTrunc = <<>>
  /\ staleAck = <<>>
  /\ faults = 0
  /\ badStaleTerm = FALSE
  /\ badTruncBelowCommit = FALSE
  /\ badOverlapCommit = FALSE

\* Send LSN 3 to f2 while a concurrent client write stages uncommitted LSN 4
\* on the primary during the batch RTT.
SendContinuousExpandBatch ==
  /\ ~peer["f2"].expandReady
  /\ batchCh["f2"] = <<>> /\ ackCh["f2"] = <<>>
  /\ Len(primLog) = 3 /\ peer["f2"].nextLSN = 3
  /\ LET msg == [term         |-> PrimTerm,
                 gen          |-> peer["f2"].resetGen,
                 firstLSN     |-> 3,
                 lastLSN      |-> 3,
                 prevLSN      |-> 2,
                 leaderCommit |-> primCommit,
                 hasTrunc     |-> FALSE,
                 truncLSN     |-> 0]
     IN /\ primLog' = Append(primLog, PrimTerm)
        /\ batchCh' = [batchCh EXCEPT !["f2"] = <<msg>>]
        /\ UNCHANGED <<primCommit, primEpoch, xferState, peer, fol, ackCh,
                       dupTrunc, staleAck, faults,
                       badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

\* If f2 acked LSN 3 (advancing primCommit to 3) without becoming expandReady,
\* slide the window back by 1 LSN to model the next RTT with another fresh write.
ShiftContinuousExpandWindow ==
  /\ ~peer["f2"].expandReady
  /\ batchCh["f2"] = <<>> /\ ackCh["f2"] = <<>>
  /\ Len(primLog) = 4 /\ peer["f2"].ackedLSN = 3 /\ primCommit = 3
  /\ primLog' = <<1, 2, 2>>
  /\ primCommit' = 2
  /\ peer' = [peer EXCEPT !["f2"].nextLSN    = 3,
                          !["f2"].ackedLSN   = 2,
                          !["f2"].sentCommit = 2]
  /\ fol' = [fol EXCEPT !["f2"].log         = <<1, 2>>,
                        !["f2"].applied     = 2,
                        !["f2"].commit      = 2,
                        !["f2"].verifiedLSN = 2]
  /\ UNCHANGED <<primEpoch, xferState, batchCh, ackCh, dupTrunc, staleAck,
                 faults, badStaleTerm, badTruncBelowCommit, badOverlapCommit>>

NextExpandContinuous ==
  \/ SendContinuousExpandBatch
  \/ DeliverBatch("f2")
  \/ DeliverAck("f2")
  \/ ShiftContinuousExpandWindow
  \/ (peer["f2"].expandReady /\ UNCHANGED vars)

ExpandContinuousLivenessSpec ==
  /\ InitExpandContinuous
  /\ [][NextExpandContinuous]_vars
  /\ WF_vars(SendContinuousExpandBatch)
  /\ WF_vars(DeliverBatch("f2"))
  /\ WF_vars(DeliverAck("f2"))
  /\ WF_vars(ShiftContinuousExpandWindow)

EventuallyExpandReady ==
  <>peer["f2"].expandReady

-----------------------------------------------------------------------------
\* Safety invariants.

CommitQuorumSound ==
  /\ primCommit <= Len(primLog)
  /\ \A p \in Peers : InQuorum(p) => PrefixMatches(fol[p].log, primLog, primCommit)

NoCommitBeforeBarrier ==
  primCommit = 0 \/ primCommit >= BarrierLSN

FollowerCommitMatchesPrimary ==
  \A p \in Peers :
    /\ fol[p].commit <= primCommit
    /\ PrefixMatches(fol[p].log, primLog, fol[p].commit)

NoTruncateBelowCommit ==
  /\ ~badTruncBelowCommit
  /\ \A p \in Peers : fol[p].commit <= Len(fol[p].log)

VerifiedPrefixSound ==
  \A p \in Peers :
    fol[p].verifiedTerm = PrimTerm => PrefixMatches(fol[p].log, primLog, fol[p].verifiedLSN)

AckedPrefixSound ==
  \A p \in Peers :
    /\ peer[p].ackedLSN <= Len(primLog)
    /\ PrefixMatches(fol[p].log, primLog, peer[p].ackedLSN)

TruncateDropsAckCredit ==
  \A p \in Peers : peer[p].hasTrunc => peer[p].ackedLSN <= peer[p].truncLSN

NoStaleTermAccept == ~badStaleTerm

NoDeadPeerExpandReady == peer["f2"].expandReady => peer["f2"].liveAcked

NoDelayedTransferAfterAbort == xferState # "stolen"

OverlapCommitUpdated == ~badOverlapCommit

=============================================================================
