--------------------------- MODULE CatchupSession ---------------------------
(*
 * one catchup session of one follower against one primary, with a client
 * that keeps writing.  the code is catchup.go and tail.go in
 * pkg/statestore/cluster.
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
 *     behind.  the primary sends the missing records in the start reply.
 *     a full session copies the snapshot in CopySteps steps.
 *   - live batches go to catchupWAL while the session runs.
 *   - phase 3a replays catchupWAL while the live stream stays open.  it
 *     stops after MaxPasses passes, or when a later pass finds at most
 *     Converged records left.
 *   - phase 3b sets the receiver to closing, replays the rest of catchupWAL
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
 * head - applied (= appliedLag) and phase 3a keeps the live stream open
 * until appliedLag <= CloseAt (clause a).  when Budget3a replay steps run
 * without converging, pacing starts instead of closing (clause b).  a session
 * that follows need_catchup (Tail eviction in ExpandSend) starts paced
 * (clause c).  pacing stays active until InSync or abort/reject/need_catchup
 * (clause d).  pacing activates when appliedLag has not shrunk for PaceAfter
 * passes in a row while the follower kept replaying (clause e).
 *
 * all positions are lags behind the Tail head.  a write adds one to each lag.
 * this keeps the state space finite while the client writes for ever.
 *
 * abstractions.  one shard, one follower, no crashes, no term changes, no
 * divergence, no byte sizes.  the delta records are applied in the start
 * step.  the shared WAL always has the delta range, so only DeltaCap decides
 * between delta and full.  MaxRejects bounds the rejects for a stall or a
 * lost primary role.  MaxStalls bounds the follower pauses.
 *
 * configs.
 *   - CatchupSession.cfg must pass.
 *   - CatchupSession_LiveStreamRate.cfg has StreamRate > BatchMax.  it fails
 *     EventuallyInSync.
 *   - CatchupSession_SlowReplay.cfg writes 2 records per 3 replayed with a
 *     small Tail.  it fails EventuallyInSync.
 *   - CatchupSession_BugNoUnsubscribeOnClosing.cfg must fail EventuallyInSync.
 *   - CatchupSession_BugCloseBeforeReplay.cfg must fail EventuallyInSync.
 *   - CatchupSession_WritePacing.cfg adds write pacing at slow replay
 *     rates.  it passes.
 *   - CatchupSession_PaceOnReplayBudgetExpiry.cfg has a smaller Budget3a.
 *     budget expiry activates write pacing, which keeps the live stream open so
 *     it passes EventuallyInSync.
 *   - CatchupSession_ReplayFasterThanWrites.cfg verifies NoPacingWhenReplayFaster
 *     with primary-measured gap (head - applied).  it passes.
 *   - CatchupSession_WritesKeepUpWithReplay.cfg tests write rate >= replay
 *     rate (MaxBurst = ReplayBatch).  it passes EventuallyInSync.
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
    MaxPasses,                    \* phase 3a passes, catchupPreCloseMaxPasses
    Converged,                    \* catchupPreCloseConvergedRecords
    MaxRejects,                   \* CatchupDone rejects for a stall or a lost role
    MaxStalls,                    \* follower pauses that give the client MaxBurst writes
    LagCap,                       \* lags at or above LagCap are stored as LagCap
    BugNoUnsubscribeOnClosing,    \* the stream stops on closing and keeps the subscriber
    BugCloseBeforeReplay,         \* phase 3b starts with no phase 3a replay
    DesignA3,                     \* enable the close rule based on the gap and write pacing
    CloseAt,                      \* the primary closes when primary gap (head - applied) <= CloseAt
    Budget3a,                     \* the primary starts pacing after this many phase 3a replay steps
    PaceAfter,                    \* the primary paces after this many passes with no smaller gap
    PacedBurst,                   \* client writes per follower work step while paced
    ReplayCreditByRecords,        \* a replay step of fewer records gives fewer writes
    PrewarmOnOverflow,            \* copy-only prewarm + SST reuse + overflow pacing
    PacedStreamRate,              \* client writes between live batches while paced
    BugPrewarmDoneWithoutLive     \* bug: prewarm session finishes CatchupDone with no live stream

ASSUME
    /\ MaxTail \in Nat \ {0}
    /\ BufSize \in Nat \ {0}
    /\ BatchMax \in Nat \ {0}
    /\ StreamRate \in Nat \ {0}
    /\ MaxBursts \in Nat
    /\ MaxBurst \in Nat \ {0}
    /\ ReplayBatch \in Nat \ {0}
    /\ DesignA3 \/ MaxBurst < ReplayBatch
    /\ DesignA3 \in BOOLEAN
    /\ CloseAt \in Nat
    /\ Budget3a \in Nat \ {0}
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

VARIABLES
    credit,       \* writes that the client can make before the next follower step
    sinceSend,    \* writes since the stream sent its last live batch
    bursts,       \* writes above StreamRate so far
    fPhase,       \* the follower phase
    appliedLag,   \* head minus the applied LSN of the follower
    snapLag,      \* head minus snapLSN of a full session
    walLag,       \* head minus the last LSN in catchupWAL
    targetLag,    \* head minus the last LSN that the current replay pass applies
    sentLag,      \* head minus the last LSN that the replicator sent
    replaying,    \* a phase 3a pass is in progress
    passes,       \* phase 3a passes done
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
    steps3a,      \* phase 3a replay steps in this session
    prevGap,      \* primary gap (head - applied) at the previous pass
    noShrink,     \* consecutive passes with no smaller primary gap
    paced,        \* the primary paces the client writes of the shard
    pacedEver,    \* the primary paced the client at least once
    needCatchup,  \* the previous session ended in need_catchup or live overflow
    prewarmed     \* PrewarmOnOverflow: immutable SSTs cached from a prewarm pass

vars == <<credit, sinceSend, bursts, fPhase, appliedLag, snapLag, walLag, targetLag,
          sentLag, replaying, passes, copyLeft, recvClosing, sub, buf,
          streamOn, inflight, inflightLag, aborted, rejects, stalls, gap,
          steps3a, prevGap, noShrink, paced, pacedEver, needCatchup, prewarmed>>

a3vars == <<steps3a, prevGap, noShrink, paced, pacedEver, needCatchup, prewarmed>>

Phases == {"idle", "copy", "prewarm", "pre", "post", "doneSent", "expanding", "acking",
           "insync"}
SessionPhases == {"copy", "pre", "post", "doneSent"}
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
    /\ steps3a \in 0..Budget3a
    /\ prevGap \in Lags
    /\ noShrink \in 0..PaceAfter
    /\ paced \in BOOLEAN
    /\ pacedEver \in BOOLEAN
    /\ needCatchup \in BOOLEAN
    /\ prewarmed \in BOOLEAN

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
    /\ steps3a = 0
    /\ prevGap = LagCap
    /\ noShrink = 0
    /\ paced = FALSE
    /\ pacedEver = FALSE
    /\ needCatchup = FALSE
    /\ prewarmed = FALSE

\* reset replay counters when the session starts or the stream closes.
ResetReplayState ==
    /\ steps3a' = 0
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

\* clears stream and replay state when a session's Phase 1-3 ends.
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
    /\ snapLag' = IF fPhase \in {"copy", "prewarm"} THEN Inc(snapLag) ELSE snapLag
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
    /\ UNCHANGED a3vars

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
    /\ UNCHANGED a3vars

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
    /\ UNCHANGED a3vars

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
    /\ UNCHANGED <<steps3a, prevGap, noShrink, pacedEver, prewarmed>>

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
                          \/ other
            IN /\ fPhase' = IF reject THEN "idle" ELSE "expanding"
               /\ paced' = IF reject \/ ~DesignA3 THEN FALSE ELSE paced
               /\ needCatchup' = IF PrewarmOnOverflow /\ sub = "overflowed" THEN TRUE ELSE needCatchup
               /\ gap' = IF ~reject /\ sub = "skipped" /\ appliedLag > 0 THEN TRUE ELSE gap
    /\ ClearStream
    /\ UNCHANGED <<pacedEver, prewarmed>>
    /\ UNCHANGED <<credit, appliedLag, sentLag, aborted>>
    /\ UNCHANGED <<bursts, stalls>>

\* the replicator sends AppliedLSN+1 and the rest of the Tail.  the Tail has
\* AppliedLSN+1 only while appliedLag is at most MaxTail.  on Tail eviction
\* (need_catchup), pacing turns off while idle and needCatchup is latched so
\* the next session starts paced (clauses c and d).
ExpandSend ==
    /\ fPhase = "expanding"
    /\ IF appliedLag > MaxTail
         THEN /\ fPhase' = "idle"
              /\ paced' = FALSE
              /\ needCatchup' = (DesignA3 \/ PrewarmOnOverflow)
              /\ UNCHANGED <<sentLag, gap, steps3a, prevGap, noShrink, pacedEver, prewarmed>>
         ELSE /\ fPhase' = "acking"
              /\ sentLag' = 0
              /\ gap' = (gap \/ appliedLag > MaxTail)
              /\ UNCHANGED a3vars
    /\ UNCHANGED <<credit, sinceSend, appliedLag, snapLag, walLag, targetLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects>>
    /\ UNCHANGED <<bursts, stalls>>

-----------------------------------------------------------------------------
\* the follower.  a step that does real work gives the client MaxBurst writes.

\* CatchupStart subscribes at the head.  a delta session applies the missing
\* records at once.  a full session copies the snapshot of the head.  with
\* write pacing enabled, a session following need_catchup starts paced.
Start ==
    LET startPaced == (DesignA3 \/ PrewarmOnOverflow) /\ needCatchup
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
    /\ IF appliedLag <= DeltaCap
         THEN /\ fPhase' = "pre"
              /\ gap' = (gap \/ appliedLag > DeltaCap)
              /\ appliedLag' = 0
              /\ copyLeft' = 0
         ELSE /\ fPhase' = "copy"
              /\ copyLeft' = fullSteps
              /\ UNCHANGED <<appliedLag, gap>>
    /\ ResetReplayState
    /\ paced' = startPaced
    /\ pacedEver' = (pacedEver \/ startPaced)
    /\ UNCHANGED <<targetLag, sentLag, rejects, needCatchup, prewarmed>>
    /\ UNCHANGED <<bursts, stalls>>

\* the next RPC of the follower fails after the primary aborted the session.
\* with PrewarmOnOverflow, an abort during cold copy enters a copy-only prewarm
\* pass (SkipLiveStream) without attaching a Tail subscriber so remaining
\* immutable SSTs finish transferring without overflowing the live buffer.
SeeAbort ==
    /\ fPhase \in {"copy", "pre", "post"}
    /\ aborted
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
         ELSE /\ fPhase' = "idle"
              /\ credit' = Refill
              /\ EndSession
              /\ UNCHANGED aborted
    /\ UNCHANGED <<appliedLag, sentLag, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>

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
    /\ UNCHANGED a3vars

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
    /\ UNCHANGED <<steps3a, prevGap, noShrink, pacedEver, needCatchup>>

CopyStep ==
    /\ fPhase = "copy"
    /\ copyLeft > 0
    /\ copyLeft' = copyLeft - 1
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, fPhase, appliedLag, snapLag, walLag, targetLag,
                   sentLag, replaying, passes, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED a3vars

\* the installed snapshot puts the applied LSN at snapLSN.
Install ==
    /\ fPhase = "copy"
    /\ copyLeft = 0
    /\ fPhase' = "pre"
    /\ appliedLag' = snapLag
    /\ snapLag' = 0
    /\ UNCHANGED <<credit, sinceSend, walLag, targetLag, sentLag, replaying,
                   passes, copyLeft, recvClosing, sub, buf, streamOn,
                   inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED a3vars

\* the start of a phase 3a pass.  without write pacing it closes the receiver when
\* catchupWAL has nothing new, when a later pass finds at most Converged
\* records, or after MaxPasses passes.  with write pacing:
\*   (a) primary measures gap = head - applied (= appliedLag) and closes only
\*       when appliedLag <= CloseAt.
\*   (b) Budget3a expiry activates pacing instead of closing.
\*   (e) pacing activates when appliedLag has not shrunk for PaceAfter passes
\*       while the follower kept replaying (passes > 0).
PassStart ==
    LET backlog == appliedLag - walLag
        codeClose == \/ backlog = 0
                     \/ (passes > 0 /\ backlog <= Converged)
                     \/ passes = MaxPasses
        a3Close == appliedLag <= CloseAt
        close == \/ BugCloseBeforeReplay
                 \/ IF DesignA3 THEN a3Close ELSE codeClose
        shrunk == passes = 0 \/ appliedLag < prevGap
        nextNoShrink == IF shrunk THEN 0 ELSE Min(noShrink + 1, PaceAfter)
        nextPaced == paced \/ steps3a >= Budget3a \/ (~shrunk /\ nextNoShrink >= PaceAfter)
    IN
    /\ fPhase = "pre"
    /\ ~replaying
    /\ DesignA3 => (close \/ backlog >= Min(ReplayBatch, appliedLag))
    /\ targetLag' = walLag
    /\ IF close
         THEN /\ recvClosing' = TRUE
              /\ fPhase' = "post"
              /\ UNCHANGED <<replaying, prevGap, noShrink, paced, pacedEver>>
         ELSE /\ replaying' = TRUE
              /\ UNCHANGED <<recvClosing, fPhase>>
              /\ IF DesignA3
                   THEN /\ prevGap' = appliedLag
                        /\ noShrink' = nextNoShrink
                        /\ paced' = nextPaced
                        /\ pacedEver' = (pacedEver \/ nextPaced)
                   ELSE UNCHANGED <<prevGap, noShrink, paced, pacedEver>>
    /\ UNCHANGED <<credit, sinceSend, appliedLag, snapLag, walLag, sentLag,
                   passes, copyLeft, sub, buf, streamOn, inflight,
                   inflightLag, aborted, rejects, gap, steps3a, needCatchup, prewarmed>>
    /\ UNCHANGED <<bursts, stalls>>

ReplayStep ==
    LET k == Min(ReplayBatch, appliedLag - targetLag)
        nextSteps == IF DesignA3 THEN Min(steps3a + 1, Budget3a) ELSE steps3a
        budgetPaced == DesignA3 /\ nextSteps >= Budget3a /\ (appliedLag - k) > CloseAt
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
    /\ steps3a' = nextSteps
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

\* phase 3b replays catchupWAL up to the close point.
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
    /\ UNCHANGED a3vars

SendDone ==
    /\ fPhase = "post"
    /\ appliedLag <= targetLag
    /\ fPhase' = "doneSent"
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, appliedLag, snapLag, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED a3vars

\* the follower applies the replicator batch and acks it.  the follower is
\* then InSync, and pacing ends (clause d).
ExpandAck ==
    /\ fPhase = "acking"
    /\ fPhase' = "insync"
    /\ appliedLag' = sentLag
    /\ credit' = MaxBurst
    /\ paced' = FALSE
    /\ needCatchup' = FALSE
    /\ prewarmed' = FALSE
    /\ UNCHANGED <<sinceSend, snapLag, walLag, targetLag, sentLag, replaying,
                   passes, copyLeft, recvClosing, sub, buf, streamOn,
                   inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED <<steps3a, prevGap, noShrink, pacedEver>>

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
    /\ UNCHANGED a3vars

\* an InSync follower applies each batch, so the client keeps writing.
SteadyApply ==
    /\ fPhase = "insync"
    /\ appliedLag' = 0
    /\ credit' = Refill
    /\ UNCHANGED <<sinceSend, fPhase, snapLag, walLag, targetLag, sentLag,
                   replaying, passes, copyLeft, recvClosing, sub, buf,
                   streamOn, inflight, inflightLag, aborted, rejects, gap>>
    /\ UNCHANGED <<bursts, stalls>>
    /\ UNCHANGED a3vars

-----------------------------------------------------------------------------

Next ==
    \/ Write
    \/ Send
    \/ Answer
    \/ StreamSeesOverflow
    \/ HandleDone
    \/ ExpandSend
    \/ Start
    \/ SeeAbort
    \/ CopyStep
    \/ PrewarmCopyStep
    \/ PrewarmFinish
    \/ Install
    \/ PassStart
    \/ ReplayStep
    \/ PostReplayStep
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
    /\ WF_vars(CopyStep)
    /\ WF_vars(PrewarmCopyStep)
    /\ WF_vars(PrewarmFinish)
    /\ WF_vars(Install)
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

=============================================================================
