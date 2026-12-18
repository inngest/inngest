---------------------------- MODULE CatchupDelta ----------------------------
EXTENDS Naturals

\* one position is one batch applied by the follower.  a chunk can
\* contain several batches.  CatchupSession checks live writes and install.
CONSTANTS MaxChunks, Bug
VARIABLES
    phase, session, target, cursor, anchor, stalls, newer, reported, leaderCommit,
    reply, verified, durable, committed, applied, checked, fenced,
    pin, oldPin, history, tail, sent, readEnd, live, failure, lost

prefix == <<verified, durable, committed, applied>>
storage == <<pin, oldPin, history, tail, sent, readEnd>>
transport == <<live, failure, lost>>
attempt == <<anchor, stalls, newer, reported, leaderCommit>>
vars == <<phase, session, target, cursor, anchor, stalls, newer, reported, leaderCommit,
          reply, verified, durable, committed, applied, checked, fenced,
          pin, oldPin, history, tail, sent, readEnd, live, failure, lost>>

Empty == [sid |-> 0, seq |-> 0, valid |-> FALSE, matchesTarget |-> FALSE]
Released == target + 1
EffectivePin == IF oldPin < pin THEN oldPin ELSE pin
Pending == phase \in {"pending", "rejectedDone", "rejectedPull", "rejectedGap"}
Active == phase \in {"pull", "reading", "moving", "publishing", "received", "verified",
                     "appended", "committed", "target", "live", "closing", "finishing",
                     "registering", "busy", "registered"}
Current == Active /\ failure = "none"
Finished == phase \in {"done", "snapshot"}
Reader == phase \in {"reading", "moving", "publishing"}
Registering == phase \in {"registering", "busy"}

TypeOK ==
    /\ Active \/ Pending \/ Finished \/ phase \in {"idle", "reserved", "orphaned", "crashed", "retry", "canceling"}
    /\ target \in 1..MaxChunks
    /\ session \in 0..2
    /\ cursor \in 0..(target + 1)
    /\ {sent, readEnd} \subseteq 0..target
    /\ reply \in [sid : 0..2, seq : 0..(target + 1), valid : BOOLEAN, matchesTarget : BOOLEAN]
    /\ {verified, durable, committed, applied} \subseteq 0..target
    /\ {anchor, leaderCommit} \subseteq 0..target
    /\ {pin, oldPin, history, reported} \subseteq 0..Released
    /\ stalls \in 0..2
    /\ newer \in {"none", "pending", "registered"}
    /\ {checked, tail, lost, fenced} \subseteq BOOLEAN
    /\ live \in {"empty", "inflight", "stored", "replayed"}
    /\ failure \in {"none", "invalid", "overflow"}

Init ==
    /\ phase = "idle"
    /\ session = 0
    /\ target \in 1..MaxChunks
    /\ cursor = 0
    /\ sent = 0
    /\ readEnd = 0
    /\ reply = Empty
    /\ verified = 0
    /\ durable = 0
    /\ committed = 0
    /\ applied = 0
    /\ checked = FALSE
    /\ fenced = FALSE
    /\ anchor = 0
    /\ pin = Released
    /\ oldPin = Released
    /\ history = 0
    /\ stalls = 0
    /\ newer = "none"
    /\ reported = 0
    /\ leaderCommit = 0
    /\ tail = TRUE
    /\ live = "empty"
    /\ failure = "none"
    /\ lost = FALSE

\* the primary publishes the session before it pins the WAL.  a canceled
\* reader from the first session can still hold its own pin at this point.
ReserveStart ==
    /\ phase \in {"idle", "retry", "canceling", "orphaned"}
    /\ session < 2 \/ Bug = "retryForever"
    /\ stalls < 2 \/ Bug = "retryForever"
    /\ session' = session + 1
    /\ phase' = "reserved"
    /\ oldPin' = IF phase = "canceling" THEN pin ELSE Released
    /\ pin' = Released
    /\ anchor' = durable
    /\ newer' = "none"
    /\ reported' = 0
    /\ leaderCommit' = committed
    /\ cursor' = IF Bug = "resumeReply" /\ reply.seq > durable
                    THEN reply.seq + 1 ELSE durable + 1
    /\ checked' = FALSE
    /\ reply' = Empty
    /\ verified' = durable
    /\ sent' = durable
    /\ readEnd' = durable
    /\ failure' = "none"
    /\ live' = "empty"
    /\ lost' = FALSE
    /\ UNCHANGED <<target, durable, committed, applied, history, tail, stalls, fenced>>

PinAnchor ==
    /\ phase = "reserved"
    /\ phase' = "pending"
    /\ pin' = IF Bug # "omitPin" /\ durable < target THEN durable ELSE Released
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced,
                   oldPin, history, tail, sent, readEnd, transport, attempt>>

PrematureDone ==
    /\ phase = "pending"
    /\ phase' = IF Bug = "skipStartGuard" THEN "done" ELSE "rejectedDone"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

PrematurePull ==
    /\ phase = "pending" /\ durable < target
    /\ phase' = IF Bug = "earlyPull" THEN "reading" ELSE "rejectedPull"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

PrematureGapCheck ==
    /\ phase = "pending"
    /\ phase' = IF Bug = "earlyGap" THEN "closing" ELSE "rejectedGap"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

\* an anchor from the tail can survive reclaim.  pinning cannot restore
\* records that the WAL already removed.
Begin ==
    /\ Pending /\ (tail \/ history <= durable)
    /\ phase' = CASE durable > committed -> "appended"
                  [] durable = target -> "target"
                  [] OTHER -> "pull"
    /\ fenced' = TRUE
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, storage, transport, attempt>>

Start == session = 1 /\ Begin
Retry == session = 2 /\ Begin

LoseStartReply ==
    /\ session = 1 /\ Pending /\ (tail \/ history <= durable)
    /\ phase' = "orphaned"
    /\ stalls' = 1
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage,
                   transport, anchor, newer, reported, leaderCommit>>

\* a delayed reader releases only its own pin.  the coordinator uses the
\* lowest LSN held by either session.
LateReaderReturn ==
    /\ oldPin # Released
    /\ oldPin' = Released
    /\ pin' = IF Bug = "releaseNewPin" THEN Released ELSE pin
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   history, tail, sent, readEnd, transport, attempt>>

Reclaim ==
    /\ history < EffectivePin /\ ~Finished
    /\ history' = IF Bug = "reclaimPastPin" THEN Released ELSE EffectivePin
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   pin, oldPin, tail, sent, readEnd, transport, attempt>>

Evict ==
    /\ Current /\ tail /\ cursor <= target
    /\ tail' = FALSE
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   pin, oldPin, history, sent, readEnd, transport, attempt>>

BeginRead ==
    /\ phase = "pull" /\ Current /\ sent < cursor
    /\ phase' = "reading"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

\* the reader checks the session after reading and again after moving
\* the pin.  cancellation can arrive during the release callback.
FinishRead ==
    /\ phase = "reading" /\ Current /\ (tail \/ history <= cursor \/ Bug = "readMissing")
    /\ readEnd' \in cursor..target
    /\ phase' = "moving"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced,
                   pin, oldPin, history, tail, sent, transport, attempt>>

MovePin ==
    /\ phase = "moving"
    /\ pin' = CASE readEnd = target -> IF Bug = "lateEOF" THEN pin ELSE Released
                [] Bug = "stuckPin" -> pin
                [] Bug = "skipPin" -> readEnd + 2
                [] OTHER -> readEnd + 1
    /\ phase' = "publishing"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced,
                   oldPin, history, tail, sent, readEnd, transport, attempt>>

Serve ==
    /\ Current \/ Bug = "ignoreInvalidation"
    /\ \/ phase = "publishing"
       \/ phase = "pull" /\ sent >= cursor /\ (sent < target \/ tail \/ history <= cursor \/ Bug # "noCache")
    /\ sent' = readEnd
    /\ UNCHANGED <<session, target, cursor, prefix, checked, fenced,
                   pin, oldPin, history, tail, readEnd, live, failure, attempt>>

LoseReply ==
    /\ Serve /\ ~lost
    /\ lost' = TRUE
    /\ phase' = "pull"
    /\ UNCHANGED reply

Pull ==
    /\ Serve
    /\ phase' = "received"
    /\ reply' = [sid |-> session, seq |-> cursor, valid |-> TRUE, matchesTarget |-> TRUE]
    /\ UNCHANGED lost

\* a valid hash chain can still end at a different hash from CatchupStart.
\* the follower must reject that chunk before it appends any of its records.
Damage ==
    /\ Current /\ phase = "received" /\ reply.valid /\ reply.matchesTarget
    /\ reply.sid = session /\ reply.seq = cursor
    /\ \/ reply' \in {[reply EXCEPT !.valid = FALSE], [reply EXCEPT !.seq = cursor + 1],
                       [reply EXCEPT !.sid = session - 1]}
       \/ sent = target /\ reply' = [reply EXCEPT !.matchesTarget = FALSE]
    /\ UNCHANGED <<phase, session, target, cursor, prefix, checked, fenced, storage, transport, attempt>>

Valid ==
    /\ reply.valid \/ Bug = "skipHash"
    /\ reply.matchesTarget \/ Bug = "skipTargetHash"
    /\ reply.seq = durable + 1 \/ Bug = "skipLSN"
    /\ reply.sid = session \/ Bug = "staleSession"

Verify ==
    /\ phase = "received" /\ Valid
    /\ verified' = sent
    /\ phase' = "verified"
    /\ UNCHANGED <<session, target, cursor, reply, durable, committed, applied,
                   checked, fenced, storage, transport, attempt>>

Append ==
    /\ phase = "verified"
    /\ durable' = durable + 1
    /\ phase' = "appended"
    /\ UNCHANGED <<session, target, cursor, reply, verified, committed, applied,
                   checked, fenced, storage, transport, attempt>>

\* the store clamps the commit request to its durable WAL.  check the
\* requested LSN too, since the clamp hides a request past the batch.
Commit ==
    /\ phase = "appended"
    /\ leaderCommit' = CASE Bug = "commitTarget" -> target
                         [] Bug = "commitChunk" -> verified
                         [] OTHER -> durable
    /\ committed' = IF leaderCommit' > durable THEN durable ELSE leaderCommit'
    /\ phase' = "committed"
    /\ UNCHANGED <<session, target, cursor, reply, verified, durable, applied,
                   checked, fenced, storage, transport, anchor, stalls, newer, reported>>

\* the engine can defer apply while the follower continues to pull records.
Advance ==
    /\ phase = "committed"
    /\ cursor' = IF committed < verified THEN cursor ELSE committed + 1
    /\ phase' = CASE committed < verified -> "verified"
                  [] committed = target -> "target"
                  [] OTHER -> "pull"
    /\ stalls' = IF durable > anchor THEN 0 ELSE stalls
    /\ UNCHANGED <<session, target, reply, verified, durable, committed,
                   checked, fenced, storage, transport, anchor, newer, reported, leaderCommit>>

Apply == Advance /\ applied' = committed
DeferApply == Advance /\ UNCHANGED applied

\* an empty inline retry skips the gap check when no live records arrived.
VerifyTarget ==
    /\ Current /\ phase = "target" /\ committed = target /\ durable = target
    /\ checked' = TRUE
    /\ phase' = IF anchor = target /\ live = "empty" THEN "closing" ELSE "live"
    /\ live' = IF phase' = "closing" THEN "replayed" ELSE live
    /\ UNCHANGED <<session, target, cursor, reply, prefix, fenced, storage, failure, lost, attempt>>

\* the first live batch can still be in flight after the last pull.
\* this batch represents a gap too large to close from the primary tail.
LiveSend ==
    /\ Current /\ live = "empty" /\ phase \in {"pull", "target", "live"}
    /\ live' = "inflight"
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   storage, failure, lost, attempt>>

LiveReceive ==
    /\ Current /\ live = "inflight"
    /\ live' = "stored"
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   storage, failure, lost, attempt>>

\* CatchupSession.tla tracks live writes.  here the primary head stays
\* at target so a report above target skips a record at registration.
ReplayLive ==
    /\ Current /\ (phase = "live" \/ (Bug = "earlyLive" /\ phase = "pull"))
    /\ live # "inflight" \/ Bug = "skipGapCheck"
    /\ reported' \in {durable, target + 1}
    /\ reported' <= target \/ Bug = "skipGapBound"
    /\ live' = IF live = "inflight" THEN live ELSE "replayed"
    /\ phase' = "closing"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced,
                   storage, failure, lost, anchor, stalls, newer, leaderCommit>>

\* Done removes the old session before it waits for the live sender.
\* a second start for this follower can arrive before Done registers it.
ReserveDone ==
    /\ phase = "closing" /\ Current
    /\ phase' = "finishing"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

NewStart ==
    /\ Current /\ session = 1 /\ phase = "finishing" /\ newer = "none"
    /\ newer' = "pending"
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   storage, transport, anchor, stalls, reported, leaderCommit>>

PublishStart ==
    /\ Current /\ phase = "finishing" /\ newer = "pending"
    /\ newer' = "registered"
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   storage, transport, anchor, stalls, reported, leaderCommit>>

BeginRegistration ==
    /\ Current /\ phase = "finishing"
    /\ newer = "none" \/ (newer = "pending" /\ Bug = "ignorePending")
                      \/ (newer = "registered" /\ Bug = "ignoreNewer")
    /\ phase' = "registering"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

RejectStart ==
    /\ phase = "registering" /\ Current
    /\ phase' = "busy"
    /\ newer' = IF Bug = "startDuringRegistration" THEN "pending" ELSE newer
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport,
                   anchor, stalls, reported, leaderCommit>>

Register ==
    /\ Current \/ Bug = "staleDone"
    /\ Registering \/ (Bug = "earlyDone" /\ phase = "target")
    /\ reported' \in {durable, target + 1}
    /\ reported' >= reported /\ (reported' <= target \/ Bug = "skipDoneBound")
    /\ phase' = "registered"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced,
                   storage, transport, anchor, stalls, newer, leaderCommit>>

Done ==
    /\ phase = "registered"
    /\ phase' = "done"
    /\ fenced' = FALSE
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, storage, transport, attempt>>

LoseDoneReply ==
    /\ session = 1 /\ phase = "registered"
    /\ phase' = "retry"
    /\ fenced' = (Bug # "unfenceLostDone")
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, storage, transport, attempt>>

\* a reset, truncate, or loss of the primary role blocks more pulls and Done.
\* the follower can still apply a reply it received before the change.
Fail(reason) ==
    /\ failure' = reason
    /\ UNCHANGED <<phase, session, target, cursor, reply, prefix, checked, fenced,
                   storage, live, lost, attempt>>

Invalidate == session = 1 /\ Current /\ phase # "registered" /\ Fail("invalid")
Overflow == session = 1 /\ Current /\ phase # "registered" /\ Fail("overflow")

Crash ==
    /\ session = 1 /\ Current /\ ~Reader
    /\ phase' = "crashed"
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, storage, transport, attempt>>

\* the primary watchdog releases the WAL even if the follower cannot send Abort.
Release ==
    /\ phase' = "retry"
    /\ pin' = IF Bug = "leak" THEN pin ELSE Released
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, oldPin, history, tail, sent, readEnd, transport, attempt>>

Timeout == phase \in {"crashed", "orphaned"} /\ Release
Abort == session = 1 /\ (Active \/ Pending) /\ ~Reader /\ newer = "none" /\ Release
RejectOldDone == phase = "finishing" /\ newer # "none" /\ Release

CancelRead ==
    /\ session = 1 /\ Reader
    /\ phase' = "canceling"
    /\ pin' = IF Bug = "unpinReader" THEN Released ELSE pin
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, oldPin, history, tail, sent, readEnd, transport, attempt>>

ReaderReturn ==
    /\ phase = "canceling"
    /\ phase' = "retry"
    /\ pin' = IF Bug = "leakReader" THEN pin ELSE Released
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, oldPin, history, tail, sent, readEnd, transport, attempt>>

\* a timeout during a WAL read leaves the pin with the reader.
Stall ==
    /\ Pending \/ (Current /\ phase \in {"pull", "reading"})
    /\ session = 1 \/ (stalls = 1 /\ durable = anchor)
    /\ stalls' = stalls + 1
    /\ phase' = IF phase = "reading" THEN "canceling" ELSE "retry"
    /\ pin' = IF phase = "reading" /\ Bug # "releaseOnStall" THEN pin ELSE Released
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, oldPin, history,
                   tail, sent, readEnd, transport, anchor, newer, reported, leaderCommit>>

\* a failed WAL read or a record too large to stage needs a snapshot.
\* CatchupSession_Install.cfg checks the snapshot transfer and install.
Fallback ==
    /\ (phase = "retry" /\ (history > durable \/ failure = "invalid" \/ stalls = 2))
        \/ Pending
        \/ (phase = "reading" /\ Current /\ ~tail)
        \/ (phase = "verified" /\ Current)
        \/ (phase = "received" /\ Current /\ ~Valid)
    /\ phase' = "snapshot"
    /\ pin' = IF Bug = "leakPending" /\ Pending THEN pin ELSE Released
    /\ UNCHANGED <<session, target, cursor, reply, prefix, checked, fenced, oldPin, history, tail, sent, readEnd, transport, attempt>>

Stop ==
    /\ Finished /\ oldPin = Released
    /\ UNCHANGED vars

Next ==
    \/ ReserveStart
    \/ PinAnchor
    \/ PrematurePull
    \/ PrematureGapCheck
    \/ LoseStartReply
    \/ PrematureDone
    \/ Start
    \/ BeginRead
    \/ FinishRead
    \/ MovePin
    \/ Pull
    \/ LoseReply
    \/ Damage
    \/ Verify
    \/ Append
    \/ Commit
    \/ Apply
    \/ DeferApply
    \/ VerifyTarget
    \/ LiveSend
    \/ LiveReceive
    \/ ReplayLive
    \/ ReserveDone
    \/ BeginRegistration
    \/ RejectStart
    \/ Register
    \/ LoseDoneReply
    \/ NewStart
    \/ PublishStart
    \/ RejectOldDone
    \/ Done
    \/ Evict
    \/ Reclaim
    \/ Invalidate
    \/ Overflow
    \/ Abort
    \/ Crash
    \/ Timeout
    \/ CancelRead
    \/ ReaderReturn
    \/ LateReaderReturn
    \/ Stall
    \/ Retry
    \/ Fallback
    \/ Stop

\* each session can lose one reply.  only the first session can crash.
\* weak fairness excludes an indefinite pause before a pull or timeout.
Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

PrefixVerified == phase = "verified" => reply.valid
FinalHashMatchesTarget == phase = "verified" => reply.matchesTarget
ChunksBoundToSession == phase = "verified" => reply.sid = session
AppliedPrefixHasNoGap == phase = "verified" => reply.seq = cursor /\ cursor <= durable + 1
CommitWithinVerifiedPrefix == leaderCommit <= durable /\ applied <= committed /\ committed <= durable /\ durable <= verified
ResumeFromDurablePrefix == phase = "pull" => cursor = durable + 1
WALPinProtectsUnreadDelta ==
    (Active /\ phase # "publishing" /\ sent < target) => pin <= sent + 1
PinTracksProgress ==
    (Active /\ phase # "publishing" /\ sent < target) => pin = (IF sent = anchor THEN anchor ELSE sent + 1)
ReaderKeepsPin == phase = "canceling" =>
    (pin <= sent + 1 /\ pin # Released) \/ (readEnd > sent /\ pin = readEnd + 1)
EOFReleasesPin == sent = target => pin = Released
NoLiveBeforeDeltaComplete == phase = "closing" => checked /\ durable = target /\ committed = target
NoCloseWithLiveGap == phase = "closing" => live = "replayed"
ProgressWithinHead == reported <= target
DoneRequiresVerifiedTarget ==
    phase = "done" => checked /\ durable = target /\ committed = target /\ live = "replayed"
DoneRequiresCurrentSession == phase = "done" => checked /\ failure = "none" /\ newer = "none"
PinsReleasedWhenIdle ==
    (~Active /\ ~Pending /\ phase \notin {"crashed", "canceling", "orphaned"}) => pin = Released
PendingPinsAnchor == (Pending /\ durable < target) => pin = durable
BoundedRetries == stalls = 2 => phase \in {"canceling", "retry", "snapshot"}
FollowerFenced == (Active \/ (phase = "retry" /\ checked)) => fenced
RegistrationExclusive == Registering => newer = "none"
NoPrematureAdmission ==
    [][Pending => phase' \notin {"reading", "closing", "done"}]_vars
\* history can already exceed the pin when only the tail has the anchor.
\* reclaim cannot move the floor past a pin that still covers the range.
NoReclaimAcrossPin ==
    [][(history <= EffectivePin) => history' <= EffectivePin]_vars
MissingRangeBlocksRead ==
    [][(phase = "reading" /\ ~tail /\ history > cursor) => phase' # "moving"]_vars
NoServeAfterInvalidation ==
    [][(Active /\ failure # "none") =>
        (sent' = sent /\ (phase \in {"pull", "publishing"} => phase' # "received"))]_vars
EventuallyResolved == <>Finished
PinEnds == [](EffectivePin # Released => <>(EffectivePin = Released))
=============================================================================
