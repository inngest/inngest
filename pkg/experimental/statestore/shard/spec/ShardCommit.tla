----------------------------- MODULE ShardCommit -----------------------------
(*
 * Commit, replication, truncation, term barrier, fencing, and unfencing model
 * for the shared statestore shard runtime (Stage 1.1).
 *
 * Covers non-atomic sequences N1 (primary write up to ack), N2 (commit
 * persistence and writes outside the WAL), N3 (follower batch AppendReplicated
 * vs AdvanceCommit with verified prefix tracking and budget rejection),
 * N4 (truncate with stageGen and resetGen bump), N5 (term barrier with prior
 * WAL flush), N6 (fence draining stagers and preserving staged records), and
 * N7 (unfence setting replica-only before clearing fenced).
 *
 * Also models the durable uncommitted suffix above C up to D (including a
 * crash between PersistCommit and Apply).
 *
 * Assume-Guarantee Contract (checked by TestSpecAssumptionsAreProved):
 *
 *   Assumptions USED in this module (guarding abstract environment actions):
 *     - AssumeAppliedIsCompletePrefix
 *         Proved in: ShardApply.tla (AppliedIsCompletePrefix)
 *     - AssumeRecordLeavesOnlyWhenAppliedTruncatedOrReset
 *         Proved in: ShardApply.tla (RecordLeavesOnlyWhenAppliedTruncatedOrReset)
 *     - AssumeFloorNeverAboveCheckpoint
 *         Proved in: ShardInstall.tla (FloorNeverAboveCheckpoint)
 *     - AssumeReplayStartNeverAboveCheckpoint
 *         Proved in: ShardInstall.tla (ReplayStartNeverAboveCheckpoint)
 *     - AssumeResetClearsStagedAndResume
 *         Proved in: ShardInstall.tla (ResetClearsStagedAndResume)
 *
 *   Guarantees PROVED in this module (checked in ShardCommit.cfg INVARIANTS):
 *     - LSNOrderInv
 *         Used in: ShardApply.tla, ShardInstall.tla
 *     - TruncateNeverBelowPersistedCommit
 *         Used in: ShardApply.tla
 *     - CommitOnlyDecreasesByTruncate
 *         Used in: ShardApply.tla
 *     - FenceKeepsStagedRecords
 *         Used in: ShardApply.tla, ShardInstall.tla
 *
 *   NoStageAfterFence is checked here, and no other module assumes it.
 *
 * Cross-directory sharing: cluster/spec/ and queue/spec/ reference this module
 * via relative symlinks to ../../shard/spec/ShardCommit.tla.
 *
 * Model check (positive safety, with the deadlock check on):
 *   everystate -workers 12 -config ShardCommit.cfg ShardCommit.tla
 *
 * Bug check (must fail with EXPECT invariant/property):
 *   scripts/check-tla-bug.sh everystate 12 ShardCommit_Bug<Name>.cfg ShardCommit.tla
 *
 * the only legal end state is Finished.  the shard is fenced and waits for a
 * snapshot install, and the stageGen bound forbids EnvSnapshotReset.
 *)
EXTENDS Naturals, Sequences, FiniteSets, ShardLSN

CONSTANTS
    LSNBound,                              \* Maximum WAL length / LSN bound
    MaxTerm,                               \* Maximum replication term
    MaxGen,                                \* Maximum stageGen / resetGen / snapshot-reset bound
    StagedBudget,                          \* Follower staged record budget (N3)
    VisibilityMode,                        \* "overlay" (KV) or "applied" (Queue/Idem/Runs)
    InitRoles,                             \* Subset of {"primary", "follower"} for Init
    BufferedPrimaryWAL,                    \* TRUE on RF>=2 buffered primary (WALDelay > 0, !IsAutoSync); FALSE otherwise
    \* Bug injection switches (all FALSE in the intended design):
    BugCommitAboveDurable,                 \* N1: Q_decided allows S instead of D (when ~BufferedPrimaryWAL)
    BugAckBeforeVisible,                   \* N1: ack before read visibility rule is met
    BugForwardCommitBeforeTermConfirm,     \* N1: C forwarded before term confirmation
    BugWakeWaitersBeforeStoreCommit,       \* N1: Q_published wakes waiters before C published
    BugWriteOutsideWALBeforePersist,       \* N2: write outside WAL (K) before P covers it
    BugFollowerAckBeforeDurable,           \* N3: follower acks S before local fsync D
    BugRejectWithoutVerifiedCommitAdvance, \* N3: budget reject skips AdvanceCommit (liveness)
    BugRejectAdvancesUnverifiedCommit,     \* N3: budget reject advances unverified commit (safety)
    BugTruncateWithoutGenBump,             \* N4: truncate omits stageGen and resetGen bump
    BugTruncateKeepsStaged,                \* N4: truncate leaves staged records above anchor
    BugBarrierWithoutFlush,                \* N5: term barrier appended before WAL flush
    BugFenceSkipsStagerDrain,              \* N6: fence completes while stagers still in flight
    BugFenceDropsStaged,                   \* N6: fence drops uncommitted staged records
    BugUnfenceBeforeReplicaOnly,           \* N7: follower unfence clears fenced before replicaOnly
    BugRecoverWrongInitialFloor,           \* Decision 2: recovery sets F = 0 (when R>0) or 1 (when R=0) instead of ExpectedRecoveryFloor(K, R)
    BugForgetZeroesDiskFacts,              \* Decision 2: ForgetShard zeroes on-disk P
    BugForgetZeroesReplayStart             \* Decision 2: ForgetShard zeroes on-disk R

VARIABLES
    role,                    \* "primary" or "follower"
    term,                    \* Current shard replication term
    fenced,                  \* Atomic fenced flag (blocks new primary writes)
    fenceState,              \* "open" | "draining" | "fenced"
    replicaOnly,             \* Atomic replica-only flag (blocks primary writes on follower)
    unfencePhase,            \* "none" | "follower_replica_only" | "follower_unfence_early"
    stageGen,                \* Monotonic stage generation (bumped on fence, truncate, barrier)
    resetGen,                \* Monotonic reset generation (bumped on truncate)
    inFlightStagers,         \* Count of primary stagers past the !fenced check (0..1)
    stagedWhileFenced,       \* TRUE if a record finished staging after Fence completed
    wal,                     \* Sequence of WAL records [kind, id]; Len(wal) is S
    D,                       \* Durable LSN (local fsync)
    qDecided,                \* Q_decided under Replicator.mu (primary)
    qPublished,              \* Q_published waiter-visible Replicator.committedLSN (primary)
    C,                       \* Store committed LSN
    committedFloor,          \* Monotonicity tracker for C outside crash/reset
    A,                       \* Applied LSN (advanced by EnvApply under assumptions)
    P,                       \* Persisted committed LSN (synced WAL batch or wal.ckpt)
    K,                       \* Checkpoint LSN (engine state outside WAL)
    R,                       \* Replay start in wal.ckpt (0 = none written)
    F,                       \* In-memory reclaim floor
    staged,                  \* [1..LSNBound -> BOOLEAN]: presence in staged queue
    peerDurable,             \* In-sync peer acked durable LSN (primary)
    peerTerm,                \* Term in which peerDurable was acknowledged (0 = none)
    leaseValid,              \* Primary lease validity flag
    termBarrierLSN,          \* LSN of current term barrier (0 if none)
    termBarrierPrevDurable,  \* Durable LSN D observed when term barrier was appended
    termConfirmed,           \* the coordinator has confirmed the term barrier
    commitForwardEnabled,    \* TRUE once term confirmed and promotion drain done
    barrierFlushed,          \* TRUE after FlushForBarrier completed with no newer stage
    leaderTerm,              \* Leader term observed by follower
    leaderCommit,            \* Leader committed LSN observed by follower
    verifiedTerm,            \* Follower prefix-verified term (0 = unverified)
    verifiedLSN,             \* Follower prefix-verified durable LSN in verifiedTerm
    followerAckedLSN,        \* Highest LSN acked by follower to leader
    maxVerifiedCommit,       \* Reference bound: highest validly verified commit LSN
    truncTarget,             \* NoTruncate when idle; 0..LSNBound between StartTruncate and FinishTruncate
    commitBeforeTruncate,    \* C captured at StartTruncate (0 when idle)
    truncatedIDs,            \* Set of StagedRecordID dropped by truncation
    acked,                   \* Set of StagedRecordID acked since last crash/reset
    ackedDurable,            \* Set of StagedRecordID ever acked since last reset
    installMarker,           \* Durable install marker (managed by Install env actions)
    needsCatchup,            \* Catch-up latch blocking unfence until snapshot install
    walRegistered,           \* Whether shard is registered with NodeWALCoordinator
    persistedFloor,          \* On-disk P floor outside snapshot reset (Decision 2)
    replayStartFloor,        \* On-disk R floor outside snapshot reset/truncate (Decision 2)
    recoveredFloorBad,       \* TRUE iff CrashAndRecover set F /= ExpectedRecoveryFloor(K, R)
    snapshotResets,          \* Total snapshot installs across crashes (bounded by MaxGen)
    peerWAL                  \* Durable peer log prefix (populated only when BufferedPrimaryWAL = TRUE)

vars == <<
    role, term, fenced, fenceState, replicaOnly, unfencePhase,
    stageGen, resetGen, inFlightStagers, stagedWhileFenced,
    wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
    staged, peerDurable, peerTerm, leaseValid,
    termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
    leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
    truncTarget, commitBeforeTruncate, truncatedIDs,
    acked, ackedDurable, installMarker, needsCatchup, walRegistered,
    persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
>>

-----------------------------------------------------------------------------
\* Derived watermarks and helpers.

S == Len(wal)
LSNs == 1..LSNBound
NoTruncate == LSNBound + 1
EmptyStaged == [l \in LSNs |-> FALSE]

MinNonTruncatableLSN ==
    MaxLSN(C, MaxLSN(P, MaxLSN(A, K)))

StagedCount ==
    Cardinality({l \in LSNs : staged[l]})

BudgetFull ==
    StagedCount >= StagedBudget

\* Visibility rule parameterized by VisibilityMode:
\*   "overlay": KV reads observe committed writes from the committed overlay (C)
\*   "applied": Queue, idempotency, and runs observe committed writes after apply (A)
IsVisible(lsn) ==
    CASE VisibilityMode = "overlay" -> lsn <= C
      [] VisibilityMode = "applied" -> lsn <= A

VisibleReadLSN ==
    CASE VisibilityMode = "overlay" -> C
      [] VisibilityMode = "applied" -> A

OpenPrimary ==
    /\ role = "primary"
    /\ fenceState = "open"
    /\ ~fenced
    /\ ~replicaOnly
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"

OpenFollower ==
    /\ role = "follower"
    /\ fenceState = "open"
    /\ ~fenced
    /\ replicaOnly
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"

-----------------------------------------------------------------------------
\* Named assumptions guarding abstract environment actions (Apply and Install).
\* Each assumption name matches an invariant proved by its owning module.  each
\* environment action picks its next values from a wide set and the assumption
\* filters them, so an assumption weakened to TRUE breaks an invariant here.

\* Assumed from ShardApply (proved as AppliedIsCompletePrefix):
\* A advances only as a complete prefix and never exceeds C.
AssumeAppliedIsCompletePrefix(nextA) ==
    /\ nextA > A
    /\ nextA <= C

\* Assumed from ShardApply (proved as RecordLeavesOnlyWhenAppliedTruncatedOrReset):
\* apply removes exactly the records at or below nextA from Staging.
AssumeRecordLeavesOnlyWhenAppliedTruncatedOrReset(nextStaged, nextA) ==
    \A l \in LSNs :
        /\ (staged[l] /\ l > nextA) => nextStaged[l]
        /\ (~staged[l]) => ~nextStaged[l]
        /\ (l <= nextA) => ~nextStaged[l]

\* Assumed from ShardInstall (proved as FloorNeverAboveCheckpoint):
\* In-memory reclaim floor F never exceeds K + 1.
AssumeFloorNeverAboveCheckpoint(nextF) ==
    nextF <= K + 1

\* Assumed from ShardInstall (proved as ReplayStartNeverAboveCheckpoint):
\* Durable WAL replay start R never exceeds K + 1.
AssumeReplayStartNeverAboveCheckpoint(nextR) ==
    nextR <= K + 1

\* Assumed from ShardInstall (proved as ResetClearsStagedAndResume):
\* Snapshot install reset clears all staged records.
AssumeResetClearsStagedAndResume(nextStaged) ==
    nextStaged = EmptyStaged

-----------------------------------------------------------------------------
\* Initial state.

Init ==
    /\ role \in InitRoles
    /\ term = 1
    /\ fenced = FALSE
    /\ fenceState = "open"
    /\ replicaOnly = (role = "follower")
    /\ unfencePhase = "none"
    /\ stageGen = 0
    /\ resetGen = 0
    /\ inFlightStagers = 0
    /\ stagedWhileFenced = FALSE
    /\ wal = <<>>
    /\ D = 0
    /\ qDecided = 0
    /\ qPublished = 0
    /\ C = 0
    /\ committedFloor = 0
    /\ A = 0
    /\ P = 0
    /\ K = 0
    /\ R = 0
    /\ F = 1
    /\ staged = EmptyStaged
    /\ peerDurable = 0
    /\ peerTerm = 0
    /\ leaseValid = TRUE
    /\ termBarrierLSN = 0
    /\ termBarrierPrevDurable = 0
    /\ termConfirmed = TRUE
    /\ commitForwardEnabled = (role = "primary")
    /\ barrierFlushed = FALSE
    /\ leaderTerm = 1
    /\ leaderCommit = 0
    /\ verifiedTerm = 0
    /\ verifiedLSN = 0
    /\ followerAckedLSN = 0
    /\ maxVerifiedCommit = 0
    /\ truncTarget = NoTruncate
    /\ commitBeforeTruncate = 0
    /\ truncatedIDs = {}
    /\ acked = {}
    /\ ackedDurable = {}
    /\ installMarker = FALSE
    /\ needsCatchup = FALSE
    /\ walRegistered = TRUE
    /\ persistedFloor = 0
    /\ replayStartFloor = 0
    /\ recoveredFloorBad = FALSE
    /\ snapshotResets = 0
    /\ peerWAL = <<>>

-----------------------------------------------------------------------------
\* N1: Primary write lifecycle (stage -> local durable -> peer durable ->
\*     quorum commit Q_decided -> store commit C -> wake waiters Q_published -> ack).

\* Step N1.1: Primary write passes clientWritesBlocked() = fenced || replicaOnly.
PrimaryStartStage ==
    /\ ~fenced
    /\ ~replicaOnly
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ inFlightStagers = 0
    /\ S < LSNBound
    /\ inFlightStagers' = 1
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.2: Stager appends to WAL (raising S) and enqueues into Staging.
PrimaryFinishStage ==
    /\ inFlightStagers > 0
    /\ truncTarget = NoTruncate
    /\ S < LSNBound
    /\ LET l == S + 1
           rec == [kind |-> "data", id |-> StagedRecordID(term, l, stageGen)]
       IN
       /\ wal' = Append(wal, rec)
       /\ staged' = [staged EXCEPT ![l] = TRUE]
    /\ inFlightStagers' = 0
    /\ stagedWhileFenced' = (stagedWhileFenced \/ fenceState = "fenced")
    /\ barrierFlushed' = FALSE
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen,
        D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.3: Primary local WAL fsync advances D toward S.
PrimaryLocalFsync ==
    /\ role = "primary"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ D < S
    /\ \E nextD \in (D + 1)..S :
        D' = nextD
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.4: In-sync peer durably persists replicated tail and acks primary.
PrimaryPeerDurableAck ==
    /\ OpenPrimary
    /\ LET effPeer == IF peerTerm = term THEN peerDurable ELSE C IN
       /\ effPeer < S
       /\ \E nextPeer \in (effPeer + 1)..S :
           /\ peerDurable' = nextPeer
           /\ peerTerm' = term
           /\ peerWAL' = IF BufferedPrimaryWAL
                         THEN [l \in 1..MaxLSN(Len(peerWAL), nextPeer) |->
                                 IF l <= nextPeer THEN wal[l].id ELSE peerWAL[l]]
                         ELSE peerWAL
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets
        >>

\* Primary lease check can fail or recover; Q_decided does not move while lease is invalid.
PrimaryToggleLease ==
    /\ OpenPrimary
    /\ (leaseValid => peerDurable > qDecided)
    /\ leaseValid' = ~leaseValid
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.5: Replicator computes Q_decided under Replicator.mu.
\* Respects local durable D (unless BufferedPrimaryWAL or BugCommitAboveDurable),
\* peer durable, lease validity, and termBarrierLSN floor.
PrimaryDecideQuorumCommit ==
    /\ OpenPrimary
    /\ leaseValid
    /\ peerTerm = term
    /\ LET localBound  == IF BugCommitAboveDurable \/ BufferedPrimaryWAL THEN S ELSE D
           quorumBound == MinLSN(localBound, peerDurable)
       IN
       /\ quorumBound > qDecided
       /\ \E q \in (qDecided + 1)..quorumBound :
           /\ (termBarrierLSN = 0 \/ q >= termBarrierLSN)
           /\ qDecided' = q
           /\ maxVerifiedCommit' = MaxLSN(maxVerifiedCommit, q)
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* the coordinator confirms the barrier after quorum.  forwarding before
\* confirmation can publish a commit in a term the coordinator has not accepted.
PrimaryConfirmTermBarrier ==
    /\ OpenPrimary
    /\ ~termConfirmed
    /\ termBarrierLSN > 0
    /\ qDecided >= termBarrierLSN
    /\ termConfirmed' = TRUE
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Promotion enables commit forwarding only after termConfirmed and pending drain.
PrimaryEnableCommitForward ==
    /\ role = "primary"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ termConfirmed
    /\ ~commitForwardEnabled
    /\ commitForwardEnabled' = TRUE
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.6: Replicator publishes store commit point C (no I/O, no apply) before
\* storing Q_published and waking commit waiters.  BugForwardCommitBeforeTermConfirm
\* drops only the term confirmation gate.  C still stays at or below Q_decided.
PrimaryPublishStoreCommit ==
    /\ role = "primary"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ (BugForwardCommitBeforeTermConfirm \/ (commitForwardEnabled /\ termConfirmed))
    /\ qDecided > C
    /\ \E nextC \in (C + 1)..qDecided :
        /\ C' = nextC
        /\ committedFloor' = MaxLSN(committedFloor, nextC)
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.7: Replicator stores Q_published = Replicator.committedLSN and wakes
\* commit waiters strictly after store commit C covers it.
PrimaryWakeCommitWaiters ==
    /\ role = "primary"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ LET pubBound == IF BugWakeWaitersBeforeStoreCommit THEN qDecided ELSE C IN
       /\ pubBound > qPublished
       /\ \E q \in (qPublished + 1)..pubBound :
           qPublished' = q
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N1.8: Primary acknowledges a committed, definitive, visible write to caller.
PrimaryAckWrite ==
    /\ OpenPrimary
    /\ \E l \in 1..S :
        /\ wal[l].kind = "data"
        /\ wal[l].id \notin acked
        /\ IF BugAckBeforeVisible THEN
               IF VisibilityMode = "applied"
               THEN l <= C /\ l <= qPublished
               ELSE l <= D
           ELSE
               /\ l <= C
               /\ l <= qPublished
               /\ IsVisible(l)
        /\ acked' = acked \cup {wal[l].id}
        /\ ackedDurable' = ackedDurable \cup {wal[l].id}
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* N2: Commit persistence (P) and writes outside the WAL (K).

\* Step N2.1: Persist commit point in a synced WAL batch or wal.ckpt.
\* Bounded by MinLSN(C, D) so nothing persisted outside the WAL exceeds local D
\* even when BufferedPrimaryWAL allows C > D.
PersistCommit ==
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ LET pLimit == MinLSN(C, D) IN
       /\ P < pLimit
       /\ \E nextP \in (P + 1)..pLimit :
           /\ P' = nextP
           /\ persistedFloor' = MaxLSN(persistedFloor, nextP)
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N2.2: Engine writes state outside the WAL (checkpoint, cold spill, Pebble
\* flush). Must stay at or below both A and P (unless BugWriteOutsideWALBeforePersist).
WriteOutsideWAL ==
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ LET limit == IF BugWriteOutsideWALBeforePersist THEN A ELSE MinLSN(A, P) IN
       /\ K < limit
       /\ \E nextK \in (K + 1)..limit :
           K' = nextK
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* N3: Follower batch (AppendReplicated vs AdvanceCommit, verified prefix,
\*     and budget rejection).

\* VerifiedCommitBound is the highest LSN that a follower can commit.  it is
\* the leader commit, capped at the prefix verified in the leader's current
\* term.  FollowerAdvanceCommit and FollowerBudgetReject compute their own limit
\* and do not use this operator, so a wrong limit breaks CommitNeverExceedsQuorum.
VerifiedCommitBound(vt, vl, lt, lc, d) ==
    IF vt > 0 /\ vt = lt THEN MinLSN(lc, MinLSN(vl, d)) ELSE 0

\* the leader advances its committed LSN for a follower (environment step).
\* the maxVerifiedCommit ghost records the new bound.  only this action and
\* FollowerFsync raise it on a follower.
LeaderCommitAdvance ==
    /\ OpenFollower
    /\ leaderCommit < LSNBound
    /\ leaderCommit' = leaderCommit + 1
    /\ maxVerifiedCommit' =
           MaxLSN(maxVerifiedCommit, VerifiedCommitBound(verifiedTerm, verifiedLSN, leaderTerm, leaderCommit', D))
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, verifiedTerm, verifiedLSN, followerAckedLSN,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Environment: leader moves to a newer term.
LeaderNewTerm ==
    /\ OpenFollower
    /\ leaderTerm < MaxTerm
    /\ leaderTerm' = leaderTerm + 1
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N3.1: Follower AppendReplicated checks budget, appends to WAL (raising S),
\* and enqueues into Staging without advancing C.
FollowerAppendReplicated ==
    /\ OpenFollower
    /\ ~BudgetFull
    /\ S < LSNBound
    /\ leaderTerm >= term
    /\ LET l == S + 1
           rec == [kind |-> "data", id |-> StagedRecordID(leaderTerm, l, stageGen)]
       IN
       /\ wal' = Append(wal, rec)
       /\ staged' = [staged EXCEPT ![l] = TRUE]
    /\ term' = leaderTerm
    /\ barrierFlushed' = FALSE
    /\ UNCHANGED <<
        role, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N3.2: Follower fsyncs local WAL (advancing D) and marks the verified
\* prefix (verifiedTerm, verifiedLSN) when the durable record belongs to leaderTerm.
\* this is the verification step, so it also raises the maxVerifiedCommit ghost.
FollowerFsync ==
    /\ role = "follower"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ D < S
    /\ \E nextD \in (D + 1)..S :
        /\ D' = nextD
        /\ IF wal[nextD].id.term = leaderTerm THEN
               /\ verifiedTerm' = leaderTerm
               /\ verifiedLSN' = nextD
           ELSE
               UNCHANGED <<verifiedTerm, verifiedLSN>>
    /\ maxVerifiedCommit' =
           MaxLSN(maxVerifiedCommit, VerifiedCommitBound(verifiedTerm', verifiedLSN', leaderTerm, leaderCommit, D'))
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, followerAckedLSN,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N3.3: Follower sends durable ack to leader (capped at D unless BugFollowerAckBeforeDurable).
FollowerAck ==
    /\ OpenFollower
    /\ LET ackBound == IF BugFollowerAckBeforeDurable THEN S ELSE D IN
       /\ followerAckedLSN < ackBound
       /\ \E nextAck \in (followerAckedLSN + 1)..ackBound :
           followerAckedLSN' = nextAck
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N3.4: Follower calls AdvanceCommit(commitLimitLocked(batch)) on a non-rejected
\* batch/heartbeat, advancing C only up to min(leaderCommit, verifiedLSN, D) in leaderTerm.
\* the maxVerifiedCommit ghost does not change here.  a commit above the
\* verified prefix breaks CommitNeverExceedsQuorum.
FollowerAdvanceCommit ==
    /\ OpenFollower
    /\ ~BudgetFull
    /\ verifiedTerm > 0
    /\ verifiedTerm = leaderTerm
    /\ LET limit == MinLSN(leaderCommit, MinLSN(verifiedLSN, D)) IN
       /\ limit > C
       /\ C' = limit
       /\ committedFloor' = MaxLSN(committedFloor, limit)
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N3.5: Follower AppendReplicated rejects a batch for budget (WAL and staged
\* untouched), then Follower calls AdvanceCommit(commitLimitLocked(batch)) so the
\* already-verified prefix in leaderTerm can drain without committing unverified records.
FollowerBudgetReject ==
    /\ OpenFollower
    /\ BudgetFull
    /\ LET verifiedLimit ==
               IF verifiedTerm > 0 /\ verifiedTerm = leaderTerm
               THEN MinLSN(leaderCommit, MinLSN(verifiedLSN, D))
               ELSE 0
           bugLimit == MinLSN(leaderCommit, D)
       IN
       IF BugRejectWithoutVerifiedCommitAdvance THEN
           \* Bug: budget reject leaves C unchanged; full budget stalls drain forever.
           /\ verifiedLimit > C
           /\ UNCHANGED vars
       ELSE IF BugRejectAdvancesUnverifiedCommit THEN
           \* Bug: budget reject advances C to min(leaderCommit, D), ignoring verifiedTerm/verifiedLSN.
           /\ bugLimit > C
           /\ C' = bugLimit
           /\ committedFloor' = MaxLSN(committedFloor, bugLimit)
           /\ UNCHANGED <<
               role, term, fenced, fenceState, replicaOnly, unfencePhase,
               stageGen, resetGen, inFlightStagers, stagedWhileFenced,
               wal, D, qDecided, qPublished, A, P, K, R, F,
               staged, peerDurable, peerTerm, leaseValid,
               termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
               leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
               truncTarget, commitBeforeTruncate, truncatedIDs,
               acked, ackedDurable, installMarker, needsCatchup, walRegistered,
               persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
               >>
       ELSE
           \* Intended design: advance C strictly up to the verified prefix of leaderTerm.
           /\ verifiedLimit > C
           /\ C' = verifiedLimit
           /\ committedFloor' = MaxLSN(committedFloor, verifiedLimit)
           /\ UNCHANGED <<
               role, term, fenced, fenceState, replicaOnly, unfencePhase,
               stageGen, resetGen, inFlightStagers, stagedWhileFenced,
               wal, D, qDecided, qPublished, A, P, K, R, F,
               staged, peerDurable, peerTerm, leaseValid,
               termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
               leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
               truncTarget, commitBeforeTruncate, truncatedIDs,
               acked, ackedDurable, installMarker, needsCatchup, walRegistered,
               persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
               >>

-----------------------------------------------------------------------------
\* N4: Truncate (check MinNonTruncatableLSN, bump stageGen and resetGen,
\*     clamp coordinator floor, truncate WAL, drop staged records, clamp watermarks).

\* Step N4.1: Truncate WAL (while fenced or processing a follower truncate batch).
\* A legal cluster truncate anchor is never below MinNonTruncatableLSN or any
\* quorum-committed prefix (qDecided / maxVerifiedCommit).
StartTruncate ==
    /\ (fenceState = "fenced" \/ OpenFollower)
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ (BugTruncateWithoutGenBump \/ (stageGen < MaxGen /\ resetGen < MaxGen))
    /\ LET minTarget == MaxLSN(MinNonTruncatableLSN, MaxLSN(qDecided, maxVerifiedCommit)) IN
       /\ S > minTarget
       /\ \E target \in minTarget..(S - 1) :
           \E newTerm \in term..MaxTerm :
               /\ wal' = SubSeq(wal, 1, target)
               /\ D' = MinLSN(D, target)
               /\ qDecided' = MinLSN(qDecided, target)
               /\ qPublished' = MinLSN(qPublished, target)
               /\ peerDurable' = IF newTerm > term THEN C ELSE MinLSN(peerDurable, target)
               /\ peerTerm' = IF newTerm > term \/ MinLSN(peerDurable, target) <= C THEN 0 ELSE peerTerm
               /\ peerWAL' = IF BufferedPrimaryWAL
                             THEN SubSeq(peerWAL, 1, MinLSN(Len(peerWAL), target))
                             ELSE peerWAL
               /\ verifiedLSN' = MinLSN(verifiedLSN, target)
               /\ followerAckedLSN' = MinLSN(followerAckedLSN, target)
               /\ maxVerifiedCommit' = MinLSN(maxVerifiedCommit, target)
               /\ termBarrierLSN' = IF termBarrierLSN > target THEN 0 ELSE termBarrierLSN
               /\ termBarrierPrevDurable' = IF termBarrierLSN > target THEN 0 ELSE termBarrierPrevDurable
               /\ termConfirmed' = IF termBarrierLSN > target THEN TRUE ELSE termConfirmed
               /\ LET nextGen == IF BugTruncateWithoutGenBump THEN stageGen ELSE stageGen + 1
                      dropped == {wal[l].id : l \in (target + 1)..S}
                  IN
                  /\ stageGen' = nextGen
                  /\ resetGen' = IF BugTruncateWithoutGenBump THEN resetGen ELSE resetGen + 1
                  /\ truncatedIDs' = truncatedIDs \cup dropped
               /\ F' = MinLSN(F, target + 1)
               /\ R' = MinLSN(R, target + 1)
               /\ replayStartFloor' = MinLSN(replayStartFloor, target + 1)
               /\ term' = newTerm
               /\ truncTarget' = target
               /\ commitBeforeTruncate' = C
               /\ barrierFlushed' = FALSE
    /\ UNCHANGED <<
        role, fenced, fenceState, replicaOnly, unfencePhase,
        inFlightStagers, stagedWhileFenced,
        C, committedFloor, A, P, K,
        staged, leaseValid,
        commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, recoveredFloorBad, snapshotResets
        >>

\* Step N4.2: Drop staged records above truncTarget.
FinishTruncate ==
    /\ truncTarget # NoTruncate
    /\ LET t == truncTarget IN
       /\ staged' = IF BugTruncateKeepsStaged
                    THEN staged
                    ELSE [l \in LSNs |-> IF l > t THEN FALSE ELSE staged[l]]
       /\ truncTarget' = NoTruncate
       /\ commitBeforeTruncate' = 0
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* N5: Term barrier (flush WAL, append barrier, set term, bump stageGen, publish lastLSN).

\* Step N5.1: Flush WAL before appending a term barrier.
FlushForBarrier ==
    /\ (fenceState = "fenced" \/ OpenPrimary)
    /\ ~needsCatchup
    /\ (~BufferedPrimaryWAL \/ D >= Len(peerWAL))
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ ~barrierFlushed
    /\ term < MaxTerm
    /\ S < LSNBound
    /\ stageGen < MaxGen
    /\ D' = S
    /\ barrierFlushed' = TRUE
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N5.2: Append RecTermBarrier, set new term, bump stageGen, reset termConfirmed
\* and commitForwardEnabled until the new term barrier commits on quorum.
AppendTermBarrier ==
    /\ (fenceState = "fenced" \/ OpenPrimary)
    /\ inFlightStagers = 0
    /\ ~needsCatchup
    /\ (~BufferedPrimaryWAL \/ D >= Len(peerWAL))
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ term < MaxTerm
    /\ S < LSNBound
    /\ stageGen < MaxGen
    /\ ( (barrierFlushed /\ D = S)
      \/ (BugBarrierWithoutFlush /\ D < S) )
    /\ LET l       == S + 1
           newTerm == term + 1
           newGen  == stageGen + 1
           rec     == [kind |-> "barrier", id |-> StagedRecordID(newTerm, l, newGen)]
       IN
       /\ wal' = Append(wal, rec)
       /\ staged' = [staged EXCEPT ![l] = TRUE]
       /\ D' = IF BugBarrierWithoutFlush THEN D ELSE l
       /\ term' = newTerm
       /\ stageGen' = newGen
       /\ peerDurable' = C
       /\ peerTerm' = 0
       /\ termBarrierLSN' = l
       /\ termBarrierPrevDurable' = D
       /\ termConfirmed' = FALSE
       /\ commitForwardEnabled' = FALSE
       /\ barrierFlushed' = FALSE
       /\ walRegistered' = TRUE
    /\ UNCHANGED <<
        role, fenced, fenceState, replicaOnly, unfencePhase,
        resetGen, inFlightStagers, stagedWhileFenced,
        qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        leaseValid,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* N6: Fence (set fenced, bump stageGen, wake waiters, drain stagers, flush WAL,
\*     read WAL state; keep all staged records).

\* Step N6.1: Set fenced flag, bump stageGen, enter stager-drain phase.
StartFence ==
    /\ fenceState = "open"
    /\ ~fenced
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ stageGen < MaxGen
    /\ fenced' = TRUE
    /\ fenceState' = "draining"
    /\ stageGen' = stageGen + 1
    /\ barrierFlushed' = FALSE
    /\ leaseValid' = TRUE
    /\ UNCHANGED <<
        role, term, replicaOnly, unfencePhase,
        resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, peerDurable, peerTerm,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N6.2: Wait for in-flight stagers to drain (unless BugFenceSkipsStagerDrain),
\* flush WAL, and finish fence while preserving all staged records (unless BugFenceDropsStaged).
CompleteFence ==
    /\ fenceState = "draining"
    /\ (inFlightStagers = 0 \/ BugFenceSkipsStagerDrain)
    /\ D' = S
    /\ fenceState' = "fenced"
    /\ staged' = IF BugFenceDropsStaged
                 THEN [l \in LSNs |-> IF l > C THEN FALSE ELSE staged[l]]
                 ELSE staged
    /\ UNCHANGED <<
        role, term, fenced, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* N7: Unfence (check catch-up latch, register WAL, set replica-only before
\*     clearing fenced for follower, set term, clear fenced).

\* Unfence as primary (replicaOnly = FALSE, fenced = FALSE).
UnfencePrimary ==
    /\ fenceState = "fenced"
    /\ ~needsCatchup
    /\ (~BufferedPrimaryWAL \/ D >= Len(peerWAL))
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ \E newTerm \in term..MaxTerm :
        /\ walRegistered' = TRUE
        /\ replicaOnly' = FALSE
        /\ term' = newTerm
        /\ fenced' = FALSE
        /\ fenceState' = "open"
        /\ role' = "primary"
        /\ barrierFlushed' = FALSE
        /\ qDecided' = IF role = "follower" \/ newTerm > term THEN C ELSE qDecided
        /\ qPublished' = IF role = "follower" \/ newTerm > term THEN C ELSE qPublished
        /\ peerDurable' = IF role = "follower" \/ newTerm > term THEN C ELSE peerDurable
        /\ peerTerm' = IF role = "follower" \/ newTerm > term THEN 0 ELSE peerTerm
        /\ termConfirmed' = IF role = "follower" THEN TRUE ELSE termConfirmed
        /\ commitForwardEnabled' = IF role = "follower" THEN TRUE ELSE commitForwardEnabled
        /\ leaseValid' = TRUE
        /\ leaderTerm' = newTerm
        /\ leaderCommit' = 0
        /\ verifiedTerm' = 0
        /\ verifiedLSN' = 0
        /\ followerAckedLSN' = 0
    /\ UNCHANGED <<
        unfencePhase, stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, C, committedFloor, A, P, K, R, F,
        staged,
        termBarrierLSN, termBarrierPrevDurable,
        maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N7.1 (follower): Check catch-up latch, register WAL, set replicaOnly
\* BEFORE clearing fenced (inverted by BugUnfenceBeforeReplicaOnly).
StartUnfenceFollower ==
    /\ fenceState = "fenced"
    /\ ~needsCatchup
    /\ (~BufferedPrimaryWAL \/ D >= Len(peerWAL))
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ \E newTerm \in term..MaxTerm :
        /\ walRegistered' = TRUE
        /\ term' = newTerm
        /\ peerDurable' = 0
        /\ peerTerm' = 0
        /\ barrierFlushed' = FALSE
        /\ IF BugUnfenceBeforeReplicaOnly THEN
               /\ fenced' = FALSE
               /\ unfencePhase' = "follower_unfence_early"
               /\ UNCHANGED replicaOnly
           ELSE
               /\ replicaOnly' = TRUE
               /\ unfencePhase' = "follower_replica_only"
               /\ UNCHANGED fenced
    /\ UNCHANGED <<
        role, fenceState,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K, R, F,
        staged, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Step N7.2 (follower): Complete unfence as follower (replicaOnly = TRUE, fenced = FALSE).
CompleteUnfenceFollower ==
    /\ unfencePhase \in {"follower_replica_only", "follower_unfence_early"}
    /\ replicaOnly' = TRUE
    /\ fenced' = FALSE
    /\ fenceState' = "open"
    /\ role' = "follower"
    /\ unfencePhase' = "none"
    /\ leaderTerm' = MaxLSN(leaderTerm, term)
    /\ leaderCommit' = MaxLSN(leaderCommit, C)
    /\ verifiedTerm' = IF role = "follower" /\ term = verifiedTerm THEN verifiedTerm ELSE 0
    /\ verifiedLSN' = IF role = "follower" /\ term = verifiedTerm THEN verifiedLSN ELSE 0
    /\ followerAckedLSN' = MinLSN(followerAckedLSN, D)
    /\ maxVerifiedCommit' = MaxLSN(maxVerifiedCommit, C)
    /\ qDecided' = 0
    /\ qPublished' = 0
    /\ peerDurable' = 0
    /\ peerTerm' = 0
    /\ leaseValid' = TRUE
    /\ termBarrierLSN' = 0
    /\ termBarrierPrevDurable' = 0
    /\ termConfirmed' = TRUE
    /\ commitForwardEnabled' = FALSE
    /\ acked' = {}
    /\ UNCHANGED <<
        term, stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, C, committedFloor, A, P, K, R, F,
        staged, barrierFlushed,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

-----------------------------------------------------------------------------
\* Crash and recovery (covers crash between PersistCommit and Apply, and preserves
\* the durable uncommitted suffix above C up to D in Staging).

CrashAndRecover ==
    /\ ~needsCatchup
    /\ LET recC  == InitialRecoveryCommit(P, P, K, R, D)
           nextF == IF BugRecoverWrongInitialFloor
                    THEN (IF R > 0 THEN 0 ELSE 1)
                    ELSE ExpectedRecoveryFloor(K, R)
       IN
       \* Decision 3: stageGen and resetGen stay in memory (never reach disk/wire),
       \* so crash recovery resets both to 0, clears truncatedIDs, and maps
       \* surviving disk WAL records and surviving acked/ackedDurable/peerWAL
       \* identities to stageGen = 0 while keeping full StagedRecordID checks.
       /\ wal' = [l \in 1..D |-> [wal[l] EXCEPT !.id.stageGen = 0]]
       /\ C' = recC
       /\ committedFloor' = recC
       /\ A' = recC
       \* Decision 2: on open, when R > 0 (with R <= K + 1), F = R; when R = 0, F = K + 1.
       /\ F' = nextF
       /\ recoveredFloorBad' = (recoveredFloorBad \/ (nextF /= ExpectedRecoveryFloor(K, R)))
       /\ staged' = [l \in LSNs |-> l > recC /\ l <= D]
       /\ fenced' = TRUE
       /\ fenceState' = "fenced"
       /\ unfencePhase' = "none"
       /\ stageGen' = 0
       /\ resetGen' = 0
       /\ inFlightStagers' = 0
       /\ truncTarget' = NoTruncate
       /\ commitBeforeTruncate' = 0
       /\ truncatedIDs' = {}
       /\ barrierFlushed' = FALSE
       /\ leaseValid' = TRUE
       /\ qDecided' = IF role = "primary" THEN recC ELSE 0
       /\ qPublished' = 0
       /\ peerDurable' = IF role = "primary" THEN recC ELSE 0
       /\ peerTerm' = 0
       /\ verifiedTerm' = 0
       /\ verifiedLSN' = 0
       /\ followerAckedLSN' = MinLSN(followerAckedLSN, D)
       /\ maxVerifiedCommit' = MaxLSN(maxVerifiedCommit, recC)
       /\ termBarrierLSN' = IF termBarrierLSN > D THEN 0 ELSE termBarrierLSN
       /\ termBarrierPrevDurable' = IF termBarrierLSN > D THEN 0 ELSE termBarrierPrevDurable
       /\ acked' = {[id EXCEPT !.stageGen = 0] : id \in {a \in acked : a.lsn <= recC}}
       /\ ackedDurable' = {[id EXCEPT !.stageGen = 0] : id \in ackedDurable}
       /\ peerWAL' = [l \in 1..Len(peerWAL) |-> [peerWAL[l] EXCEPT !.stageGen = 0]]
    /\ UNCHANGED <<
        role, term, replicaOnly, stagedWhileFenced,
        D, P, K, R,
        termConfirmed, commitForwardEnabled,
        leaderTerm, leaderCommit,
        installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, snapshotResets
        >>

-----------------------------------------------------------------------------
\* Abstract environment actions guarded ONLY by named assumptions.

\* Abstract Apply step (owned by ShardApply.tla).
EnvApply ==
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ \E nextA \in 0..LSNBound, nextStaged \in [LSNs -> BOOLEAN] :
        /\ AssumeAppliedIsCompletePrefix(nextA)
        /\ AssumeRecordLeavesOnlyWhenAppliedTruncatedOrReset(nextStaged, nextA)
        /\ A' = nextA
        /\ staged' = nextStaged
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, P, K, R, F,
        peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Abstract WAL checkpoint / reclaim floor advance (owned by ShardInstall.tla).
EnvAdvanceFloor ==
    /\ ~needsCatchup
    /\ walRegistered
    /\ truncTarget = NoTruncate
    /\ K > 0
    /\ (F < K + 1 \/ R < K + 1)
    /\ \E nextF \in (K + 1)..(K + 2), nextR \in (K + 1)..(K + 2) :
        /\ AssumeFloorNeverAboveCheckpoint(nextF)
        /\ AssumeReplayStartNeverAboveCheckpoint(nextR)
        /\ F' = nextF
        /\ R' = nextR
        /\ replayStartFloor' = nextR
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, P, K,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable, installMarker, needsCatchup, walRegistered,
        persistedFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Abstract N9 WAL floor release (owned by ShardInstall.tla).  Decision 2:
\* ForgetShard clears ONLY in-memory floor F = 0 and walRegistered = FALSE,
\* preserving on-disk P and R so TruncateNeverBelowPersistedCommit remains
\* non-trivial.  ShardInstall.tla proves the marker order in
\* InstallMarkerSurvivesCrash.
EnvReleaseWALFloor ==
    /\ fenceState = "fenced"
    /\ ~needsCatchup
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ walRegistered
    /\ installMarker' = TRUE
    /\ needsCatchup' = TRUE
    /\ walRegistered' = FALSE
    /\ F' = 0
    /\ P' = IF BugForgetZeroesDiskFacts THEN 0 ELSE P
    /\ R' = IF BugForgetZeroesReplayStart THEN 0 ELSE R
    /\ UNCHANGED <<
        role, term, fenced, fenceState, replicaOnly, unfencePhase,
        stageGen, resetGen, inFlightStagers, stagedWhileFenced,
        wal, D, qDecided, qPublished, C, committedFloor, A, K,
        staged, peerDurable, peerTerm, leaseValid,
        termBarrierLSN, termBarrierPrevDurable, termConfirmed, commitForwardEnabled, barrierFlushed,
        leaderTerm, leaderCommit, verifiedTerm, verifiedLSN, followerAckedLSN, maxVerifiedCommit,
        truncTarget, commitBeforeTruncate, truncatedIDs,
        acked, ackedDurable,
        persistedFloor, replayStartFloor, recoveredFloorBad, snapshotResets, peerWAL
        >>

\* Abstract N13 snapshot install completion (owned by ShardInstall.tla).
\* Preserves strictly monotonic stageGen/resetGen and term so pre-reset
\* StagedRecordIDs are never reused by post-reset records.
EnvSnapshotReset ==
    /\ needsCatchup
    /\ truncTarget = NoTruncate
    /\ stageGen < MaxGen
    /\ resetGen < MaxGen
    /\ snapshotResets < MaxGen
    /\ LET dropped == {wal[l].id : l \in 1..S} IN
       /\ wal' = <<>>
       /\ D' = 0
       /\ qDecided' = 0
       /\ qPublished' = 0
       /\ C' = 0
       /\ committedFloor' = 0
       /\ A' = 0
       /\ P' = 0
       /\ K' = 0
       /\ R' = 0
       /\ F' = 0
       /\ \E nextStaged \in [LSNs -> BOOLEAN] :
           /\ AssumeResetClearsStagedAndResume(nextStaged)
           /\ staged' = nextStaged
       /\ peerDurable' = 0
       /\ peerTerm' = 0
       /\ termBarrierLSN' = 0
       /\ termBarrierPrevDurable' = 0
       /\ termConfirmed' = TRUE
       /\ commitForwardEnabled' = (role = "primary")
       /\ barrierFlushed' = FALSE
       /\ leaderCommit' = 0
       /\ verifiedTerm' = 0
       /\ verifiedLSN' = 0
       /\ followerAckedLSN' = 0
       /\ maxVerifiedCommit' = 0
       /\ commitBeforeTruncate' = 0
       /\ truncatedIDs' = truncatedIDs \cup dropped
       /\ acked' = {}
       /\ ackedDurable' = {}
       /\ installMarker' = FALSE
       /\ needsCatchup' = FALSE
       /\ walRegistered' = TRUE
       /\ stageGen' = stageGen + 1
       /\ resetGen' = resetGen + 1
       /\ leaseValid' = TRUE
       /\ persistedFloor' = 0
       /\ replayStartFloor' = 0
       /\ snapshotResets' = snapshotResets + 1
       /\ peerWAL' = <<>>
    /\ UNCHANGED <<
        role, term, leaderTerm, fenced, fenceState, replicaOnly, unfencePhase,
        inFlightStagers, stagedWhileFenced,
        truncTarget, recoveredFloorBad
        >>

-----------------------------------------------------------------------------
\* Next-state relation and specifications.

Next ==
    \/ PrimaryStartStage
    \/ PrimaryFinishStage
    \/ PrimaryLocalFsync
    \/ PrimaryPeerDurableAck
    \/ PrimaryToggleLease
    \/ PrimaryDecideQuorumCommit
    \/ PrimaryConfirmTermBarrier
    \/ PrimaryEnableCommitForward
    \/ PrimaryPublishStoreCommit
    \/ PrimaryWakeCommitWaiters
    \/ PrimaryAckWrite
    \/ PersistCommit
    \/ WriteOutsideWAL
    \/ LeaderCommitAdvance
    \/ LeaderNewTerm
    \/ FollowerAppendReplicated
    \/ FollowerFsync
    \/ FollowerAck
    \/ FollowerAdvanceCommit
    \/ FollowerBudgetReject
    \/ StartTruncate
    \/ FinishTruncate
    \/ FlushForBarrier
    \/ AppendTermBarrier
    \/ StartFence
    \/ CompleteFence
    \/ UnfencePrimary
    \/ StartUnfenceFollower
    \/ CompleteUnfenceFollower
    \/ CrashAndRecover
    \/ EnvApply
    \/ EnvAdvanceFloor
    \/ EnvReleaseWALFloor
    \/ EnvSnapshotReset

\* BoundsExhausted is TRUE when stageGen or snapshotResets reaches MaxGen
\* (so EnvSnapshotReset cannot run in a Quiescent state).
BoundsExhausted ==
    stageGen = MaxGen \/ snapshotResets = MaxGen

\* Quiescent is TRUE when the shard released its WAL floor and waits for a
\* snapshot install.  no truncate, unfence or stager is in flight.
Quiescent ==
    /\ needsCatchup
    /\ installMarker
    /\ ~walRegistered
    /\ fenceState = "fenced"
    /\ truncTarget = NoTruncate
    /\ unfencePhase = "none"
    /\ inFlightStagers = 0

Finished ==
    /\ BoundsExhausted
    /\ Quiescent

\* Done is the only step in a Finished state and changes no variable.  a state
\* with no enabled step that is not Finished fails the deadlock check.  Next
\* lists protocol steps only, so Done is not in Next.
Done ==
    /\ Finished
    /\ UNCHANGED vars

Spec == Init /\ [][Next \/ Done]_vars

\* Liveness specification with explicit weak fairness on commit, apply,
\* follower drain, truncate completion, and fenced WAL floor release.
LivenessSpec ==
    Spec
    /\ WF_vars(PrimaryLocalFsync)
    /\ WF_vars(PrimaryPeerDurableAck)
    /\ WF_vars(PrimaryDecideQuorumCommit)
    /\ WF_vars(PrimaryConfirmTermBarrier)
    /\ WF_vars(PrimaryEnableCommitForward)
    /\ WF_vars(PrimaryPublishStoreCommit)
    /\ WF_vars(FollowerFsync)
    /\ WF_vars(FollowerAdvanceCommit)
    /\ WF_vars(FollowerBudgetReject)
    /\ WF_vars(FinishTruncate)
    /\ WF_vars(EnvApply)
    /\ WF_vars(EnvReleaseWALFloor)

-----------------------------------------------------------------------------
\* Safety invariants.

\* DoneOnlyWhenStuck fails when Done is enabled in a state where another step
\* can change a variable.  if Finished is weakened to TRUE, Done hides every
\* deadlock and this invariant fails in the initial state.
DoneOnlyWhenStuck ==
    ENABLED Done => ~ENABLED (Next /\ vars' /= vars)

EffectiveBufferedPrimary ==
    BufferedPrimaryWAL /\ role = "primary"

\* 1. Permitted LSN ordering (ShardLSN.LSNOrderWithBuffered +
\*    PrimaryQuorumOrderWithBuffered + Q_published <= C).
LSNOrderInv ==
    /\ LSNOrderWithBuffered(K, P, C, D, S, A, R, F, EffectiveBufferedPrimary)
    /\ (role = "primary" =>
            PrimaryQuorumOrderWithBuffered(C, qDecided, D, S, peerDurable, BufferedPrimaryWAL))
    /\ (role = "primary" => qPublished <= C)

\* 2. Store commit never exceeds quorum commit (primary) or verified leader commit (follower).
CommitNeverExceedsQuorum ==
    /\ (role = "primary" => (C <= qDecided /\ P <= qDecided))
    /\ (role = "follower" => (C <= maxVerifiedCommit /\ P <= maxVerifiedCommit /\ C <= leaderCommit))

\* 3. Truncation never drops below MinNonTruncatableLSN (max(C, P, A, K)).
TruncateNeverBelowPersistedCommit ==
    /\ S >= MinNonTruncatableLSN
    /\ D >= MaxLSN(P, K)
    /\ (~EffectiveBufferedPrimary => D >= MinNonTruncatableLSN)
    /\ (truncTarget # NoTruncate => truncTarget >= MinNonTruncatableLSN)

\* 4. Reads observe only committed, durable, quorum/verified state.
\*    In BufferedPrimaryWAL mode, a primary read above local D is still
\*    quorum-durable on the surviving peer (Len(peerWAL)).
NoUncommittedRead ==
    /\ VisibleReadLSN <= C
    /\ VisibleReadLSN <= S
    /\ (EffectiveBufferedPrimary => VisibleReadLSN <= MaxLSN(D, Len(peerWAL)))
    /\ (~EffectiveBufferedPrimary => VisibleReadLSN <= D)
    /\ (role = "primary" => VisibleReadLSN <= qDecided)
    /\ (role = "follower" => VisibleReadLSN <= maxVerifiedCommit)

\* 5. No record finishes staging while fenced (Assume-Guarantee proved by Commit).
NoStageAfterFence ==
    ~stagedWhileFenced

\* 6. A fence removes no staged record (Assume-Guarantee proved by Commit).
FenceKeepsStagedRecords ==
    (fenceState \in {"draining", "fenced"} /\ truncTarget = NoTruncate) =>
        \A l \in (A + 1)..S : staged[l]

\* 7. Outside an in-progress truncate, Staging holds exactly the contiguous suffix (A+1)..S.
StagedQueueContiguous ==
    truncTarget = NoTruncate =>
        \A l \in LSNs : staged[l] <=> (l > A /\ l <= S)

\* 8. Every acknowledged mutation is committed, definitive by full StagedRecordID
\*    (term, lsn, stageGen), and visible per VisibilityMode ("overlay" for KV,
\*    "applied" for Queue/Idem/Runs).  In BufferedPrimaryWAL mode, every
\*    acknowledged mutation is durable either locally (<= D) or on the quorum
\*    peer (peerWAL), so primary crash before local fsync loses no acked write.
AckImpliesCommittedDefinitiveVisible ==
    /\ \A id \in acked :
        /\ id.lsn <= C
        /\ id.lsn <= S
        /\ wal[id.lsn].id = id
        /\ id \notin truncatedIDs
        /\ IsVisible(id.lsn)
    /\ \A id \in ackedDurable :
        /\ id \notin truncatedIDs
        /\ IF BufferedPrimaryWAL THEN
               \/ (/\ id.lsn <= D
                   /\ id.lsn <= S
                   /\ wal[id.lsn].id = id)
               \/ (/\ id.lsn <= Len(peerWAL)
                   /\ peerWAL[id.lsn] = id)
           ELSE
               /\ id.lsn <= D
               /\ id.lsn <= S
               /\ wal[id.lsn].id = id

\* 9. Nothing written outside the WAL (checkpoint, spill, Pebble) exceeds persisted commit P.
NothingOutsideWALAbovePersistedCommit ==
    /\ K <= P
    /\ K <= D

\* 10. Commit only decreases via crash/reset, every truncate anchor is >= old C,
\*     and C does not change while a truncate runs (Assume-Guarantee proved by Commit).
CommitOnlyDecreasesByTruncate ==
    /\ C >= committedFloor
    /\ (truncTarget # NoTruncate => truncTarget >= commitBeforeTruncate)
    /\ (truncTarget # NoTruncate => C = commitBeforeTruncate)

\* 11. Commit waiters never wake before the store commit point C covers Q_published.
WaitersNeverWakeBeforeStoreCommit ==
    role = "primary" => qPublished <= C

\* 12. Follower never acks an LSN above its local durable fsync watermark D.
FollowerAckNeverExceedsDurable ==
    role = "follower" => followerAckedLSN <= D

\* 13. Truncation bumps stageGen and resetGen so a truncated record's StagedRecordID
\*     is never reused and resetGen tracks truncation epochs.
TruncatedRecordIDNeverReused ==
    /\ \A l \in 1..S : wal[l].id \notin truncatedIDs
    /\ \A id \in truncatedIDs : id.stageGen < stageGen
    /\ (truncatedIDs # {} => resetGen > 0)
    /\ (truncTarget # NoTruncate => resetGen > 0)
    /\ resetGen <= stageGen

\* 14. Term barrier is appended only after all prior staged WAL records are durable.
TermBarrierFollowsDurablePrefix ==
    termBarrierLSN > 0 => termBarrierPrevDurable = termBarrierLSN - 1

\* 15. UnfenceFollower sets replicaOnly before clearing fenced so no primary write slips in.
NoPrimaryStageOnFollower ==
    (role = "follower" \/ unfencePhase \in {"follower_replica_only", "follower_unfence_early"}) =>
        /\ (~fenced => replicaOnly)
        /\ inFlightStagers = 0

\* 16. Primary peer durability evidence is tied to the current term and WAL.
PeerEvidenceMatchesLog ==
    role = "primary" =>
        /\ peerDurable <= S
        /\ (peerTerm > 0 => peerTerm <= term)
        /\ (peerDurable > C => peerTerm = term)

\* 17. A primary does not publish a store commit at or above the term barrier
\*     before the coordinator confirms the term.  without this, a reader
\*     observes records of a term that the cluster table does not show.
NoCommitPastUnconfirmedBarrier ==
    (role = "primary" /\ ~termConfirmed /\ termBarrierLSN > 0) => C < termBarrierLSN

\* 18. Decision 2: ForgetShard clears ONLY in-memory floor F (F = 0, ~walRegistered)
\*     and preserves on-disk P and R so TruncateNeverBelowPersistedCommit stays non-trivial.
ForgottenShardPreservesDiskFacts ==
    /\ (~walRegistered => F = 0)
    /\ P >= persistedFloor
    /\ R >= replayStartFloor

\* 19. Decision 2: On open/recovery, F = R when R > 0 and F = K + 1 when R = 0.
RecoveryFloorMatchesDisk ==
    ~recoveredFloorBad

-----------------------------------------------------------------------------
\* Liveness properties (plan 011: follower budget drain, committed -> applied,
\* staged -> committed or truncated, permanently fenced -> release WAL floor).

\* reset can reuse an LSN and register the WAL again.  an earlier commit
\* or release cannot satisfy an obligation after the last reset.

\* 1. N3 follower drain: under stable open follower in the same verified term,
\*    every verified record covered by leaderCommit is eventually APPLIED
\*    (A >= l, removed from staged) and a full staged budget eventually drains.
VerifiedFollowerPrefixEventuallyDrains ==
    /\ \A l \in 1..LSNBound :
        (<>[] (OpenFollower
               /\ verifiedTerm > 0
               /\ verifiedTerm = leaderTerm
               /\ l <= MinLSN(leaderCommit, verifiedLSN)))
        => <>[](A >= l /\ ~staged[l])
    /\ []( (OpenFollower
            /\ BudgetFull
            /\ StagedCount <= StagedBudget
            /\ verifiedTerm > 0
            /\ verifiedTerm = leaderTerm
            /\ MinLSN(leaderCommit, verifiedLSN) > A)
           => <>(~BudgetFull \/ ~OpenFollower \/ verifiedTerm # leaderTerm) )

\* 2. Every committed record is eventually applied (unless reset/catchup or
\*    crash-recovery drops uncommitted/unpersisted C).
CommittedEventuallyApplied ==
    \A l \in 1..LSNBound :
        []( (l <= C /\ l > A /\ ~needsCatchup)
            => <>(A >= l \/ C < l \/ needsCatchup) )

\* 3. Every staged record is eventually committed or truncated/discarded.
StagedEventuallyCommittedOrTruncated ==
    \A l \in 1..LSNBound :
        /\ ( (<>[] (OpenPrimary /\ leaseValid /\ l <= S))
             => <>[](C >= l) )
        /\ ( (<>[] (OpenFollower
                    /\ l <= S
                    /\ l <= leaderCommit
                    /\ ((D < S /\ wal[S].id.term = leaderTerm)
                        \/ (verifiedTerm = leaderTerm /\ verifiedLSN >= l))))
             => <>[](C >= l) )
        /\ ( (<>[] (fenceState = "fenced" /\ unfencePhase = "none" /\ truncTarget = NoTruncate /\ l <= S))
             => <>[](C >= l \/ needsCatchup) )

\* 4. N9: A permanently fenced shard eventually releases its WAL floor.  this is
\*    a fairness check.  it follows from WF_vars(EnvReleaseWALFloor) as long as no
\*    action of this module disables the release while the shard stays fenced.
PermanentlyFencedReleasesWALFloor ==
    (<>[] (fenceState = "fenced" /\ unfencePhase = "none" /\ truncTarget = NoTruncate))
    => <>[](~walRegistered)

=============================================================================
