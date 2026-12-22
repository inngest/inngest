--------------------------- MODULE CatchupSession ---------------------------
(*
 * one catchup session of one follower against one primary, with a client
 * that keeps writing.  see catchup.go, catchup_delta.go and tail.go in
 * pkg/experimental/statestore/cluster.
 *
 * the primary.
 *   - the Tail keeps the last MaxTail records.  a write evicts the oldest
 *     record.
 *   - HandleCatchupStart subscribes to the Tail at the head.  the subscriber
 *     channel takes BufSize records.  the Tail never waits for a reader.  a
 *     write to a full channel closes it and marks it overflowed.
 *   - runCatchupLiveStream takes at most BatchMax records from the channel,
 *     sends them as one live batch, and waits for the answer before it reads
 *     again.  when the channel is closed by an overflow, the stream aborts
 *     the session.  when the follower answers that it is closing, the stream
 *     detaches the subscriber and stops.
 *   - HandleCatchupDone rejects the session when the subscriber overflowed,
 *     when the session was aborted, or for a stall or a lost primary role.
 *     otherwise it registers the follower as expanding from AppliedLSN+1.
 *   - the replicator sends AppliedLSN+1 and the rest of the Tail to an
 *     expanding follower.  when AppliedLSN+1 is no longer in the Tail, the
 *     follower must run catchup again.  after the follower acks the batch,
 *     the follower is InSync.
 *
 * the follower.
 *   - a delta session starts when the follower is at most DeltaCap records
 *     behind.  the primary sends records inline or in separate chunks.
 *     a full session copies the snapshot in CopySteps steps.
 *   - live batches go to catchupWAL while the session runs.
 *   - live replays catchupWAL while the live stream stays open.  it
 *     stops after MaxPasses passes, or when a later pass finds at most
 *     Converged records left.
 *   - final replay sets the receiver to closing, replays the rest of catchupWAL
 *     and sends CatchupDone.
 *   - a failed session makes the follower start a new one.
 *
 * time.  two rates bound the client.  StreamRate is the most writes between
 * two live batches of a running stream, except for MaxBursts writes in the
 * whole behaviour.  MaxBurst is the most writes per follower step that does
 * real work (an RPC, a copy chunk, or a replay batch of ReplayBatch records).
 * with ReplayCreditByRecords a replay step of k records gives k * MaxBurst /
 * ReplayBatch writes, rounded up.  without write pacing the ASSUME requires
 * MaxBurst < ReplayBatch.  with a larger MaxBurst a replay pass does not make
 * the catchupWAL backlog smaller.
 *
 * when write pacing is enabled, the primary measures the gap as
 * head - applied (= appliedLag) and live replay keeps the live stream open
 * until appliedLag <= CloseAt (clause a).  when ReplayBudget replay steps run
 * without converging, pacing starts instead of closing (clause b).  a session
 * that follows need_catchup (Tail eviction in ExpandSend) starts paced
 * (clause c).  pacing stays active until InSync or abort/reject/need_catchup
 * (clause d).  pacing activates when appliedLag has not shrunk for PaceAfter
 * passes in a row while the follower kept replaying (clause e).
 *
 * all positions are lags behind the Tail head.  a write adds one to each lag.
 * this keeps the state space finite while the client writes for ever.
 *
 * one shard and one follower.  CatchupDelta.tla checks the record hashes
 * and the WAL pins.  with both protocols enabled, MaxRejects bounds delta
 * failures and lost replies so each retry can finish.
 *
 * configs.
 *   - CatchupSession.cfg must pass.
 *   - CatchupSession_Stream.cfg checks that the follower reaches InSync
 *     when writes arrive during pulls.
 *   - CatchupSession_LiveStreamRate.cfg has StreamRate > BatchMax.  it fails
 *     EventuallyInSync.
 *   - CatchupSession_SlowReplay.cfg writes 2 records per 3 replayed with a
 *     small Tail.  it fails EventuallyInSync.
 *   - CatchupSession_BugNoUnsubscribeOnClosing.cfg must fail EventuallyInSync.
 *   - CatchupSession_BugCloseBeforeReplay.cfg must fail EventuallyInSync.
 *   - CatchupSession_WritePacing.cfg adds write pacing at slow replay
 *     rates.  it passes.
 *   - CatchupSession_PaceOnReplayBudgetExpiry.cfg has a smaller ReplayBudget.
 *     budget expiry activates write pacing, which keeps the live stream open so
 *     it passes EventuallyInSync.
 *   - CatchupSession_ReplayFasterThanWrites.cfg verifies NoPacingWhenReplayFaster
 *     with primary-measured gap (head - applied).  it passes.
 *   - CatchupSession_WritesKeepUpWithReplay.cfg tests write rate >= replay
 *     rate (MaxBurst = ReplayBatch).  it passes EventuallyInSync.
 *   - CatchupSession_Install.cfg enables EnableSnapshotProtocol = TRUE and
 *     explicitly checks every N12 (primary snapshot flush/pin/WAL-pin/
 *     pinID-bound chunk transfer/unpin) and N13 (follower install marker,
 *     indeterminate marker failure, WipeForInstall fast-fail reads, chunk
 *     write + FinalizeSnapshotFile per-file checksum check, VerifyCut +
 *     PrefixHash before RecShardReset and marker removal, coordinator reset,
 *     persist commit, WAL registration, shard-local health latch clearing ONLY
 *     at install complete while never clearing shared-WAL halt, and
 *     AbortSnapshotInstall keeping needsCatchup=TRUE) step.  it passes.
 *   - CatchupSession_BugMissingWALPin.cfg omits PinWAL(actualSnapLSN) during
 *     snapshot send; fails WALPinProtectsSnapshotTail.
 *   - CatchupSession_BugMissingPinIDBinding.cfg reads chunks from newest pin
 *     instead of session pinID; fails ChunksBoundToSinglePin.
 *   - CatchupSession_BugSkipFileChecksum.cfg skips per-file checksum check at
 *     finalize; fails NoCorruptedFileInstalled.
 *   - CatchupSession_BugSkipPrefixHashVerify.cfg skips PrefixHash check at
 *     install; fails PrefixHashVerifiedBeforeReset.
 *   - CatchupSession_BugSkipVerifyCut.cfg skips VerifyCut across file
 *     families before reset/marker removal; fails
 *     CutVerifiedBeforeResetAndMarkerRemoval.
 *   - CatchupSession_BugInstallClearsSharedWALHalt.cfg clears shared-WAL halt
 *     on shard install completion; fails SharedWALHaltNeverClearedByInstall.
 *   - CatchupSession_BugClearHealthBeforeComplete.cfg clears shard-local fatal
 *     health latch during WipeForInstall before install completion; fails
 *     HealthLatchOnlyClearedAtComplete.
 *   - CatchupSession_BugReadProceedsDuringWipe.cfg allows concurrent follower
 *     reads to proceed during WipeForInstall instead of failing fast; fails
 *     WipeFencesAndFailsReadsFast.
 *
 * run.
 *   everystate -workers 14 -config CatchupSession.cfg CatchupSession.tla
 *)
EXTENDS Naturals

CONSTANTS
    MaxTail,                      \* records in the Tail ring
    BufSize,                      \* records in the subscriber channel
    BatchMax,                     \* records in one live batch, defaultCatchupLiveBatchMax
    StreamRate,                   \* client writes between two live batches
    MaxBursts,                    \* writes above StreamRate in the whole behaviour
    MaxBurst,                     \* client writes per follower work step
    ReplayBatch,                  \* records that one replay step applies
    CopySteps,                    \* follower steps of a full snapshot copy
    DeltaCap,                     \* largest lag that a delta session accepts
    MaxPasses,                    \* live replay passes, catchupPreCloseMaxPasses
    Converged,                    \* catchupPreCloseConvergedRecords
    MaxRejects,                   \* CatchupDone rejects for a stall or a lost role
    MaxStalls,                    \* follower pauses that give the client MaxBurst writes
    LagCap,                       \* lags at or above LagCap are stored as LagCap
    BugNoUnsubscribeOnClosing,    \* the stream stops on closing and keeps the subscriber
    BugCloseBeforeReplay,         \* final replay starts with no live replay
    PaceWrites,                     \* enable the close rule based on the gap and write pacing
    CloseAt,                      \* the primary closes when primary gap (head - applied) <= CloseAt
    ReplayBudget,                     \* the primary starts pacing after this many live replay steps
    PaceAfter,                    \* the primary paces after this many passes with no smaller gap
    PacedBurst,                   \* client writes per follower work step while paced
    ReplayCreditByRecords,        \* a replay step of fewer records gives fewer writes
    PrewarmOnOverflow,            \* copy-only prewarm + SST reuse + overflow pacing
    PacedStreamRate,              \* client writes between live batches while paced
    BugPrewarmDoneWithoutLive,    \* bug: prewarm session finishes CatchupDone with no live stream
    EnableSnapshotProtocol,       \* enable explicit N12 (snapshot send) & N13 (snapshot install) steps
    MaxInstallFaults,             \* bound on transient N13 faults (indeterminate marker, corrupt file, bad cut/hash)
    BugMissingWALPin,             \* N12 bug: PinSnapshotWithHandle omits PinWAL(actualSnapLSN)
    BugMissingPinIDBinding,       \* N12 bug: ReadSnapshotChunkForPin reads newest pin cut instead of session pinID
    BugSkipFileChecksum,          \* N13 bug: FinalizeSnapshotFile skips per-file checksum verification
    BugSkipPrefixHashVerify,      \* N13 bug: install skips PrefixHash verification before WAL reset/marker removal
    BugSkipVerifyCut,             \* N13 bug: install skips VerifyCut(manifest, opened) before WAL reset/marker removal
    AllowSharedWALHalt,           \* enable FollowerSharedWALHalt fault (FALSE in liveness configs)
    BugInstallClearsSharedWALHalt,\* N13 bug: FollowerCompleteInstall erroneously clears fSharedWALHalted
    BugClearHealthBeforeComplete, \* N13 bug: FollowerWipeForInstall clears fHealthLatched before FollowerCompleteInstall
    BugReadProceedsDuringWipe     \* N13 bug: FollowerClientRead proceeds during WipeForInstall instead of fast-failing

ASSUME
    /\ MaxTail \in Nat \ {0}
    /\ BufSize \in Nat \ {0}
    /\ BatchMax \in Nat \ {0}
    /\ StreamRate \in Nat \ {0}
    /\ MaxBursts \in Nat
    /\ MaxBurst \in Nat \ {0}
    /\ ReplayBatch \in Nat \ {0}
    /\ PaceWrites \/ MaxBurst < ReplayBatch
    /\ PaceWrites \in BOOLEAN
    /\ CloseAt \in Nat
    /\ ReplayBudget \in Nat \ {0}
    /\ PaceAfter \in Nat \ {0}
    /\ PacedBurst \in 1..MaxBurst
    /\ PacedBurst < ReplayBatch
    /\ CopySteps \in Nat
    /\ DeltaCap \in Nat
    /\ MaxPasses \in Nat \ {0}
    /\ Converged \in Nat
    /\ MaxRejects \in Nat
    /\ MaxStalls \in Nat
    /\ LagCap > MaxTail /\ LagCap > DeltaCap
    /\ BugNoUnsubscribeOnClosing \in BOOLEAN
    /\ BugCloseBeforeReplay \in BOOLEAN
    /\ ReplayCreditByRecords \in BOOLEAN
    /\ PrewarmOnOverflow \in BOOLEAN
    /\ PacedStreamRate \in 1..StreamRate
    /\ BugPrewarmDoneWithoutLive \in BOOLEAN
    /\ EnableSnapshotProtocol \in BOOLEAN
    /\ MaxInstallFaults \in Nat
    /\ BugMissingWALPin \in BOOLEAN
    /\ BugMissingPinIDBinding \in BOOLEAN
    /\ BugSkipFileChecksum \in BOOLEAN
    /\ BugSkipPrefixHashVerify \in BOOLEAN
    /\ BugSkipVerifyCut \in BOOLEAN
    /\ AllowSharedWALHalt \in BOOLEAN
    /\ BugInstallClearsSharedWALHalt \in BOOLEAN
    /\ BugClearHealthBeforeComplete \in BOOLEAN
    /\ BugReadProceedsDuringWipe \in BOOLEAN

VARIABLES
    credit,       \* writes that the client can make before the next follower step
    sinceSend,    \* writes since the stream sent its last live batch
    bursts,       \* writes above StreamRate so far
    fPhase,       \* the follower phase
    appliedLag,   \* head minus the applied LSN of the follower
    snapLag,      \* head minus snapLSN during snapshot or delta transfer
    walLag,       \* head minus the last LSN in catchupWAL
    targetLag,    \* head minus the last LSN that the current replay pass applies
    sentLag,      \* head minus the last LSN that the replicator sent
    replaying,    \* a live replay pass is in progress
    passes,       \* live replay passes done
    copyLeft,     \* copy steps left in a full session
    recvClosing,  \* the follower receiver refuses live batches
    sub,          \* the Tail subscriber of the session
    buf,          \* records in the subscriber channel
    streamOn,     \* runCatchupLiveStream runs
    inflight,     \* a live batch waits for its answer
    inflightLag,  \* head minus the last LSN in the live batch
    aborted,      \* the primary aborted the session
    rejects,      \* CatchupDone rejects for a stall or a lost role
    stalls,       \* follower pauses so far
    gap,          \* the follower applied a record past one that it did not get
    liveReplaySteps,      \* live replay steps in this session
    prevGap,      \* primary gap (head - applied) at the previous pass
    noShrink,     \* consecutive passes with no smaller primary gap
    paced,        \* the primary paces the client writes of the shard
    pacedEver,    \* the primary paced the client at least once
    needCatchup,  \* the previous session ended in need_catchup or live overflow
    prewarmed,    \* PrewarmOnOverflow: immutable SSTs cached from a prewarm pass
    \* EnableSnapshotProtocol checks the snapshot files and install marker.
    \* StreamDelta checks the follower state between retries.
    snapSendPhase,          \* "idle" | "need_flush" | "flushed" | "pinned"
    walPinned,              \* TRUE while primary uses PinWAL(actualSnapLSN)
    walRetainedLag,         \* lag of oldest primary WAL record still retained
    sessionPinCut,          \* cut ID bound to this session's pinID (0 when unpinned, 1..2 when pinned)
    latestCut,              \* newest snapshot cut ID on primary (1..2; flipped by overlapping catchup)
    recvChunkCut,           \* 0=none, 1=cut1, 2=cut2, 3=mixed cuts
    installPhase,           \* "idle"|"need_marker"|"marker_written"|"wiped"|"chunks_done"|"finalized"|"cut_verified"|"verified"|"wal_reset"|"coord_reset"|"commit_persisted"|"marker_removed"
    installFaults,          \* count of transient N13 faults injected so far (<= MaxInstallFaults)
    fInstallMarker,         \* durable install marker on follower disk
    fFenced,                \* the store rejects writes until the follower receives Done
    fModeCatchup,           \* the replica rejects MsgReplBatch while in ModeCatchup
    fReceiver,              \* the last transfer or the failure that requires a snapshot
    fStalled,               \* MarkStalled keeps a verified prefix available on retry
    fFatalDiverged,         \* SetNeedsCatchup sets this latch but MarkStalled leaves it clear
    fApplyIncomplete,       \* follower hit ErrApplyIncomplete during catchup replay
    fA1Escalated,           \* A1 shared-WAL reclaim escalated fenced follower (marker + ForgetShard)
    fReadsFailFast,         \* WipeForInstall fails reads immediately with transient error
    fNeedsCatchup,          \* the store clears its latch at install completion
    fWALRegistered,         \* follower WAL registration (registered ONLY at install complete)
    fileCorrupted,          \* staged snapshot file suffered corruption before FinalizeSnapshotFile
    blockCutID,             \* SnapshotFamilyBlock cut ID on follower (0=none, 1..2=cut ID)
    auxCutID,               \* SnapshotFamilyAux cut ID on follower (0=none, 1..2=cut ID)
    prefixHashValid,        \* snapshot PrefixHash matches expected cluster history
    cutVerified,            \* TRUE once VerifyCut(manifest, opened) succeeded
    prefixHashVerified,     \* TRUE once PrefixHash verification succeeded
    fHealthLatched,              \* follower shard-local fatal health latch
    fHealthLatchedAtInstallStart,\* whether fHealthLatched was set when install started (marker written)
    fSharedWALHalted,            \* follower shared-WAL halt latch (never cleared by shard install)
    fSharedWALHaltEver,          \* ghost: shared-WAL halt occurred on this follower
    abortedInstall,              \* ghost: last snapshot install aborted and has not yet completed
    readFastFailed,              \* a concurrent client read fast-failed during the current wipe
    readObservedWipe             \* a concurrent client read proceeded during wipe and observed wiped state

followerVars == <<fModeCatchup, fReceiver, fStalled, fFatalDiverged, fApplyIncomplete, fA1Escalated>>

snapshotFields == <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut, latestCut,
              recvChunkCut, installPhase, installFaults, fInstallMarker,
              fReadsFailFast, fNeedsCatchup, fWALRegistered, fileCorrupted,
              blockCutID, auxCutID, prefixHashValid, cutVerified, prefixHashVerified,
              fHealthLatched, fHealthLatchedAtInstallStart, fSharedWALHalted,
              fSharedWALHaltEver, abortedInstall, readFastFailed, readObservedWipe>>

snapVars == <<snapshotFields, fFenced>>

vars == <<fModeCatchup, fReceiver, fStalled, fFatalDiverged, fApplyIncomplete, fA1Escalated,
          credit, sinceSend, bursts, fPhase, appliedLag, snapLag, walLag, targetLag,
          sentLag, replaying, passes, copyLeft, recvClosing, sub, buf,
          streamOn, inflight, inflightLag, aborted, rejects, stalls, gap,
          liveReplaySteps, prevGap, noShrink, paced, pacedEver, needCatchup, prewarmed,
          snapSendPhase, walPinned, walRetainedLag, sessionPinCut, latestCut,
          recvChunkCut, installPhase, installFaults, fInstallMarker, fFenced,
          fReadsFailFast, fNeedsCatchup, fWALRegistered, fileCorrupted,
          blockCutID, auxCutID, prefixHashValid, cutVerified, prefixHashVerified,
          fHealthLatched, fHealthLatchedAtInstallStart, fSharedWALHalted,
          fSharedWALHaltEver, abortedInstall, readFastFailed, readObservedWipe>>

pacingVars == <<liveReplaySteps, prevGap, noShrink, paced, pacedEver, needCatchup, prewarmed>>

SnapSendPhases == {"idle", "need_flush", "flushed", "pinned"}
InstallPhases == {"idle", "need_marker", "marker_written", "wiped", "chunks_done",
                  "finalized", "cut_verified", "verified", "wal_reset",
                  "coord_reset", "commit_persisted", "marker_removed",
                  "marker_remove_failed"}

\* Multi-family cut consistency: both SnapshotFamilyBlock and SnapshotFamilyAux
\* were opened from the same non-zero snapshot cut ID.
CutConsistent ==
    blockCutID > 0 /\ auxCutID > 0 /\ blockCutID = auxCutID

\* the default keeps inline replies for peers that do not advertise streaming.
\* CatchupSession_Stream.cfg enables writes between pulls.
StreamDelta == FALSE
BugDeltaFence == "none"
EnableReplayAndA1 == FALSE
BugDoneAfterApplyIncomplete == FALSE
BugA1EscalateUnfencesSession == FALSE
DeltaFailures == {"invalid", "stage_limit", "missing", "apply_incomplete", "a1_escalated"}
AcceptsReplBatch == ~fModeCatchup
NeedsCatchup == fNeedsCatchup \/ fFatalDiverged \/ fStalled \/ fApplyIncomplete \/ fA1Escalated

Phases == {"idle", "copy", "delta", "prewarm", "pre", "post", "doneSent", "expanding", "acking",
           "insync"}
SessionPhases == {"copy", "delta", "pre", "post", "doneSent"}
Lags == 0..LagCap

Min(a, b) == IF a < b THEN a ELSE b
Inc(x) == IF x >= LagCap THEN LagCap ELSE x + 1

TypeOK ==
    /\ credit \in 0..MaxBurst
    /\ sinceSend \in 0..(StreamRate + MaxBursts)
    /\ bursts \in 0..MaxBursts
    /\ fPhase \in Phases
    /\ appliedLag \in Lags
    /\ snapLag \in Lags
    /\ walLag \in Lags
    /\ targetLag \in Lags
    /\ sentLag \in Lags
    /\ replaying \in BOOLEAN
    /\ passes \in 0..MaxPasses
    /\ copyLeft \in 0..CopySteps
    /\ recvClosing \in BOOLEAN
    /\ sub \in {"none", "active", "overflowed", "skipped"}
    /\ buf \in 0..BufSize
    /\ streamOn \in BOOLEAN
    /\ inflight \in BOOLEAN
    /\ inflightLag \in Lags
    /\ aborted \in BOOLEAN
    /\ rejects \in 0..MaxRejects
    /\ stalls \in 0..MaxStalls
    /\ gap \in BOOLEAN
    /\ liveReplaySteps \in 0..ReplayBudget
    /\ prevGap \in Lags
    /\ noShrink \in 0..PaceAfter
    /\ paced \in BOOLEAN
    /\ pacedEver \in BOOLEAN
    /\ needCatchup \in BOOLEAN
    /\ prewarmed \in BOOLEAN
    /\ snapSendPhase \in SnapSendPhases
    /\ walPinned \in BOOLEAN
    /\ walRetainedLag \in Lags
    /\ sessionPinCut \in 0..2
    /\ latestCut \in 1..2
    /\ recvChunkCut \in 0..3
    /\ installPhase \in InstallPhases
    /\ installFaults \in 0..MaxInstallFaults
    /\ fInstallMarker \in BOOLEAN
    /\ fFenced \in BOOLEAN
    /\ fModeCatchup \in BOOLEAN
    /\ fReceiver \in {"open", "stream", "partial", "inline", "snapshot", "fallback", "inline_failed"} \cup DeltaFailures
    /\ fStalled \in BOOLEAN
    /\ fFatalDiverged \in BOOLEAN
    /\ fApplyIncomplete \in BOOLEAN
    /\ fA1Escalated \in BOOLEAN
    /\ fReadsFailFast \in BOOLEAN
    /\ fNeedsCatchup \in BOOLEAN
    /\ fWALRegistered \in BOOLEAN
    /\ fileCorrupted \in BOOLEAN
    /\ blockCutID \in 0..2
    /\ auxCutID \in 0..2
    /\ prefixHashValid \in BOOLEAN
    /\ cutVerified \in BOOLEAN
    /\ prefixHashVerified \in BOOLEAN
    /\ fHealthLatched \in BOOLEAN
    /\ fHealthLatchedAtInstallStart \in BOOLEAN
    /\ fSharedWALHalted \in BOOLEAN
    /\ fSharedWALHaltEver \in BOOLEAN
    /\ abortedInstall \in BOOLEAN
    /\ readFastFailed \in BOOLEAN
    /\ readObservedWipe \in BOOLEAN

InSync == fPhase = "insync"

\* a fresh follower starts at LagCap and needs a full session.  a restarted
\* follower can start close enough for a delta session.
Init ==
    /\ credit = MaxBurst
    /\ sinceSend = 0
    /\ bursts = 0
    /\ fPhase = "idle"
    /\ appliedLag \in {LagCap} \cup 0..(DeltaCap + 1)
    /\ snapLag = 0
    /\ walLag = 0
    /\ targetLag = 0
    /\ sentLag = 0
    /\ replaying = FALSE
    /\ passes = 0
    /\ copyLeft = 0
    /\ recvClosing = FALSE
    /\ sub = "none"
    /\ buf = 0
    /\ streamOn = FALSE
    /\ inflight = FALSE
    /\ inflightLag = 0
    /\ aborted = FALSE
    /\ rejects = 0
    /\ stalls = 0
    /\ gap = FALSE
    /\ liveReplaySteps = 0
    /\ prevGap = LagCap
    /\ noShrink = 0
    /\ paced = FALSE
    /\ pacedEver = FALSE
    /\ needCatchup = FALSE
    /\ prewarmed = FALSE
    /\ snapSendPhase = "idle"
    /\ walPinned = FALSE
    /\ walRetainedLag = 0
    /\ sessionPinCut = 0
    /\ latestCut = 1
    /\ recvChunkCut = 0
    /\ installPhase = "idle"
    /\ installFaults = 0
    /\ fInstallMarker = FALSE
    /\ fFenced = FALSE
    /\ fModeCatchup = FALSE
    /\ fReceiver = "open"
    /\ fStalled = FALSE
    /\ fFatalDiverged = FALSE
    /\ fApplyIncomplete = FALSE
    /\ fA1Escalated = FALSE
    /\ fReadsFailFast = FALSE
    /\ fNeedsCatchup = (EnableSnapshotProtocol /\ appliedLag > DeltaCap)
    /\ fWALRegistered = (EnableSnapshotProtocol /\ appliedLag <= DeltaCap)
    /\ fileCorrupted = FALSE
    /\ blockCutID = 0
    /\ auxCutID = 0
    /\ prefixHashValid = TRUE
    /\ cutVerified = FALSE
    /\ prefixHashVerified = FALSE
    /\ fHealthLatched = FALSE
    /\ fHealthLatchedAtInstallStart = FALSE
    /\ fSharedWALHalted = FALSE
    /\ fSharedWALHaltEver = FALSE
    /\ abortedInstall = FALSE
    /\ readFastFailed = FALSE
    /\ readObservedWipe = FALSE

\* unpin primary snapshot handle + WAL pin and clear ephemeral N12/N13 session
\* fields (leaving durable marker, needsCatchup, health latches, and fault count
\* intact for the caller to update explicitly).
ClearSnapshotSession ==
    /\ snapSendPhase' = "idle"
    /\ walPinned' = FALSE
    /\ walRetainedLag' = 0
    /\ sessionPinCut' = 0
    /\ recvChunkCut' = 0
    /\ installPhase' = "idle"
    /\ fReadsFailFast' = FALSE
    /\ fileCorrupted' = FALSE
    /\ blockCutID' = 0
    /\ auxCutID' = 0
    /\ prefixHashValid' = TRUE
    /\ cutVerified' = FALSE
    /\ prefixHashVerified' = FALSE
    /\ fHealthLatchedAtInstallStart' = FALSE
    /\ readFastFailed' = FALSE

\* reset replay counters when the session starts or the stream closes.
ResetReplayState ==
    /\ liveReplaySteps' = 0
    /\ prevGap' = LagCap
    /\ noShrink' = 0

\* the credit that a follower work step gives the client.
Refill == IF paced THEN PacedBurst ELSE MaxBurst

\* the credit of a replay step that applies k records.  with
\* ReplayCreditByRecords a short last batch of a pass gives the client fewer
\* writes, because it takes less time.
ReplayRefill(k) ==
    IF ReplayCreditByRecords
      THEN (k * Refill + ReplayBatch - 1) \div ReplayBatch
      ELSE Refill

\* clears stream and replay state when a session ends.
ClearStream ==
    /\ sub' = "none"
    /\ buf' = 0
    /\ streamOn' = FALSE
    /\ inflight' = FALSE
    /\ inflightLag' = 0
    /\ sinceSend' = 0
    /\ walLag' = 0
    /\ targetLag' = 0
    /\ snapLag' = 0
    /\ recvClosing' = FALSE
    /\ replaying' = FALSE
    /\ passes' = 0
    /\ copyLeft' = 0
    /\ ResetReplayState

\* the state of a session that aborted.  pacing ends immediately on abort (clause d).
EndSession ==
    /\ ClearStream
    /\ paced' = FALSE
    /\ UNCHANGED <<pacedEver, needCatchup, prewarmed>>

-----------------------------------------------------------------------------
\* the client.

\* a write moves the head, so every lag grows by one.  a lag that the
\* current phase does not use stays as it is.  the Tail pushes the record to
\* an active subscriber, or closes a full one.
Write ==
    LET curStreamRate == IF paced /\ PrewarmOnOverflow THEN PacedStreamRate ELSE StreamRate
        over == streamOn /\ sinceSend >= curStreamRate
    IN
    /\ credit > 0
    /\ over => bursts < MaxBursts
    /\ bursts' = IF over THEN bursts + 1 ELSE bursts
    /\ credit' = credit - 1
    /\ sinceSend' = IF streamOn THEN sinceSend + 1 ELSE sinceSend
    /\ appliedLag' = Inc(appliedLag)
    /\ snapLag' = IF fPhase \in {"copy", "delta", "prewarm"} THEN Inc(snapLag) ELSE snapLag
    /\ walLag' = IF fPhase \in SessionPhases THEN Inc(walLag) ELSE walLag
    /\ targetLag' = IF fPhase \in SessionPhases THEN Inc(targetLag) ELSE targetLag
    /\ sentLag' = IF fPhase = "acking" THEN Inc(sentLag) ELSE sentLag
    /\ inflightLag' = IF inflight THEN Inc(inflightLag) ELSE inflightLag
    /\ IF sub = "active"
         THEN IF buf < BufSize
                THEN /\ buf' = buf + 1
                     /\ UNCHANGED sub
                ELSE /\ sub' = "overflowed"
                     /\ UNCHANGED buf
         ELSE UNCHANGED <<sub, buf>>
    /\ UNCHANGED <<fPhase, replaying, passes, copyLeft, recvClosing, streamOn,
                   inflight, aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ walRetainedLag' = IF EnableSnapshotProtocol /\ fPhase = "copy"
                           THEN Inc(walRetainedLag)
                           ELSE walRetainedLag
    /\ UNCHANGED <<snapSendPhase, walPinned, sessionPinCut, latestCut,
                   recvChunkCut, installPhase, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

-----------------------------------------------------------------------------
\* the primary.

\* runCatchupLiveStream sends the oldest records of the channel as one batch.
Send ==
    LET k == Min(buf, BatchMax)
    IN
    /\ streamOn
    /\ sub = "active"
    /\ ~inflight
    /\ buf > 0
    /\ inflight' = TRUE
    /\ inflightLag' = buf - k
    /\ buf' = buf - k
    /\ sinceSend' = 0
    /\ UNCHANGED <<credit, fPhase, appliedLag, snapLag, walLag, targetLag,
                   sentLag, replaying, passes, copyLeft, recvClosing, sub,
                   streamOn, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* the follower answers a live batch.  an open receiver appends it to
\* catchupWAL.  a closing receiver refuses it, and the stream detaches the
\* subscriber and stops.  without the detach, later writes fill a channel
\* that nobody reads, and CatchupDone fails.
Answer ==
    /\ inflight
    /\ inflight' = FALSE
    /\ IF ~recvClosing
         THEN /\ walLag' = inflightLag
              /\ UNCHANGED <<sub, buf, streamOn>>
         ELSE /\ streamOn' = FALSE
              /\ sub' = IF sub = "active" /\ ~BugNoUnsubscribeOnClosing
                          THEN "none"
                          ELSE sub
              /\ buf' = IF sub' = "none" THEN 0 ELSE buf
              /\ UNCHANGED walLag
    /\ UNCHANGED <<credit, sinceSend, fPhase, appliedLag, snapLag, targetLag,
                   sentLag, replaying, passes, copyLeft, recvClosing,
                   inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* the stream finds its channel closed by an overflow and aborts the session
\* at once.  abortCatchupSession removes the subscriber and releases pacing.
StreamSeesOverflow ==
    /\ streamOn
    /\ sub = "overflowed"
    /\ ~inflight
    /\ aborted' = TRUE
    /\ streamOn' = FALSE
    /\ sub' = "none"
    /\ buf' = 0
    /\ paced' = FALSE
    /\ needCatchup' = IF PrewarmOnOverflow THEN TRUE ELSE needCatchup
    /\ UNCHANGED <<credit, sinceSend, fPhase, appliedLag, snapLag, walLag,
                   targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, inflight, inflightLag, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED <<liveReplaySteps, prevGap, noShrink, pacedEver, prewarmed>>
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* HandleCatchupDone.  it rejects on an overflow mark, on an abort, on a
\* copy-only SkipLiveStream session (unless BugPrewarmDoneWithoutLive disables
\* that guard), or for a stall or a lost primary role.  closeAndUnpin cancels a
\* running stream, which aborts the session when its channel overflowed.  with
\* write pacing enabled, it stays active during expansion until InSync or need_catchup
\* (clause d), and ends immediately on reject/abort.
HandleDone ==
    /\ fPhase = "doneSent"
    /\ \E other \in BOOLEAN :
         /\ other => rejects < MaxRejects
         /\ rejects' = IF other THEN rejects + 1 ELSE rejects
         /\ LET reject == \/ sub = "overflowed"
                          \/ (sub = "skipped" /\ ~BugPrewarmDoneWithoutLive)
                          \/ aborted
                          \/ (streamOn /\ sub = "overflowed")
                          \/ (fApplyIncomplete /\ ~BugDoneAfterApplyIncomplete)
                          \/ (fA1Escalated /\ ~BugA1EscalateUnfencesSession)
                          \/ other
            IN /\ fPhase' = IF reject THEN "idle" ELSE "expanding"
               /\ fFenced' = IF reject THEN fFenced ELSE FALSE
               /\ fModeCatchup' = (reject /\ fModeCatchup)
               /\ fReceiver' = CASE ~reject -> "open"
                                    [] fReceiver = "inline" -> "inline_failed"
                                    [] OTHER -> fReceiver
               /\ fStalled' = (reject /\ fReceiver = "stream" /\ fStalled)
               /\ fFatalDiverged' = (reject /\ (fFatalDiverged \/ fReceiver = "inline"))
               /\ paced' = IF reject \/ ~PaceWrites THEN FALSE ELSE paced
               /\ needCatchup' = IF PrewarmOnOverflow /\ sub = "overflowed" THEN TRUE ELSE needCatchup
               /\ gap' = IF ~reject /\ sub = "skipped" /\ appliedLag > 0 THEN TRUE ELSE gap
    /\ ClearStream
    /\ UNCHANGED <<pacedEver, prewarmed>>
    /\ UNCHANGED <<credit, appliedLag, sentLag, aborted>>
    /\ UNCHANGED <<bursts, stalls, fApplyIncomplete, fA1Escalated>>
    /\ UNCHANGED snapshotFields

\* the primary registered the peer but the follower did not get the reply.
\* its next start can use the verified prefix while MsgReplBatch stays blocked.
LoseDoneReply ==
    /\ StreamDelta
    /\ fPhase = "doneSent"
    /\ fReceiver = "stream"
    /\ ~aborted /\ sub # "overflowed"
    /\ rejects < MaxRejects
    /\ rejects' = rejects + 1
    /\ fPhase' = "idle"
    /\ EndSession
    /\ fModeCatchup' = (NeedsCatchup /\ BugDeltaFence # "early_batch")
    /\ UNCHANGED <<credit, appliedLag, sentLag, aborted, bursts, stalls, gap,
                   fReceiver, fStalled, fFatalDiverged, fApplyIncomplete, fA1Escalated>>
    /\ UNCHANGED snapVars

\* the replicator sends AppliedLSN+1 and the rest of the Tail.  the Tail has
\* AppliedLSN+1 only while appliedLag is at most MaxTail.  on Tail eviction
\* (need_catchup), pacing turns off while idle and needCatchup is latched so
\* the next session starts paced (clauses c and d).
ExpandSend ==
    /\ fPhase = "expanding"
    /\ IF appliedLag > MaxTail
         THEN /\ fPhase' = "idle"
              /\ paced' = FALSE
              /\ needCatchup' = (PaceWrites \/ PrewarmOnOverflow)
              /\ UNCHANGED <<sentLag, gap, liveReplaySteps, prevGap, noShrink, pacedEver, prewarmed>>
         ELSE /\ fPhase' = "acking"
              /\ sentLag' = 0
              /\ gap' = (gap \/ appliedLag > MaxTail)
              /\ UNCHANGED pacingVars
    /\ UNCHANGED <<credit, sinceSend, appliedLag, snapLag, walLag, targetLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

-----------------------------------------------------------------------------
\* the follower.  a step that does real work gives the client MaxBurst writes.

\* CatchupStart subscribes at the head so live writes can arrive before
\* the first delta record.  only an inline reply applies the delta here.
Start ==
    LET startPaced == (PaceWrites \/ PrewarmOnOverflow) /\ needCatchup
        fullSteps == IF PrewarmOnOverflow /\ prewarmed /\ copyLeft > 0 THEN copyLeft ELSE CopySteps
    IN
    /\ fPhase = "idle"
    /\ credit' = IF startPaced THEN PacedBurst ELSE MaxBurst
    /\ sub' = "active"
    /\ buf' = 0
    /\ streamOn' = TRUE
    /\ inflight' = FALSE
    /\ inflightLag' = 0
    /\ sinceSend' = 0
    /\ aborted' = FALSE
    /\ recvClosing' = FALSE
    /\ walLag' = 0
    /\ snapLag' = 0
    /\ replaying' = FALSE
    /\ passes' = 0
    /\ fModeCatchup' = StreamDelta
    /\ fFenced' = (StreamDelta \/ fFenced)
    /\ IF appliedLag <= DeltaCap /\ ~(EnableSnapshotProtocol /\ (fHealthLatched \/ fNeedsCatchup))
          /\ ~fApplyIncomplete /\ ~fA1Escalated
          /\ (~fFatalDiverged \/ BugDeltaFence = "retry_delta")
         THEN /\ fPhase' = IF StreamDelta /\ appliedLag > 0 THEN "delta" ELSE "pre"
              /\ gap' = (gap \/ appliedLag > DeltaCap)
              /\ appliedLag' = IF StreamDelta THEN appliedLag ELSE 0
              /\ copyLeft' = 0
              /\ fReceiver' = CASE ~StreamDelta -> "open"
                                   [] appliedLag > 0 -> "stream"
                                   [] OTHER -> "inline"
              /\ fStalled' = IF StreamDelta /\ appliedLag > 0
                               THEN (BugDeltaFence # "skip_stalled") ELSE fStalled
              /\ fFatalDiverged' = fFatalDiverged
              /\ UNCHANGED snapshotFields
         ELSE /\ fPhase' = "copy"
              /\ fReceiver' = CASE ~StreamDelta -> "open"
                                   [] fReceiver \in DeltaFailures \cup {"fallback"} -> "fallback"
                                   [] OTHER -> "snapshot"
              /\ fStalled' = FALSE
              /\ fFatalDiverged' = StreamDelta
              /\ copyLeft' = fullSteps
              /\ UNCHANGED <<appliedLag, gap>>
              /\ IF EnableSnapshotProtocol
                   THEN /\ snapSendPhase' = "need_flush"
                        /\ walPinned' = FALSE
                        /\ walRetainedLag' = 1
                        /\ sessionPinCut' = 0
                        /\ recvChunkCut' = 0
                        /\ installPhase' = "need_marker"
                        /\ fReadsFailFast' = FALSE
                        /\ fNeedsCatchup' = TRUE
                        /\ fileCorrupted' = FALSE
                        /\ blockCutID' = 0
                        /\ auxCutID' = 0
                        /\ prefixHashValid' = TRUE
                        /\ cutVerified' = FALSE
                        /\ prefixHashVerified' = FALSE
                        /\ fHealthLatchedAtInstallStart' = FALSE
                        /\ readFastFailed' = FALSE
                        /\ UNCHANGED <<latestCut, installFaults, fInstallMarker,
                                       fWALRegistered, fHealthLatched,
                                       fSharedWALHalted, fSharedWALHaltEver,
                                       abortedInstall, readObservedWipe>>
                   ELSE UNCHANGED snapshotFields
    /\ ResetReplayState
    /\ paced' = startPaced
    /\ pacedEver' = (pacedEver \/ startPaced)
    /\ UNCHANGED <<targetLag, sentLag, rejects, needCatchup, prewarmed>>
    /\ UNCHANGED <<bursts, stalls, fApplyIncomplete, fA1Escalated>>

\* the next RPC of the follower fails after the primary aborted the session.
\* with PrewarmOnOverflow, an abort during cold copy enters a copy-only prewarm
\* pass (SkipLiveStream) without attaching a Tail subscriber so remaining
\* immutable SSTs finish transferring without overflowing the live buffer.
\* with EnableSnapshotProtocol, an abort during copy (before local WAL reset)
\* unpins primary snapshot+WAL, preserves installMarker/health latches, and
\* leaves fNeedsCatchup=TRUE.
SeeAbort ==
    /\ fPhase \in {"copy", "delta", "pre", "post"}
    /\ aborted
    /\ (EnableSnapshotProtocol /\ fPhase = "copy") =>
         installPhase \in {"need_marker", "marker_written", "wiped", "chunks_done", "finalized", "cut_verified"}
    /\ IF PrewarmOnOverflow /\ fPhase = "copy"
         THEN /\ fPhase' = "prewarm"
              /\ credit' = IF prewarmed THEN PacedBurst ELSE MaxBurst
              /\ sub' = "skipped"
              /\ buf' = 0
              /\ streamOn' = FALSE
              /\ inflight' = FALSE
              /\ inflightLag' = 0
              /\ sinceSend' = 0
              /\ walLag' = 0
              /\ targetLag' = 0
              /\ snapLag' = 0
              /\ recvClosing' = FALSE
              /\ replaying' = FALSE
              /\ passes' = 0
              /\ copyLeft' = IF copyLeft > 0 THEN copyLeft ELSE IF CopySteps > 0 THEN 1 ELSE 0
              /\ aborted' = FALSE
              /\ ResetReplayState
              /\ paced' = prewarmed
              /\ pacedEver' = (pacedEver \/ prewarmed)
              /\ UNCHANGED <<needCatchup, prewarmed>>
              /\ UNCHANGED snapVars
         ELSE /\ fPhase' = "idle"
              /\ credit' = Refill
              /\ EndSession
              /\ UNCHANGED aborted
              /\ IF EnableSnapshotProtocol /\ fPhase = "copy"
                   THEN /\ ClearSnapshotSession
                        /\ fNeedsCatchup' = TRUE
                        /\ abortedInstall' = TRUE
                        /\ UNCHANGED <<latestCut, installFaults, fInstallMarker,
                                       fFenced, fWALRegistered, fHealthLatched,
                                       fSharedWALHalted, fSharedWALHaltEver,
                                       readObservedWipe>>
                   ELSE UNCHANGED snapVars
    /\ UNCHANGED <<appliedLag, sentLag, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED followerVars

\* copy-only prewarm pass (SkipLiveStream): transfers remaining immutable SSTs
\* with no live Tail subscriber attached (cannot overflow live buffer).
PrewarmCopyStep ==
    /\ PrewarmOnOverflow
    /\ fPhase = "prewarm"
    /\ copyLeft > 0
    /\ copyLeft' = copyLeft - 1
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, fPhase, appliedLag, snapLag, walLag, targetLag,
                   sentLag, replaying, passes, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* prewarm finishes and closes its copy-only session (Abort=true) with
\* immutable SSTs cached (prewarmed'=TRUE), returning to idle for the final
\* live round.  only a prewarm whose delta stayed within DeltaCap or that ran
\* paced shrinks the next live round's cold copy to 1 delta step; an unpaced
\* prewarm under heavy writes keeps CopySteps until a paced prewarm runs.
\* with BugPrewarmDoneWithoutLive, the follower erroneously sends CatchupDone
\* on the SkipLiveStream (sub="skipped") session and HandleDone fails to reject
\* it, losing writes that occurred during prewarm.
PrewarmFinish ==
    /\ PrewarmOnOverflow
    /\ fPhase = "prewarm"
    /\ copyLeft = 0
    /\ IF BugPrewarmDoneWithoutLive
         THEN /\ fPhase' = "doneSent"
              /\ appliedLag' = snapLag
              /\ snapLag' = 0
              /\ paced' = FALSE
              /\ UNCHANGED <<sub, prewarmed, copyLeft>>
         ELSE /\ fPhase' = "idle"
              /\ sub' = "none"
              /\ snapLag' = 0
              /\ prewarmed' = TRUE
              /\ paced' = FALSE
              /\ copyLeft' = IF (snapLag <= DeltaCap \/ paced) /\ CopySteps > 0 THEN 1 ELSE CopySteps
              /\ UNCHANGED appliedLag
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, walLag, targetLag, sentLag, replaying, passes,
                   recvClosing, buf, streamOn, inflight,
                   inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED <<liveReplaySteps, prevGap, noShrink, pacedEver, needCatchup>>
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* each pull applies one historical record.  live writes change both lags,
\* so the last pull still ends at the LSN captured by Start.
DeltaChunk ==
    /\ StreamDelta
    /\ fPhase = "delta"
    /\ ~aborted
    /\ appliedLag > snapLag
    /\ appliedLag' = appliedLag - 1
    /\ fPhase' = IF appliedLag' = snapLag THEN "pre" ELSE "delta"
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, snapLag, walLag, targetLag, sentLag, replaying,
                   passes, copyLeft, recvClosing, sub, buf, streamOn, inflight,
                   inflightLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ fReceiver' = IF fPhase' = "delta" THEN "partial" ELSE "stream"
    /\ UNCHANGED <<fModeCatchup, fStalled, fFatalDiverged, fApplyIncomplete, fA1Escalated>>

\* a bad record, an indivisible staging failure or a missing WAL range
\* requires a snapshot even when the last valid prefix is still in the tail.
DeltaFailure ==
    /\ StreamDelta
    /\ EnableSnapshotProtocol
    /\ fPhase = "delta"
    /\ ~aborted
    /\ rejects < MaxRejects
    /\ rejects' = rejects + 1
    /\ fPhase' = "idle"
    /\ EndSession
    /\ fReceiver' \in DeltaFailures \ {"apply_incomplete", "a1_escalated"}
    /\ fStalled' = FALSE
    /\ fFatalDiverged' = (BugDeltaFence # "skip_latch")
    /\ fFenced' = (fFenced /\ BugDeltaFence # "unfence")
    /\ UNCHANGED <<credit, appliedLag, sentLag, aborted, bursts, stalls, gap,
                   fModeCatchup, fApplyIncomplete, fA1Escalated>>
    /\ UNCHANGED snapshotFields

CopyStep ==
    /\ ~EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ copyLeft > 0
    /\ copyLeft' = copyLeft - 1
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, fPhase, appliedLag, snapLag, walLag, targetLag,
                   sentLag, replaying, passes, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* the installed snapshot puts the applied LSN at snapLSN (abstract mode).
Install ==
    /\ ~EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ copyLeft = 0
    /\ fPhase' = "pre"
    /\ appliedLag' = snapLag
    /\ snapLag' = 0
    /\ UNCHANGED <<credit, sinceSend, walLag, targetLag, sentLag, replaying,
                   passes, copyLeft, recvClosing, sub, buf, streamOn,
                   inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

-----------------------------------------------------------------------------
\* N12 (Primary Snapshot Send) and N13 (Follower Snapshot Install) explicit
\* protocol steps (active when EnableSnapshotProtocol = TRUE).

\* N12.1: FlushForSnapshot flushes primary engine state up to snapLSN <= C.
PrimaryFlushForSnapshot ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "need_flush"
    /\ ~aborted
    /\ snapSendPhase' = "flushed"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<walPinned, walRetainedLag, sessionPinCut, latestCut,
                   recvChunkCut, installPhase, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N12.2: PinSnapshotWithHandle returns pinID (bound to sessionPinCut),
\* actualSnapLSN, and file manifest with per-file checksums & PrefixHash,
\* AND calls PinWAL(actualSnapLSN) so WAL reclamation cannot discard tail
\* records above actualSnapLSN while sending (unless BugMissingWALPin).
PrimaryPinSnapshot ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "flushed"
    /\ ~aborted
    /\ snapSendPhase' = "pinned"
    /\ sessionPinCut' = latestCut
    /\ walPinned' = ~BugMissingWALPin
    /\ recvChunkCut' = 0
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<walRetainedLag, latestCut, installPhase, installFaults,
                   fInstallMarker, fFenced, fReadsFailFast, fNeedsCatchup,
                   fWALRegistered, fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* Primary background WAL reclamation runs concurrently while sending.
\* With PinWAL active (walPinned = TRUE), reclaim clamps at actualSnapLSN + 1
\* (walRetainedLag >= snapLag).  Without PinWAL (BugMissingWALPin = TRUE),
\* reclaim discards WAL records above actualSnapLSN (walRetainedLag -> 0).
PrimaryWALReclaim ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ LET targetRetained == IF walPinned THEN Min(walRetainedLag, snapLag) ELSE 0
       IN /\ walRetainedLag > targetRetained
          /\ walRetainedLag' = targetRetained
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, sessionPinCut, latestCut,
                   recvChunkCut, installPhase, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* Another overlapping catchup session creates a newer snapshot pin/cut on
\* the primary while this session is transferring chunks.
PrimaryOverlappingPin ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ latestCut = sessionPinCut
    /\ latestCut' = IF latestCut = 1 THEN 2 ELSE 1
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   recvChunkCut, installPhase, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.1: WriteInstallMarker writes durable install marker BEFORE WipeLocal.
FollowerWriteInstallMarker ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "need_marker"
    /\ ~aborted
    /\ fInstallMarker' = TRUE
    /\ fHealthLatchedAtInstallStart' = fHealthLatched
    /\ installPhase' = "marker_written"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fFenced,
                   fReadsFailFast, fNeedsCatchup, fWALRegistered, fileCorrupted,
                   blockCutID, auxCutID, prefixHashValid, cutVerified, prefixHashVerified,
                   fHealthLatched, fSharedWALHalted, fSharedWALHaltEver,
                   abortedInstall, readFastFailed, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.1 (fault): Indeterminate WriteInstallMarker failure.  Marker may now be
\* durable on disk, WipeLocal does NOT run, needsCatchup stays TRUE, and the
\* session aborts cleanly while unpinning the primary's snapshot handle + WAL.
FollowerMarkerWriteIndeterminate ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "need_marker"
    /\ ~aborted
    /\ installFaults < MaxInstallFaults
    /\ installFaults' = installFaults + 1
    /\ fInstallMarker' = TRUE
    /\ fFenced' = TRUE
    /\ fWALRegistered' = FALSE
    /\ fNeedsCatchup' = TRUE
    /\ abortedInstall' = TRUE
    /\ fPhase' = "idle"
    /\ credit' = Refill
    /\ EndSession
    /\ ClearSnapshotSession
    /\ UNCHANGED <<appliedLag, sentLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED <<latestCut, fHealthLatched,
                   fSharedWALHalted, fSharedWALHaltEver, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.2: WipeForInstall runs strictly AFTER WriteInstallMarker.  Fences shard,
\* fails concurrent reads immediately with transient error (fReadsFailFast),
\* wipes local state, and keeps fNeedsCatchup = TRUE.  Must NOT clear
\* fHealthLatched (unless BugClearHealthBeforeComplete).
FollowerWipeForInstall ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "marker_written"
    /\ fInstallMarker
    /\ ~aborted
    /\ fFenced' = TRUE
    /\ fReadsFailFast' = TRUE
    /\ fNeedsCatchup' = TRUE
    /\ fWALRegistered' = FALSE
    /\ fHealthLatched' = IF BugClearHealthBeforeComplete THEN FALSE ELSE fHealthLatched
    /\ readFastFailed' = FALSE
    /\ installPhase' = IF copyLeft = 0 THEN "chunks_done" ELSE "wiped"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatchedAtInstallStart,
                   fSharedWALHalted, fSharedWALHaltEver, abortedInstall,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.2: Concurrent follower client read during WipeForInstall.  When
\* fReadsFailFast is active (and ~BugReadProceedsDuringWipe), the read fails
\* immediately with a transient error without observing wiped local state.
\* With BugReadProceedsDuringWipe (or ~fReadsFailFast), the read proceeds
\* during wipe and observes wiped state (readObservedWipe' = TRUE).
FollowerClientRead ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "wiped"
    /\ IF fReadsFailFast /\ ~BugReadProceedsDuringWipe
         THEN /\ ~readFastFailed
              /\ readFastFailed' = TRUE
              /\ UNCHANGED readObservedWipe
         ELSE /\ ~readObservedWipe
              /\ readObservedWipe' = TRUE
              /\ UNCHANGED readFastFailed
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, installFaults,
                   fInstallMarker, fFenced, fReadsFailFast, fNeedsCatchup,
                   fWALRegistered, fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall>>
    /\ UNCHANGED followerVars

\* N12.3 + N13.3 (chunk transfer): ReadSnapshotChunkForPin reads a chunk bound
\* strictly to sessionPinCut (unless BugMissingPinIDBinding falls back to
\* latestCut) and writes it into follower staging (where a bounded corruption
\* fault may flip bits before FinalizeSnapshotFile).
ReadSnapshotChunkForPin ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "wiped"
    /\ copyLeft > 0
    /\ ~aborted
    /\ LET chunkCut == IF BugMissingPinIDBinding THEN latestCut ELSE sessionPinCut
           nextRecv == IF recvChunkCut = 0 THEN chunkCut
                       ELSE IF recvChunkCut = chunkCut THEN chunkCut
                       ELSE 3
       IN
       /\ recvChunkCut' = nextRecv
       /\ \E corrupt \in (IF ~fileCorrupted /\ installFaults < MaxInstallFaults
                            THEN {FALSE, TRUE}
                            ELSE {FALSE}) :
            /\ fileCorrupted' = (fileCorrupted \/ corrupt)
            /\ installFaults' = IF corrupt THEN installFaults + 1 ELSE installFaults
    /\ copyLeft' = copyLeft - 1
    /\ installPhase' = IF copyLeft - 1 = 0 THEN "chunks_done" ELSE "wiped"
    /\ readFastFailed' = IF copyLeft - 1 = 0 THEN FALSE ELSE readFastFailed
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, bursts, fPhase, appliedLag, snapLag, walLag,
                   targetLag, sentLag, replaying, passes, recvClosing, sub,
                   buf, streamOn, inflight, inflightLag, aborted, rejects,
                   stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, fInstallMarker, fFenced, fReadsFailFast,
                   fNeedsCatchup, fWALRegistered, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.3 (finalize): FinalizeSnapshotFile verifies the per-file checksum
\* against the manifest (rejecting corrupted files unless BugSkipFileChecksum).
\* Once finalized and opened, the two file families (SnapshotFamilyBlock and
\* SnapshotFamilyAux) expose explicit cut IDs (blockCutID, auxCutID) and
\* PrefixHash validity.  When installFaults < MaxInstallFaults, a bounded fault
\* may produce either a mixed multi-family cut (blockCutID # auxCutID) or a
\* mismatched PrefixHash.
FollowerFinalizeFile ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "chunks_done"
    /\ ~aborted
    /\ (~fileCorrupted \/ BugSkipFileChecksum)
    /\ LET otherCut == IF sessionPinCut = 1 THEN 2 ELSE 1
           choices  == {<<sessionPinCut, sessionPinCut, TRUE>>} \cup
                       (IF installFaults < MaxInstallFaults
                          THEN {<<sessionPinCut, otherCut, TRUE>>,
                                <<sessionPinCut, sessionPinCut, FALSE>>}
                          ELSE {})
       IN
       \E triple \in choices :
         /\ blockCutID' = triple[1]
         /\ auxCutID' = triple[2]
         /\ prefixHashValid' = triple[3]
         /\ installFaults' = IF ~(triple[1] = triple[2] /\ triple[3])
                               THEN installFaults + 1
                               ELSE installFaults
    /\ installPhase' = "finalized"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, fInstallMarker, fFenced,
                   fReadsFailFast, fNeedsCatchup, fWALRegistered, fileCorrupted,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.4a: VerifyCut(manifest, opened) across file families (blockCutID = auxCutID)
\* strictly BEFORE PrefixHash check, RecShardReset, and marker removal.
FollowerVerifyCut ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "finalized"
    /\ ~aborted
    /\ (CutConsistent \/ BugSkipVerifyCut)
    /\ cutVerified' = CutConsistent
    /\ installPhase' = "cut_verified"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.4b: PrefixHash verification at install, strictly BEFORE RecShardReset
\* and marker removal.
FollowerVerifyPrefixHash ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ snapSendPhase = "pinned"
    /\ installPhase = "cut_verified"
    /\ ~aborted
    /\ (prefixHashValid \/ BugSkipPrefixHashVerify)
    /\ prefixHashVerified' = prefixHashValid
    /\ installPhase' = "verified"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5a: Append RecShardReset to follower WAL (marker stays on disk).
\* Fails when the follower's shared WAL is halted (~fSharedWALHalted).
FollowerAppendShardReset ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "verified"
    /\ fInstallMarker
    /\ ~fSharedWALHalted
    /\ installPhase' = "wal_reset"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5b: Coordinator checkpoint reset (strictly after RecShardReset, while
\* install marker still stays on disk).
FollowerResetCoordinator ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "wal_reset"
    /\ fInstallMarker
    /\ installPhase' = "coord_reset"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5c: Persist committed LSN (strictly after coordinator checkpoint reset,
\* while install marker still stays on disk).
FollowerPersistCommit ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "coord_reset"
    /\ fInstallMarker
    /\ installPhase' = "commit_persisted"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fInstallMarker,
                   fFenced, fReadsFailFast, fNeedsCatchup, fWALRegistered,
                   fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5d: RemoveInstallMarker strictly after RecShardReset, coordinator reset,
\* and persist commit.
FollowerRemoveInstallMarker ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "commit_persisted"
    /\ fInstallMarker' = FALSE
    /\ installPhase' = "marker_removed"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installFaults, fFenced,
                   fReadsFailFast, fNeedsCatchup, fWALRegistered, fileCorrupted,
                   blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* RemoveInstallMarker unlinks install.inprogress and fails SyncDir
\* (ErrInstallMarkerIndeterminate) after RecShardReset/commit_persisted.
\* FollowerAbortInstall must restore fInstallMarker before wiping and returning
\* to idle.
FollowerRemoveInstallMarkerIndeterminate ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "commit_persisted"
    /\ installFaults < MaxInstallFaults
    /\ installFaults' = installFaults + 1
    /\ fInstallMarker' = FALSE
    /\ installPhase' = "marker_remove_failed"
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, fFenced, fReadsFailFast,
                   fNeedsCatchup, fWALRegistered, fileCorrupted, blockCutID,
                   auxCutID, prefixHashValid, cutVerified, prefixHashVerified,
                   fHealthLatched, fHealthLatchedAtInstallStart,
                   fSharedWALHalted, fSharedWALHaltEver, abortedInstall,
                   readFastFailed, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5d + N12.4: Register WAL, advance follower appliedLag to snapLag,
\* clear shard-local health latch ONLY here (never clearing shared-WAL halt
\* unless BugInstallClearsSharedWALHalt), clear needsCatchup, and unpin
\* primary's snapshot handle + WAL pin.
FollowerCompleteInstall ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installPhase = "marker_removed"
    /\ ~fInstallMarker
    /\ fPhase' = "pre"
    /\ appliedLag' = snapLag
    /\ snapLag' = 0
    /\ fWALRegistered' = TRUE
    /\ fNeedsCatchup' = FALSE
    /\ abortedInstall' = FALSE
    /\ fHealthLatched' = FALSE
    /\ fSharedWALHalted' = IF BugInstallClearsSharedWALHalt THEN FALSE ELSE fSharedWALHalted
    /\ ClearSnapshotSession
    /\ UNCHANGED <<credit, sinceSend, bursts, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, stalls,
                   gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<latestCut, installFaults, fInstallMarker, fFenced,
                   fSharedWALHaltEver, readObservedWipe>>
    /\ fApplyIncomplete' = FALSE
    /\ fA1Escalated' = FALSE
    /\ UNCHANGED <<fModeCatchup, fReceiver, fStalled, fFatalDiverged>>

\* N13.5e + N12.4: AbortSnapshotInstall on any verification/checksum failure or
\* halted shared WAL during ResetFromSnapshot.  Keeps fNeedsCatchup = TRUE,
\* keeps fInstallMarker and health/WAL-halt latches intact, unpins primary's
\* snapshot handle + WAL pin, and returns to idle for retry.
FollowerAbortInstall ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ \/ (installPhase = "chunks_done" /\ fileCorrupted /\ ~BugSkipFileChecksum)
       \/ (installPhase = "finalized" /\ ~CutConsistent /\ ~BugSkipVerifyCut)
       \/ (installPhase = "cut_verified" /\ ~prefixHashValid /\ ~BugSkipPrefixHashVerify)
       \/ (installPhase = "verified" /\ fSharedWALHalted)
       \/ (installPhase = "marker_remove_failed")
    /\ fPhase' = "idle"
    /\ credit' = Refill
    /\ EndSession
    /\ ClearSnapshotSession
    /\ fInstallMarker' = TRUE
    /\ fNeedsCatchup' = TRUE
    /\ abortedInstall' = TRUE
    /\ UNCHANGED <<appliedLag, sentLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED <<latestCut, installFaults, fFenced,
                   fWALRegistered, fHealthLatched, fSharedWALHalted,
                   fSharedWALHaltEver, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5f (fault): Follower crashes mid-install while durable fInstallMarker is
\* on disk (at any point between WriteInstallMarker and RemoveInstallMarker) and
\* reopens.  The durable marker survives the crash, forces wipe of half-installed
\* state, keeps fNeedsCatchup = TRUE, fFenced = TRUE, fWALRegistered = FALSE,
\* unpins the primary's snapshot session, and forces a full retry from idle.
FollowerCrashAndRecover ==
    /\ EnableSnapshotProtocol
    /\ fPhase = "copy"
    /\ installFaults < MaxInstallFaults
    /\ installPhase \in {"marker_written", "wiped", "chunks_done", "finalized",
                         "cut_verified", "verified", "wal_reset", "coord_reset",
                         "commit_persisted"}
    /\ fInstallMarker
    /\ installFaults' = installFaults + 1
    /\ fPhase' = "idle"
    /\ credit' = Refill
    /\ EndSession
    /\ ClearSnapshotSession
    /\ fNeedsCatchup' = TRUE
    /\ fFenced' = TRUE
    /\ fWALRegistered' = FALSE
    /\ abortedInstall' = TRUE
    /\ UNCHANGED <<appliedLag, sentLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED <<latestCut, fInstallMarker, fHealthLatched,
                   fSharedWALHalted, fSharedWALHaltEver, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5b (fault): Shard-local fatal engine error latches fHealthLatched,
\* requiring a full snapshot install to clear (never cleared on abort or
\* mid-install).  the error can occur at any install step before the marker
\* is removed, also after the wipe.  Bounded by MaxInstallFaults.
FollowerLatchFatalHealth ==
    /\ EnableSnapshotProtocol
    /\ ~fHealthLatched
    /\ installFaults < MaxInstallFaults
    /\ \/ fPhase = "idle"
       \/ (fPhase = "copy" /\ installPhase \in {"need_marker", "marker_written",
                                               "wiped", "chunks_done", "finalized",
                                               "cut_verified", "verified", "wal_reset",
                                               "coord_reset", "commit_persisted"})
    /\ installFaults' = installFaults + 1
    /\ fHealthLatched' = TRUE
    /\ fHealthLatchedAtInstallStart' = (fHealthLatchedAtInstallStart \/
                                         installPhase \notin {"idle", "need_marker"})
    /\ fNeedsCatchup' = TRUE
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, fInstallMarker,
                   fFenced, fReadsFailFast, fWALRegistered, fileCorrupted,
                   blockCutID, auxCutID, prefixHashValid, cutVerified, prefixHashVerified,
                   fSharedWALHalted, fSharedWALHaltEver, abortedInstall,
                   readFastFailed, readObservedWipe>>
    /\ UNCHANGED followerVars

\* N13.5c (fault): Shared WAL suffers a fatal I/O error on this follower node
\* (e.g., from another shard sharing the WAL).  Gated by AllowSharedWALHalt so
\* liveness configs (EventuallyInSync) can keep the shared WAL healthy while
\* safety/bug configs exercise halted-WAL interleavings (including a halt after
\* FollowerAppendShardReset and before FollowerCompleteInstall).
FollowerSharedWALHalt ==
    /\ EnableSnapshotProtocol
    /\ AllowSharedWALHalt
    /\ ~fSharedWALHalted
    /\ fSharedWALHalted' = TRUE
    /\ fSharedWALHaltEver' = TRUE
    /\ UNCHANGED <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag,
                   walLag, targetLag, sentLag, replaying, passes, copyLeft,
                   recvClosing, sub, buf, streamOn, inflight, inflightLag,
                   aborted, rejects, stalls, gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, installFaults,
                   fInstallMarker, fFenced, fReadsFailFast, fNeedsCatchup,
                   fWALRegistered, fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, abortedInstall,
                   readFastFailed, readObservedWipe>>
    /\ UNCHANGED followerVars

\* the start of a live replay pass.  without write pacing it closes the receiver when
\* catchupWAL has nothing new, when a later pass finds at most Converged
\* records, or after MaxPasses passes.  with write pacing:
\*   (a) primary measures gap = head - applied (= appliedLag) and closes only
\*       when appliedLag <= CloseAt.
\*   (b) ReplayBudget expiry activates pacing instead of closing.
\*   (e) pacing activates when appliedLag has not shrunk for PaceAfter passes
\*       while the follower kept replaying (passes > 0).
PassStart ==
    LET backlog == appliedLag - walLag
        codeClose == \/ backlog = 0
                     \/ (passes > 0 /\ backlog <= Converged)
                     \/ passes = MaxPasses
        gapSmallEnough == appliedLag <= CloseAt
        close == \/ BugCloseBeforeReplay
                 \/ IF PaceWrites THEN gapSmallEnough ELSE codeClose
        shrunk == passes = 0 \/ appliedLag < prevGap
        nextNoShrink == IF shrunk THEN 0 ELSE Min(noShrink + 1, PaceAfter)
        nextPaced == paced \/ liveReplaySteps >= ReplayBudget \/ (~shrunk /\ nextNoShrink >= PaceAfter)
    IN
    /\ fPhase = "pre"
    /\ ~replaying
    /\ PaceWrites => (close \/ backlog >= Min(ReplayBatch, appliedLag))
    /\ targetLag' = walLag
    /\ IF close
         THEN /\ recvClosing' = TRUE
              /\ fPhase' = "post"
              /\ UNCHANGED <<replaying, prevGap, noShrink, paced, pacedEver>>
         ELSE /\ replaying' = TRUE
              /\ UNCHANGED <<recvClosing, fPhase>>
              /\ IF PaceWrites
                   THEN /\ prevGap' = appliedLag
                        /\ noShrink' = nextNoShrink
                        /\ paced' = nextPaced
                        /\ pacedEver' = (pacedEver \/ nextPaced)
                   ELSE UNCHANGED <<prevGap, noShrink, paced, pacedEver>>
    /\ UNCHANGED <<credit, sinceSend, appliedLag, snapLag, walLag, sentLag,
                   passes, copyLeft, sub, buf, streamOn, inflight,
                   inflightLag, aborted, rejects, gap, liveReplaySteps, needCatchup, prewarmed>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

ReplayStep ==
    LET k == Min(ReplayBatch, appliedLag - targetLag)
        nextSteps == IF PaceWrites THEN Min(liveReplaySteps + 1, ReplayBudget) ELSE liveReplaySteps
        budgetPaced == PaceWrites /\ nextSteps >= ReplayBudget /\ (appliedLag - k) > CloseAt
        nextPaced == paced \/ budgetPaced
        stepRefill == IF nextPaced THEN PacedBurst ELSE MaxBurst
        stepCredit == IF ReplayCreditByRecords
                        THEN (k * stepRefill + ReplayBatch - 1) \div ReplayBatch
                        ELSE stepRefill
    IN
    /\ fPhase = "pre"
    /\ replaying
    /\ appliedLag' = appliedLag - k
    /\ gap' = (gap \/ appliedLag - k < walLag)
    /\ credit' = stepCredit
    /\ liveReplaySteps' = nextSteps
    /\ paced' = nextPaced
    /\ pacedEver' = (pacedEver \/ nextPaced)
    /\ IF appliedLag - k = targetLag
         THEN /\ replaying' = FALSE
              /\ passes' = Min(passes + 1, MaxPasses)
         ELSE UNCHANGED <<replaying, passes>>
    /\ UNCHANGED <<prevGap, noShrink, needCatchup, prewarmed>>
    /\ UNCHANGED <<sinceSend, fPhase, snapLag, walLag, targetLag, sentLag,
                   copyLeft, recvClosing, sub, buf, streamOn, inflight,
                   inflightLag, aborted, rejects>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* final replay replays catchupWAL up to the close point.
PostReplayStep ==
    LET k == Min(ReplayBatch, appliedLag - targetLag)
    IN
    /\ fPhase = "post"
    /\ appliedLag > targetLag
    /\ appliedLag' = appliedLag - k
    /\ gap' = (gap \/ appliedLag - k < walLag)
    /\ credit' = ReplayRefill(k)
    /\ UNCHANGED <<sinceSend, fPhase, snapLag, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* Follower hits ErrApplyIncomplete during live or final catchup replay
\* (ReplayStep / PostReplayStep). It must latch fatal divergence and
\* needsCatchup, refuse SendDone/HandleDone, and force a full snapshot install
\* on retry. With BugDoneAfterApplyIncomplete, the session continues to Done.
ReplayApplyIncomplete ==
    /\ EnableReplayAndA1
    /\ EnableSnapshotProtocol
    /\ StreamDelta
    /\ fPhase \in {"pre", "post"}
    /\ ~aborted
    /\ ~fApplyIncomplete
    /\ installFaults < MaxInstallFaults
    /\ installFaults' = installFaults + 1
    /\ fApplyIncomplete' = TRUE
    /\ fFatalDiverged' = TRUE
    /\ fStalled' = FALSE
    /\ fReceiver' = "apply_incomplete"
    /\ fNeedsCatchup' = TRUE
    /\ fHealthLatched' = TRUE
    /\ IF BugDoneAfterApplyIncomplete
         THEN /\ UNCHANGED <<fPhase, credit, sinceSend, snapLag, walLag,
                             targetLag, replaying, passes, copyLeft,
                             recvClosing, sub, buf, streamOn, inflight,
                             inflightLag, pacingVars>>
         ELSE /\ fPhase' = "idle"
              /\ credit' = Refill
              /\ EndSession
    /\ UNCHANGED <<appliedLag, sentLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, fInstallMarker,
                   fFenced, fReadsFailFast, fWALRegistered, fileCorrupted,
                   blockCutID, auxCutID, prefixHashValid, cutVerified,
                   prefixHashVerified, fHealthLatchedAtInstallStart,
                   fSharedWALHalted, fSharedWALHaltEver, abortedInstall,
                   readFastFailed, readObservedWipe>>
    /\ UNCHANGED <<fModeCatchup, fA1Escalated>>

\* A1 shared-WAL reclamation escalates a fenced follower asynchronously:
\* writes durable install marker, latches needsCatchup & fatal divergence,
\* and calls ForgetShard (~fWALRegistered). During delta, the session aborts
\* to idle for full snapshot fallback; during pre/post/doneSent it races
\* HandleDone, which must reject and keep the follower fenced.
A1EscalateFollower ==
    /\ EnableReplayAndA1
    /\ EnableSnapshotProtocol
    /\ StreamDelta
    /\ fPhase \in {"delta", "pre", "post", "doneSent"}
    /\ fFenced
    /\ ~fA1Escalated
    /\ installFaults < MaxInstallFaults
    /\ installFaults' = installFaults + 1
    /\ fA1Escalated' = TRUE
    /\ fInstallMarker' = TRUE
    /\ fNeedsCatchup' = TRUE
    /\ fWALRegistered' = FALSE
    /\ fFatalDiverged' = TRUE
    /\ fStalled' = FALSE
    /\ fReceiver' = "a1_escalated"
    /\ IF fPhase = "delta"
         THEN /\ fPhase' = "idle"
              /\ credit' = Refill
              /\ EndSession
         ELSE UNCHANGED <<fPhase, credit, sinceSend, snapLag, walLag,
                          targetLag, replaying, passes, copyLeft,
                          recvClosing, sub, buf, streamOn, inflight,
                          inflightLag, pacingVars>>
    /\ UNCHANGED <<appliedLag, sentLag, aborted, rejects, gap, bursts, stalls>>
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, fFenced,
                   fReadsFailFast, fileCorrupted, blockCutID, auxCutID,
                   prefixHashValid, cutVerified, prefixHashVerified,
                   fHealthLatched, fHealthLatchedAtInstallStart,
                   fSharedWALHalted, fSharedWALHaltEver, abortedInstall,
                   readFastFailed, readObservedWipe>>
    /\ UNCHANGED <<fModeCatchup, fApplyIncomplete>>

SendDone ==
    /\ fPhase = "post"
    /\ appliedLag <= targetLag
    /\ fPhase' = "doneSent"
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, appliedLag, snapLag, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* the follower applies the replicator batch and acks it.  the follower is
\* then InSync, and pacing ends (clause d).
ExpandAck ==
    /\ AcceptsReplBatch
    /\ fPhase = "acking"
    /\ fPhase' = "insync"
    /\ appliedLag' = sentLag
    /\ credit' = MaxBurst
    /\ paced' = FALSE
    /\ needCatchup' = FALSE
    /\ prewarmed' = FALSE
    /\ fFenced' = FALSE
    /\ UNCHANGED <<sinceSend, snapLag, walLag, targetLag, sentLag, replaying,
                   passes, copyLeft, recvClosing, sub, buf, streamOn,
                   inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED <<liveReplaySteps, prevGap, noShrink, pacedEver>>
    /\ UNCHANGED <<snapSendPhase, walPinned, walRetainedLag, sessionPinCut,
                   latestCut, recvChunkCut, installPhase, installFaults,
                   fInstallMarker, fReadsFailFast, fNeedsCatchup,
                   fWALRegistered, fileCorrupted, blockCutID, auxCutID, prefixHashValid,
                   cutVerified, prefixHashVerified, fHealthLatched,
                   fHealthLatchedAtInstallStart, fSharedWALHalted,
                   fSharedWALHaltEver, abortedInstall, readFastFailed,
                   readObservedWipe>>
    /\ UNCHANGED followerVars

\* the follower pauses, for example for a slow disk or a GC pause, while the
\* client keeps writing.
Stall ==
    /\ stalls < MaxStalls
    /\ stalls' = stalls + 1
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, bursts, fPhase, appliedLag, snapLag, walLag,
                   targetLag, sentLag, replaying, passes, copyLeft, recvClosing,
                   sub, buf, streamOn, inflight, inflightLag, aborted, rejects,
                   gap>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

\* an InSync follower applies each batch, so the client keeps writing.
SteadyApply ==
    /\ AcceptsReplBatch
    /\ fPhase = "insync"
    /\ appliedLag' = 0
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, fPhase, snapLag, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED pacingVars
    /\ UNCHANGED snapVars
    /\ UNCHANGED followerVars

-----------------------------------------------------------------------------

Next ==
    \/ Write
    \/ Send
    \/ Answer
    \/ StreamSeesOverflow
    \/ HandleDone
    \/ LoseDoneReply
    \/ DeltaFailure
    \/ ExpandSend
    \/ Start
    \/ SeeAbort
    \/ DeltaChunk
    \/ CopyStep
    \/ PrewarmCopyStep
    \/ PrewarmFinish
    \/ Install
    \/ PrimaryFlushForSnapshot
    \/ PrimaryPinSnapshot
    \/ PrimaryWALReclaim
    \/ PrimaryOverlappingPin
    \/ FollowerWriteInstallMarker
    \/ FollowerMarkerWriteIndeterminate
    \/ FollowerWipeForInstall
    \/ FollowerClientRead
    \/ ReadSnapshotChunkForPin
    \/ FollowerFinalizeFile
    \/ FollowerVerifyCut
    \/ FollowerVerifyPrefixHash
    \/ FollowerAppendShardReset
    \/ FollowerResetCoordinator
    \/ FollowerPersistCommit
    \/ FollowerRemoveInstallMarker
    \/ FollowerRemoveInstallMarkerIndeterminate
    \/ FollowerCompleteInstall
    \/ FollowerAbortInstall
    \/ FollowerCrashAndRecover
    \/ FollowerLatchFatalHealth
    \/ FollowerSharedWALHalt
    \/ PassStart
    \/ ReplayStep
    \/ PostReplayStep
    \/ ReplayApplyIncomplete
    \/ A1EscalateFollower
    \/ SendDone
    \/ ExpandAck
    \/ SteadyApply
    \/ Stall

Fairness ==
    /\ WF_vars(Write)
    /\ WF_vars(Send)
    /\ WF_vars(Answer)
    /\ WF_vars(StreamSeesOverflow)
    /\ WF_vars(HandleDone)
    /\ WF_vars(ExpandSend)
    /\ WF_vars(Start)
    /\ WF_vars(SeeAbort)
    /\ WF_vars(DeltaChunk)
    /\ WF_vars(CopyStep)
    /\ WF_vars(PrewarmCopyStep)
    /\ WF_vars(PrewarmFinish)
    /\ WF_vars(Install)
    /\ WF_vars(PrimaryFlushForSnapshot)
    /\ WF_vars(PrimaryPinSnapshot)
    /\ WF_vars(FollowerWriteInstallMarker)
    /\ WF_vars(FollowerWipeForInstall)
    /\ WF_vars(ReadSnapshotChunkForPin)
    /\ WF_vars(FollowerFinalizeFile)
    /\ WF_vars(FollowerVerifyCut)
    /\ WF_vars(FollowerVerifyPrefixHash)
    /\ WF_vars(FollowerAppendShardReset)
    /\ WF_vars(FollowerResetCoordinator)
    /\ WF_vars(FollowerPersistCommit)
    /\ WF_vars(FollowerRemoveInstallMarker)
    /\ WF_vars(FollowerCompleteInstall)
    /\ WF_vars(FollowerAbortInstall)
    /\ WF_vars(PassStart)
    /\ WF_vars(ReplayStep)
    /\ WF_vars(PostReplayStep)
    /\ WF_vars(SendDone)
    /\ WF_vars(ExpandAck)
    /\ WF_vars(SteadyApply)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
\* properties.

\* the follower reaches InSync while the client keeps writing.
EventuallyInSync == <>InSync

\* a failed session can return to idle with a verified prefix.
\* only a successful Done reply lets the replica accept ordinary batches.
FenceUntilDone ==
    StreamDelta =>
        /\ ((fPhase \in SessionPhases \/ fReceiver # "open") =>
             (fFenced /\ ~AcceptsReplBatch))
        /\ (fPhase \in {"expanding", "acking", "insync"} =>
             (AcceptsReplBatch /\ ~fFenced /\ ~NeedsCatchup))
        /\ (fReceiver \in {"stream", "partial"} => fStalled)

\* the store clears its install latch at completion.  the follower keeps
\* the fatal latch through live replay until SyncFromStore after Done.
FatalRequiresSnapshot ==
    StreamDelta =>
        /\ (fFatalDiverged = (fReceiver \in DeltaFailures \cup {"snapshot", "fallback", "inline_failed"}))
        /\ (fFatalDiverged => (fPhase # "delta" /\ fReceiver # "inline"))
        /\ (fFatalDiverged => ~fStalled)

\* the follower applies its records in order with no record left out.
\* without this the follower has a replica that the primary log does not
\* match.
AppliedPrefixHasNoGap == ~gap

\* a subscriber that no stream reads exists only after an overflow.  without
\* this, writes fill a channel that nobody reads, and CatchupDone fails.
NoUnreadSubscriber == (sub = "active") => streamOn

\* replay reads only records that catchupWAL has.
ReplayInsideCatchupWAL ==
    fPhase \in {"pre", "post"} => walLag <= appliedLag

\* the lags that a session uses never reach LagCap, so the clamp in Inc does
\* not change a decision.
LagsExact ==
    /\ fPhase = "copy" => snapLag < LagCap
    /\ fPhase = "delta" => walLag <= snapLag /\ snapLag < appliedLag /\ appliedLag < LagCap
    /\ fPhase \in SessionPhases => walLag < LagCap /\ targetLag < LagCap
    /\ fPhase \in {"pre", "post", "doneSent", "expanding"} => appliedLag < LagCap

\* a prewarm pass never attaches a live Tail subscriber.
NoLiveSubDuringPrewarm == (fPhase = "prewarm") => (sub = "skipped" /\ ~streamOn /\ buf = 0)

\* pacing ends at InSync, abort, or need_catchup, so an idle or InSync
\* follower never slows the client.
PacingOffWhenInSync == (fPhase = "idle" \/ InSync) => ~paced

\* write pacing stays off while the follower replays faster than the client
\* writes.  without this a normal catchup slows the client for no reason.
NoPacingWhenReplayFaster == (MaxBurst < ReplayBatch) => ~pacedEver

\* a reachability check.  it must fail, which shows that an overflow can
\* happen.
NeverOverflows == sub # "overflowed"

-----------------------------------------------------------------------------
\* N12 (Primary Snapshot Send) & N13 (Follower Snapshot Install) invariants.

\* N12.2: PinWAL(actualSnapLSN) prevents primary WAL reclamation from discarding
\* tail records above actualSnapLSN while the snapshot is pinned and sending.
WALPinProtectsSnapshotTail ==
    EnableSnapshotProtocol =>
        ((fPhase = "copy" /\ snapSendPhase = "pinned" /\ snapLag > 0) =>
            walRetainedLag >= snapLag)

\* N12.3: ReadSnapshotChunkForPin binds every transferred chunk strictly to
\* this session's pinID/cut, even when an overlapping catchup session creates
\* a newer snapshot pin.
ChunksBoundToSinglePin ==
    EnableSnapshotProtocol =>
        ((fPhase = "copy" /\ snapSendPhase = "pinned" /\ recvChunkCut # 0) =>
            recvChunkCut = sessionPinCut)

\* N12.4: Snapshot pin handle and WAL pin are released whenever the session
\* finishes or aborts back to idle / InSync.
PinsReleasedWhenIdle ==
    EnableSnapshotProtocol =>
        ((fPhase \in {"idle", "insync"}) =>
            (snapSendPhase = "idle" /\ ~walPinned /\ sessionPinCut = 0))

\* N13.1: Install marker is always durable on disk before WipeLocal and stays
\* durable through RecShardReset, coordinator reset, and persist commit.
MarkerWrittenBeforeWipe ==
    EnableSnapshotProtocol =>
        (installPhase \in {"marker_written", "wiped", "chunks_done",
                           "finalized", "cut_verified", "verified",
                           "wal_reset", "coord_reset", "commit_persisted"} =>
            fInstallMarker)

\* N13.2: WipeForInstall fences the shard, fails reads immediately with a
\* transient error (no read observes wiped state), and keeps needsCatchup latched.
WipeFencesAndFailsReadsFast ==
    EnableSnapshotProtocol =>
        /\ ~readObservedWipe
        /\ (installPhase \in {"wiped", "chunks_done", "finalized", "cut_verified",
                              "verified", "wal_reset", "coord_reset",
                              "commit_persisted", "marker_removed",
                              "marker_remove_failed"} =>
                (fFenced /\ fReadsFailFast /\ fNeedsCatchup /\ ~fWALRegistered))

\* N13.3: FinalizeSnapshotFile rejects corrupted files via per-file checksum
\* verification; no corrupted file ever enters finalize/verify/install.
NoCorruptedFileInstalled ==
    EnableSnapshotProtocol =>
        (installPhase \in {"finalized", "cut_verified", "verified", "wal_reset",
                           "coord_reset", "commit_persisted", "marker_removed",
                           "marker_remove_failed"} =>
            ~fileCorrupted)

\* N13.4a: VerifyCut(manifest, opened) succeeds across all file families
\* (blockCutID = auxCutID) strictly before PrefixHash, RecShardReset, and
\* marker removal.
CutVerifiedBeforeResetAndMarkerRemoval ==
    EnableSnapshotProtocol =>
        (installPhase \in {"cut_verified", "verified", "wal_reset", "coord_reset",
                           "commit_persisted", "marker_removed",
                           "marker_remove_failed"} =>
            (cutVerified /\ CutConsistent))

\* N13.4b: PrefixHash verification succeeds at install strictly before
\* RecShardReset and marker removal.
PrefixHashVerifiedBeforeReset ==
    EnableSnapshotProtocol =>
        (installPhase \in {"verified", "wal_reset", "coord_reset",
                           "commit_persisted", "marker_removed",
                           "marker_remove_failed"} =>
            (prefixHashVerified /\ prefixHashValid))

\* N13.5a: Install tail preserves strict ordering (marker stays on disk through
\* wal_reset, coord_reset, and commit_persisted, and is removed only before WAL
\* registration).
InstallTailOrdering ==
    EnableSnapshotProtocol =>
        /\ (installPhase \in {"wal_reset", "coord_reset", "commit_persisted"} => fInstallMarker)
        /\ (installPhase = "marker_removed" => ~fInstallMarker)

\* N13.5b: Shard-local fatal health latch is cleared ONLY at install completion
\* (never mid-install and never on abort).
HealthLatchOnlyClearedAtComplete ==
    EnableSnapshotProtocol =>
        (installPhase \in {"marker_written", "wiped", "chunks_done",
                           "finalized", "cut_verified", "verified", "wal_reset",
                           "coord_reset", "commit_persisted", "marker_removed",
                           "marker_remove_failed"} =>
            (fHealthLatchedAtInstallStart => fHealthLatched))

\* N13.5c: Shared-WAL halt is NEVER cleared by one shard's snapshot install.
SharedWALHaltNeverClearedByInstall ==
    EnableSnapshotProtocol =>
        (fSharedWALHaltEver => fSharedWALHalted)

\* N13.5d: Any aborted/failed snapshot install leaves needsCatchup = TRUE.
AbortLeavesNeedsCatchup ==
    EnableSnapshotProtocol =>
        (abortedInstall => fNeedsCatchup)

\* N13.5e: Durable install marker survives follower crash during install and
\* forces retry from scratch with needsCatchup latched and shard fenced/unregistered.
InstallMarkerSurvivesCrash ==
    EnableSnapshotProtocol =>
        /\ (fInstallMarker => fNeedsCatchup)
        /\ ((fPhase = "idle" /\ fInstallMarker) => (fNeedsCatchup /\ fFenced /\ ~fWALRegistered))
        /\ ((abortedInstall /\ fPhase = "idle") => fInstallMarker)

\* ErrApplyIncomplete during catchup replay latches fatal divergence, refuses
\* HandleDone unfence, and requires a full snapshot install to clear.
NoDoneAfterApplyIncomplete ==
    fApplyIncomplete =>
        /\ fPhase \notin {"expanding", "acking", "insync"}
        /\ fFenced
        /\ fFatalDiverged
        /\ (EnableSnapshotProtocol => (fNeedsCatchup /\ fHealthLatched))

\* A1 shared-WAL escalation racing an in-flight catchup session / HandleDone
\* keeps the follower fenced with its install marker and unregistered WAL
\* until a full snapshot install completes.
A1EscalatePreventsUnfence ==
    fA1Escalated =>
        /\ fPhase \notin {"expanding", "acking", "insync"}
        /\ fFenced
        /\ fFatalDiverged
        /\ (EnableSnapshotProtocol =>
                /\ fNeedsCatchup
                /\ ~fWALRegistered
                /\ (installPhase \notin {"marker_removed", "marker_remove_failed"} => fInstallMarker))

=============================================================================
