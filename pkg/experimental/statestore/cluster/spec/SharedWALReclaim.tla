--------------------------- MODULE SharedWALReclaim ---------------------------
(*
 * WAL reclaim on one node, where many shards write to one shared WAL.  the
 * code is WAL.reclaim and segCanReclaim in pkg/experimental/statestore/wal/wal.go,
 * NodeWALCoordinator.Reclaim in pkg/experimental/statestore/wal/coordinator.go,
 * Engine.ReclaimWAL in pkg/experimental/statestore/record/engine/wal_codec.go, and ReclaimWAL of
 * KVShard and IdemStore in pkg/statestore/cluster.
 *
 * the WAL.
 *   - segs are the sealed segments, oldest first.  each segment has a span
 *     per shard with the lowest and highest LSN of that shard in it.
 *   - active is the open segment.  reclaim never removes it.
 *   - reclaim removes sealed segments from the oldest one, and stops at the
 *     first segment that it can not remove.  it can remove a segment when
 *     every shard in it is forgotten, has a newer RecShardReset, or has a
 *     checkpoint above the span.
 *
 * the shards.
 *   - a normal shard appends records.  its reclaim pass flushes the engine
 *     and moves its checkpoint to the flushed LSN plus one.
 *   - a fenced shard still appends, because replicated applies, catchup
 *     delta records and catchup replay write to the WAL while the store is
 *     fenced.  its reclaim pass returns at once and the checkpoint stays.
 *   - a follower fence starts in catchup or after a failed CatchupDone.  no
 *     step of the code ends it while the follower flag stays set, so the
 *     model lets it last for ever.  a transfer fence ends within
 *     MaxTransferRounds reclaim passes.
 *   - a needsCatchup shard gets a full snapshot before it serves again, so it
 *     needs none of its WAL records.  its reclaim pass calls ForgetShard, and
 *     the coordinator then ignores its spans.  snapshotInstalling and the KV
 *     installing flag are set together with needsCatchup, so this state
 *     covers them.
 *   - a catchup install registers the shard again, appends RecShardReset at
 *     snapLSN and sets the checkpoint to snapLSN plus one.  the install is
 *     one step, because ResetFromColdSnapshot, KVShard.ResetFromSnapshot and
 *     IdemStore.Restore lock out the reclaim pass of the shard.
 *
 * the candidate change.  with EscalateAfter > 0, a follower fence that
 * EscalateAfter reclaim passes in a row find makes the reclaim pass write a
 * durable install marker, latch needsCatchup and call ForgetShard.  the code
 * does not do this.
 *
 * design A1, with DesignA1.  the reclaim pass escalates a fenced follower that
 * is not InSync when it keeps PinTrigger sealed segments, or when TimeTrigger
 * passes in a row find it fenced.  it writes the durable install marker,
 * latches needsCatchup and then calls ForgetShard.  a primary in a planned
 * transfer and an InSync follower do not escalate.  InSyncFenceBound bounds the
 * fence of an InSync follower.
 *
 * primary contact, with DesignA1.  contact[s] is true while the follower of s
 * hears from its primary within the lease TTL.  the network can cut it or
 * heal it in any write phase, so a cut can last for ever.  the time trigger
 * escalates only with contact, so the controller can still elect the
 * follower if the primary failed.  the byte trigger escalates without
 * contact, so a long partition does not fill the WAL disk.
 *
 * item #9, with ShrinkStuckInSync.  when an InSync fenced follower crosses
 * A1Trigger, it reports ShardReport.Stuck (stuck[s] = TRUE).  the controller
 * then shrinks it out of InSync via CmdShrinkInSync (ShrinkStuckInSyncFollower)
 * before the next segment seals, allowing A1 local escalation on the next
 * reclaim pass without any exogenous InSyncFenceBound.
 *
 * restarts.  with MaxCrashes > 0 the node can restart in the write phase.  a
 * shard with an install marker starts in needsCatchup.  every other shard
 * recovers from its checkpoint and needs its WAL records again.
 *
 * time.  the model runs in rounds.  in the write phase the shards append and
 * change state.  the round ends with a seal of the active segment.  in the
 * maint phase each shard runs its reclaim pass once, then the coordinator
 * reclaims.  this says that reclaim runs more often than segments fill.
 *
 * abstractions.  no truncate, no catchup pins, no keepReplayBytes, no byte
 * sizes.  a normal shard flushes all its records in its reclaim pass.  a
 * record of shard s is needed when it belongs to the current reset
 * generation of s, its LSN is above the flushed LSN of s, and s is not
 * needsCatchup or the cluster counts on its copy.
 *
 * configs.
 *   - SharedWALReclaim_OpenFencedForever.cfg is the code as it is.  it fails
 *     SegmentsBounded.
 *   - SharedWALReclaim_IfFollowerFenceEnds.cfg passes only on the condition
 *     that every follower fence ends within FollowerFenceBound passes.
 *   - SharedWALReclaim_CandidateEscalate.cfg adds the candidate change.  it
 *     passes with follower fences that last for ever.
 *   - SharedWALReclaim_BugStuckShardPinsWAL.cfg must fail SegmentsBounded.
 *   - SharedWALReclaim_BugFencedShardForgets.cfg must fail
 *     NoNeededRecordReclaimed.
 *   - SharedWALReclaim_DesignA1.cfg adds design A1.  it passes with
 *     MaxSealed = PinTrigger + 1.
 *   - SharedWALReclaim_BugA1IgnoreInSync.cfg and
 *     SharedWALReclaim_BugA1IgnoreTransfer.cfg drop an exclusion.  they
 *     fail NoNeededRecordReclaimed.
 *   - SharedWALReclaim_BugA1ForgetBeforeMarker.cfg fails
 *     NeededRecordsRetained after a restart.
 *   - SharedWALReclaim_DesignA1_InSyncFenceForever.cfg fails
 *     SegmentsBounded.
 *   - SharedWALReclaim_BugByteTriggerNeedsLivePrimary.cfg escalates on the
 *     byte trigger only with contact.  it fails SegmentsBounded.
 *   - SharedWALReclaim_BugTimeTriggerIgnoresContact.cfg escalates on the time
 *     trigger without contact.  it fails NoTimeEscalationWithoutContact.
 *   - SharedWALReclaim_DesignA1_ShrinkStuckInSync.cfg enables Item #9
 *     (ShrinkStuckInSync = TRUE) with InSyncFenceBound = 0 and MaxCrashes = 0.
 *     it passes with MaxSealed = PinTrigger + MaxTransferRounds + 1.
 *
 * run.
 *   everystate -workers 14 -config SharedWALReclaim_CandidateEscalate.cfg \
 *     SharedWALReclaim.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Shards,                 \* shard IDs that share the WAL
    MaxLSN,                 \* bound on the LSN of a shard
    MaxGen,                 \* bound on catchup installs of a shard
    MaxTransferRounds,      \* reclaim passes in a row that can find a transfer fence
    FollowerFenceBound,     \* the same for a follower fence, 0 means no bound
    EscalateAfter,          \* passes before the candidate change acts, 0 means off
    MaxSealed,              \* bound on sealed segments that SegmentsBounded checks
    BugStuckShardPinsWAL,   \* a needsCatchup shard does not call ForgetShard
    BugFencedShardForgets,  \* a fenced shard calls ForgetShard and stays fenced
    DesignA1,               \* the local escalation of design A1
    PinTrigger,             \* A1 escalates at this many pinned segments, 0 means off
    TimeTrigger,            \* A1 escalates after this many fenced passes, 0 means off
    InSyncFenceBound,       \* passes in a row that find an InSync follower fenced, 0 means no bound
    MaxCrashes,             \* node restarts in the whole behaviour
    A1IgnoreInSync,         \* A1 also escalates an InSync follower
    A1IgnoreTransfer,       \* A1 also escalates a shard in a planned transfer
    A1ForgetBeforeMarker,   \* A1 calls ForgetShard before the install marker is durable
    ShrinkStuckInSync,      \* Item #9: stuck InSync follower is shrunk by controller
    ByteTriggerNeedsContact,  \* A1 escalates on PinTrigger only with primary contact
    TimeTriggerIgnoresContact \* A1 escalates on TimeTrigger also without primary contact

ASSUME
    /\ IsFiniteSet(Shards) /\ Shards # {}
    /\ MaxLSN \in Nat \ {0}
    /\ MaxGen \in Nat
    /\ MaxTransferRounds \in Nat \ {0}
    /\ FollowerFenceBound \in Nat
    /\ EscalateAfter \in Nat
    /\ MaxSealed \in Nat
    /\ BugStuckShardPinsWAL \in BOOLEAN
    /\ BugFencedShardForgets \in BOOLEAN
    /\ DesignA1 \in BOOLEAN
    /\ PinTrigger \in Nat
    /\ TimeTrigger \in Nat
    /\ InSyncFenceBound \in Nat
    /\ MaxCrashes \in Nat
    /\ A1IgnoreInSync \in BOOLEAN
    /\ A1IgnoreTransfer \in BOOLEAN
    /\ A1ForgetBeforeMarker \in BOOLEAN
    /\ ShrinkStuckInSync \in BOOLEAN
    /\ ByteTriggerNeedsContact \in BOOLEAN
    /\ TimeTriggerIgnoresContact \in BOOLEAN

VARIABLES
    segs,         \* sealed segments, oldest first
    active,       \* spans of the active segment
    nextId,       \* ID of the active segment
    lsn,          \* last LSN of each shard
    gen,          \* reset generation of each shard
    flushed,      \* highest LSN of each shard that is durable outside the WAL
    ckpt,         \* coordinator checkpoint of each shard
    mode,         \* shard state
    fenceKind,    \* "follower" or "transfer" while the shard is fenced
    forgotten,    \* the coordinator has a forgotten marker for the shard
    resetSeg,     \* ID of the segment with the newest RecShardReset of the shard
    fenceRounds,  \* reclaim passes in a row that found the shard fenced
    phase,        \* "write" or "maint"
    maintDone,    \* shards that ran their reclaim pass in this maint phase
    lost,         \* reclaim removed a record that a shard needs
    inSync,       \* the table lists the fenced follower as InSync
    keepCopy,     \* the cluster counts on the records of the shard
    marker,       \* the durable install marker of the shard
    markerLater,  \* the shard forgot its WAL and the marker is not yet durable
    crashes,      \* node restarts so far
    stuck,        \* Item #9: fenced InSync follower reported ShardReport.Stuck
    contact,      \* the follower heard from its primary within the lease TTL
    quietEscalated \* A1 escalated a shard below PinTrigger without contact

vars == <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
          forgotten, resetSeg, fenceRounds, phase, maintDone, lost,
          inSync, keepCopy, marker, markerLater, crashes, stuck, contact,
          quietEscalated>>

a1vars == <<inSync, keepCopy, marker, markerLater, crashes, stuck>>

contactVars == <<contact, quietEscalated>>

Modes == {"normal", "fenced", "needsCatchup"}
FenceKinds == {"none", "follower", "transfer"}
Max3(a, b, c) == IF a >= b /\ a >= c THEN a ELSE IF b >= c THEN b ELSE c
MaxRounds == Max3(Max3(MaxTransferRounds, FollowerFenceBound, EscalateAfter),
                  TimeTrigger, InSyncFenceBound)

NoSpan == [has |-> FALSE, lo |-> 0, hi |-> 0, g |-> 0]
Spans == [has : BOOLEAN, lo : 0..MaxLSN, hi : 0..MaxLSN, g : 0..MaxGen]
EmptySeg == [s \in Shards |-> NoSpan]

Max(a, b) == IF a > b THEN a ELSE b
Min(a, b) == IF a < b THEN a ELSE b

\* the span after a record of shard s at LSN l in generation g goes in.
AddRecord(sp, l, g) ==
    IF sp.has
      THEN [has |-> TRUE, lo |-> Min(sp.lo, l), hi |-> Max(sp.hi, l), g |-> g]
      ELSE [has |-> TRUE, lo |-> l, hi |-> l, g |-> g]

TypeOK ==
    /\ segs \in Seq([id : Nat, span : [Shards -> Spans]])
    /\ active \in [Shards -> Spans]
    /\ nextId \in Nat
    /\ lsn \in [Shards -> 0..MaxLSN]
    /\ gen \in [Shards -> 0..MaxGen]
    /\ flushed \in [Shards -> 0..MaxLSN]
    /\ ckpt \in [Shards -> 0..(MaxLSN + 1)]
    /\ mode \in [Shards -> Modes]
    /\ fenceKind \in [Shards -> FenceKinds]
    /\ forgotten \in [Shards -> BOOLEAN]
    /\ resetSeg \in [Shards -> Nat]
    /\ fenceRounds \in [Shards -> Nat]
    /\ phase \in {"write", "maint"}
    /\ maintDone \subseteq Shards
    /\ lost \in BOOLEAN
    /\ inSync \in [Shards -> BOOLEAN]
    /\ keepCopy \in [Shards -> BOOLEAN]
    /\ marker \in [Shards -> BOOLEAN]
    /\ markerLater \in [Shards -> BOOLEAN]
    /\ crashes \in 0..MaxCrashes
    /\ stuck \in [Shards -> BOOLEAN]
    /\ contact \in [Shards -> BOOLEAN]
    /\ quietEscalated \in BOOLEAN

Init ==
    /\ segs = <<>>
    /\ active = EmptySeg
    /\ nextId = 1
    /\ lsn = [s \in Shards |-> 0]
    /\ gen = [s \in Shards |-> 0]
    /\ flushed = [s \in Shards |-> 0]
    /\ ckpt = [s \in Shards |-> 1]
    /\ mode = [s \in Shards |-> "normal"]
    /\ fenceKind = [s \in Shards |-> "none"]
    /\ forgotten = [s \in Shards |-> FALSE]
    /\ resetSeg = [s \in Shards |-> 0]
    /\ fenceRounds = [s \in Shards |-> 0]
    /\ phase = "write"
    /\ maintDone = {}
    /\ lost = FALSE
    /\ inSync = [s \in Shards |-> FALSE]
    /\ keepCopy = [s \in Shards |-> FALSE]
    /\ marker = [s \in Shards |-> FALSE]
    /\ markerLater = [s \in Shards |-> FALSE]
    /\ crashes = 0
    /\ stuck = [s \in Shards |-> FALSE]
    /\ contact = [s \in Shards |-> TRUE]
    /\ quietEscalated = FALSE

-----------------------------------------------------------------------------
\* the write phase.

\* a client write, a replicated apply or a catchup replay of shard s.
Write(s) ==
    /\ phase = "write"
    /\ mode[s] \in {"normal", "fenced"}
    /\ lsn[s] < MaxLSN
    /\ lsn' = [lsn EXCEPT ![s] = lsn[s] + 1]
    /\ active' = [active EXCEPT ![s] = AddRecord(active[s], lsn[s] + 1, gen[s])]
    /\ UNCHANGED <<segs, nextId, gen, flushed, ckpt, mode, fenceKind, forgotten,
                   resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED a1vars
    /\ UNCHANGED contactVars

\* a follower fence, or the fence of a primary in a planned transfer.  with
\* DesignA1 the table can list a fenced follower as InSync.
Fence(s) ==
    /\ phase = "write"
    /\ mode[s] = "normal"
    /\ \E k \in {"follower", "transfer"} : fenceKind' = [fenceKind EXCEPT ![s] = k]
    /\ mode' = [mode EXCEPT ![s] = "fenced"]
    /\ \E b \in IF DesignA1 THEN BOOLEAN ELSE {FALSE} :
         inSync' = [inSync EXCEPT ![s] = b /\ fenceKind'[s] = "follower"]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, forgotten,
                   resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<keepCopy, marker, markerLater, crashes, stuck>>
    /\ UNCHANGED contactVars

\* the table adds the fenced follower to InSync or removes it.  with
\* ShrinkStuckInSync a fenced follower that was already shrunk out of InSync
\* cannot re-enter InSync until catchup unfences it.
SetInSync(s) ==
    /\ DesignA1
    /\ phase = "write"
    /\ mode[s] = "fenced"
    /\ fenceKind[s] = "follower"
    /\ (~ShrinkStuckInSync \/ inSync[s])
    /\ inSync' = [inSync EXCEPT ![s] = ~inSync[s]]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<keepCopy, marker, markerLater, crashes, stuck>>
    /\ UNCHANGED contactVars

\* Item #9: the controller observes ShardReport.Stuck on a fenced InSync
\* follower and proposes CmdShrinkInSync so A1 local escalation can run.
\* stuck stays set until ShardReclaim(normal) flushes or FencedReclaim escalates
\* so a Shrink -> Unfence -> Fence(inSync) flap in one write phase cannot erase
\* stuck without reclaiming the WAL.
ShrinkStuckInSyncFollower(s) ==
    /\ DesignA1
    /\ ShrinkStuckInSync
    /\ phase = "write"
    /\ mode[s] = "fenced"
    /\ fenceKind[s] = "follower"
    /\ inSync[s]
    /\ stuck[s]
    /\ inSync' = [inSync EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<keepCopy, marker, markerLater, crashes, stuck>>
    /\ UNCHANGED contactVars

\* Unfence on a promotion, UnfenceFollower, or the end of a transfer.  just like
\* fenceRounds, stuck stays until ShardReclaim(normal) actually flushes the
\* checkpoint so an Unfence -> Fence flap within the same write phase cannot
\* erase a stuck report without reclaiming the pinned WAL.
Unfence(s) ==
    /\ phase = "write"
    /\ mode[s] = "fenced"
    /\ mode' = [mode EXCEPT ![s] = "normal"]
    /\ fenceKind' = [fenceKind EXCEPT ![s] = "none"]
    /\ inSync' = [inSync EXCEPT ![s] = FALSE]
    /\ contact' = [contact EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, forgotten,
                   resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<keepCopy, marker, markerLater, crashes, stuck>>
    /\ UNCHANGED quietEscalated

\* a refused rollback, a failed recovery or WipeForInstall latches
\* needsCatchup.  the install marker is durable first, so a restart keeps
\* needsCatchup.
LatchNeedsCatchup(s) ==
    /\ phase = "write"
    /\ mode[s] \in {"normal", "fenced"}
    /\ mode' = [mode EXCEPT ![s] = "needsCatchup"]
    /\ fenceKind' = [fenceKind EXCEPT ![s] = "none"]
    /\ fenceRounds' = [fenceRounds EXCEPT ![s] = 0]
    /\ inSync' = [inSync EXCEPT ![s] = FALSE]
    /\ stuck' = [stuck EXCEPT ![s] = FALSE]
    /\ marker' = [marker EXCEPT ![s] = TRUE]
    /\ contact' = [contact EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, forgotten,
                   resetSeg, phase, maintDone, lost>>
    /\ UNCHANGED <<keepCopy, markerLater, crashes>>
    /\ UNCHANGED quietEscalated

\* the snapshot is durable at snapLSN, so the shard needs only the records
\* above snapLSN.  RecShardReset goes in the active segment and replaces the
\* span of the shard there, so older records of the shard in that segment do
\* not keep it.  every older segment no longer counts for the shard.
Install(s) ==
    /\ phase = "write"
    /\ mode[s] = "needsCatchup"
    /\ gen[s] < MaxGen
    /\ \E snap \in 0..MaxLSN :
         /\ snap + 1 >= lsn[s]
         /\ snap <= lsn[s] + 1
         /\ lsn' = [lsn EXCEPT ![s] = snap]
         /\ flushed' = [flushed EXCEPT ![s] = snap]
         /\ ckpt' = [ckpt EXCEPT ![s] = snap + 1]
         /\ active' = [active EXCEPT ![s] = [has |-> TRUE,
                                              lo |-> snap,
                                              hi |-> snap,
                                              g |-> gen[s] + 1]]
    /\ gen' = [gen EXCEPT ![s] = gen[s] + 1]
    /\ mode' = [mode EXCEPT ![s] = "normal"]
    /\ forgotten' = [forgotten EXCEPT ![s] = FALSE]
    /\ resetSeg' = [resetSeg EXCEPT ![s] = nextId]
    /\ keepCopy' = [keepCopy EXCEPT ![s] = FALSE]
    /\ marker' = [marker EXCEPT ![s] = FALSE]
    /\ markerLater' = [markerLater EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<segs, nextId, fenceKind, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<inSync, crashes, stuck>>
    /\ UNCHANGED contactVars

\* with A1ForgetBeforeMarker the install marker becomes durable after
\* ForgetShard.
WriteMarkerLate(s) ==
    /\ markerLater[s]
    /\ marker' = [marker EXCEPT ![s] = TRUE]
    /\ markerLater' = [markerLater EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<inSync, keepCopy, crashes, stuck>>
    /\ UNCHANGED contactVars

\* the node restarts.  the WAL files, the flushed state and the install markers
\* stay.  a shard with a marker starts in needsCatchup.  every other shard
\* starts as a fenced follower and recovers from its checkpoint, so it needs
\* its WAL records again.
Crash ==
    /\ phase = "write"
    /\ crashes < MaxCrashes
    /\ crashes' = crashes + 1
    /\ mode' = [s \in Shards |-> IF marker[s] THEN "needsCatchup" ELSE "fenced"]
    /\ fenceKind' = [s \in Shards |-> IF marker[s] THEN "none" ELSE "follower"]
    /\ forgotten' = [s \in Shards |-> FALSE]
    /\ fenceRounds' = [s \in Shards |-> 0]
    /\ inSync' = [s \in Shards |-> FALSE]
    /\ stuck' = [s \in Shards |-> FALSE]
    /\ markerLater' = [s \in Shards |-> FALSE]
    /\ contact' = [s \in Shards |-> TRUE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, resetSeg,
                   phase, maintDone, lost, keepCopy, marker>>
    /\ UNCHANGED quietEscalated

\* the network cuts the follower of s off from its primary.  the model tracks
\* contact only for a fenced follower.  a shard that leaves the fence gets
\* contact back, and the network can cut it again in the same write phase.
LoseContact(s) ==
    /\ DesignA1
    /\ phase = "write"
    /\ mode[s] = "fenced"
    /\ fenceKind[s] = "follower"
    /\ contact[s]
    /\ contact' = [contact EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<a1vars, quietEscalated>>

\* the partition heals and the follower of s hears from its primary again.
RegainContact(s) ==
    /\ DesignA1
    /\ phase = "write"
    /\ ~contact[s]
    /\ contact' = [contact EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, phase, maintDone, lost>>
    /\ UNCHANGED <<a1vars, quietEscalated>>

\* a fence can last this many reclaim passes in a row.  0 means no bound.
FenceBound(s) ==
    IF fenceKind[s] = "transfer" THEN MaxTransferRounds ELSE FollowerFenceBound

\* segCanReclaim with the minCheckpointLSN of NodeWALCoordinator.Reclaim.
SpanFree(seg, s) ==
    \/ ~seg.span[s].has
    \/ forgotten[s]
    \/ seg.id < resetSeg[s]
    \/ seg.span[s].hi < ckpt[s]

\* the sealed segments that shard s keeps, from the oldest one it keeps to the
\* newest one.  this stands for the pinned WAL bytes of A1.
Pinned(s) ==
    IF \A i \in 1..Len(segs) : SpanFree(segs[i], s)
      THEN 0
      ELSE Len(segs) + 1 - (CHOOSE i \in 1..Len(segs) :
                               /\ ~SpanFree(segs[i], s)
                               /\ \A j \in 1..(i - 1) : SpanFree(segs[j], s))

\* the cluster counts on the records of an InSync follower and of a primary in
\* a planned transfer.  without them a committed record can have one copy less.
Counted(s) ==
    \/ fenceKind[s] = "transfer"
    \/ fenceKind[s] = "follower" /\ inSync[s]

\* A1 escalates a fenced follower that is not InSync.  a primary is fenced
\* only for a planned transfer.
A1Eligible(s) ==
    \/ fenceKind[s] = "follower" /\ (~inSync[s] \/ A1IgnoreInSync)
    \/ fenceKind[s] = "transfer" /\ A1IgnoreTransfer

BytesDue(s) == PinTrigger > 0 /\ Pinned(s) >= PinTrigger

TimeDue(rounds) == TimeTrigger > 0 /\ rounds >= TimeTrigger

A1Trigger(s, rounds) == BytesDue(s) \/ TimeDue(rounds)

\* A1 escalates on the byte trigger with or without contact, and on the time
\* trigger only with contact.  a follower that escalates on the time trigger
\* without contact needs catchup, so the controller cannot elect it when the
\* primary failed.
A1Escalate(s, rounds) ==
    \/ BytesDue(s) /\ (contact[s] \/ ~ByteTriggerNeedsContact)
    \/ TimeDue(rounds) /\ (contact[s] \/ TimeTriggerIgnoresContact)

\* the round ends.  a non-empty active segment is sealed.  a fence that
\* reached its bound must end first.
Tick ==
    /\ phase = "write"
    /\ \A s \in Shards :
         (mode[s] = "fenced" /\ FenceBound(s) > 0) => fenceRounds[s] < FenceBound(s)
    /\ \A s \in Shards :
         (mode[s] = "fenced" /\ inSync[s] /\ InSyncFenceBound > 0)
           => fenceRounds[s] < InSyncFenceBound
    /\ \A s \in Shards :
         (ShrinkStuckInSync /\ mode[s] = "fenced" /\ fenceKind[s] = "follower" /\ inSync[s] /\ stuck[s])
           => FALSE
    /\ IF \E s \in Shards : active[s].has
         THEN /\ segs' = Append(segs, [id |-> nextId, span |-> active])
              /\ nextId' = nextId + 1
              /\ active' = EmptySeg
         ELSE UNCHANGED <<segs, nextId, active>>
    /\ phase' = "maint"
    /\ maintDone' = {}
    /\ UNCHANGED <<lsn, gen, flushed, ckpt, mode, fenceKind, forgotten,
                   resetSeg, fenceRounds, lost>>
    /\ UNCHANGED a1vars
    /\ UNCHANGED contactVars

-----------------------------------------------------------------------------
\* the maint phase.

\* the reclaim pass of a fenced shard.  the code returns at once.  the
\* candidate change turns a long follower fence into needsCatchup.
FencedReclaim(s) ==
    LET rounds == fenceRounds[s] + 1
        candidate == EscalateAfter > 0 /\ fenceKind[s] = "follower" /\ rounds >= EscalateAfter
        a1 == DesignA1 /\ A1Eligible(s) /\ A1Escalate(s, rounds)
        reportStuck == DesignA1 /\ ShrinkStuckInSync /\ fenceKind[s] = "follower" /\ inSync[s] /\ A1Trigger(s, rounds)
    IN
    IF candidate \/ a1
      THEN /\ mode' = [mode EXCEPT ![s] = "needsCatchup"]
           /\ fenceKind' = [fenceKind EXCEPT ![s] = "none"]
           /\ forgotten' = [forgotten EXCEPT ![s] = TRUE]
           /\ fenceRounds' = [fenceRounds EXCEPT ![s] = 0]
           /\ inSync' = [inSync EXCEPT ![s] = FALSE]
           /\ stuck' = [stuck EXCEPT ![s] = FALSE]
           /\ keepCopy' = [keepCopy EXCEPT ![s] = Counted(s)]
           /\ quietEscalated' = (quietEscalated \/ (a1 /\ ~contact[s] /\ ~BytesDue(s)))
           /\ contact' = [contact EXCEPT ![s] = TRUE]
           /\ IF a1 /\ A1ForgetBeforeMarker
                THEN /\ markerLater' = [markerLater EXCEPT ![s] = TRUE]
                     /\ UNCHANGED marker
                ELSE /\ marker' = [marker EXCEPT ![s] = TRUE]
                     /\ UNCHANGED markerLater
      ELSE /\ fenceRounds' = [fenceRounds EXCEPT ![s] = Min(rounds, MaxRounds)]
           /\ forgotten' = IF BugFencedShardForgets
                             THEN [forgotten EXCEPT ![s] = TRUE]
                             ELSE forgotten
           /\ stuck' = IF reportStuck
                         THEN [stuck EXCEPT ![s] = TRUE]
                         ELSE stuck
           /\ UNCHANGED <<mode, fenceKind, inSync, keepCopy, marker, markerLater>>
           /\ UNCHANGED contactVars

\* the reclaim pass of one shard.  a normal shard flushes and moves its
\* checkpoint.  a fenced shard keeps its checkpoint, because a fenced shard
\* can still roll back.  a needsCatchup shard calls ForgetShard, so its old
\* records do not keep segments that other shards no longer need.
ShardReclaim(s) ==
    /\ phase = "maint"
    /\ s \notin maintDone
    /\ maintDone' = maintDone \cup {s}
    /\ CASE mode[s] = "normal" ->
              /\ flushed' = [flushed EXCEPT ![s] = lsn[s]]
              /\ ckpt' = [ckpt EXCEPT ![s] = Max(ckpt[s], lsn[s] + 1)]
              /\ forgotten' = [forgotten EXCEPT ![s] = FALSE]
              /\ fenceRounds' = [fenceRounds EXCEPT ![s] = 0]
              /\ stuck' = [stuck EXCEPT ![s] = FALSE]
              /\ UNCHANGED <<mode, fenceKind, inSync, keepCopy, marker, markerLater>>
              /\ UNCHANGED contactVars
         [] mode[s] = "fenced" ->
              /\ FencedReclaim(s)
              /\ UNCHANGED <<flushed, ckpt>>
         [] mode[s] = "needsCatchup" ->
              /\ forgotten' = IF BugStuckShardPinsWAL
                                THEN forgotten
                                ELSE [forgotten EXCEPT ![s] = TRUE]
              /\ UNCHANGED <<flushed, ckpt, fenceRounds, mode, fenceKind>>
              /\ UNCHANGED <<inSync, keepCopy, marker, markerLater, stuck>>
              /\ UNCHANGED contactVars
    /\ UNCHANGED <<segs, active, nextId, lsn, gen, resetSeg, phase, lost, crashes>>

SegFree(seg) == \A s \in Shards : SpanFree(seg, s)

\* the number of sealed segments, from the oldest one, that reclaim removes.
FreePrefix ==
    IF \A i \in 1..Len(segs) : SegFree(segs[i])
      THEN Len(segs)
      ELSE CHOOSE k \in 0..(Len(segs) - 1) :
             /\ \A i \in 1..k : SegFree(segs[i])
             /\ ~SegFree(segs[k + 1])

NeededSpan(sp, s) ==
    /\ sp.has
    /\ sp.g = gen[s]
    /\ mode[s] # "needsCatchup" \/ keepCopy[s]
    /\ sp.hi > flushed[s]

CoordReclaim ==
    /\ phase = "maint"
    /\ maintDone = Shards
    /\ LET k == FreePrefix
       IN /\ segs' = SubSeq(segs, k + 1, Len(segs))
          /\ lost' = \/ lost
                     \/ \E i \in 1..k, s \in Shards : NeededSpan(segs[i].span[s], s)
    /\ phase' = "write"
    /\ UNCHANGED <<active, nextId, lsn, gen, flushed, ckpt, mode, fenceKind,
                   forgotten, resetSeg, fenceRounds, maintDone>>
    /\ UNCHANGED a1vars
    /\ UNCHANGED contactVars

-----------------------------------------------------------------------------

Next ==
    \/ \E s \in Shards :
         \/ Write(s)
         \/ Fence(s)
         \/ Unfence(s)
         \/ LatchNeedsCatchup(s)
         \/ Install(s)
         \/ ShardReclaim(s)
         \/ SetInSync(s)
         \/ ShrinkStuckInSyncFollower(s)
         \/ WriteMarkerLate(s)
         \/ LoseContact(s)
         \/ RegainContact(s)
    \/ Tick
    \/ Crash
    \/ CoordReclaim

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* invariants.

\* a stuck shard does not make the WAL grow.  without this the node WAL fills
\* the disk and every shard on the node stops.
SegmentsBounded == Len(segs) <= MaxSealed

\* reclaim never removes a record that a shard needs to recover.  without
\* this a restart loses acknowledged writes of that shard.
NoNeededRecordReclaimed == ~lost

\* A1 never escalates a follower on the time trigger while it has no contact
\* with its primary and keeps fewer than PinTrigger segments.  without this
\* the controller cannot elect that follower when the primary failed.
NoTimeEscalationWithoutContact == ~quietEscalated

\* every needed record is still in the WAL.
NeededRecordsRetained ==
    \A s \in Shards :
      (mode[s] # "needsCatchup" \/ keepCopy[s]) =>
        \A l \in (flushed[s] + 1)..lsn[s] :
          \/ /\ active[s].has
             /\ active[s].g = gen[s]
             /\ active[s].lo <= l
             /\ l <= active[s].hi
          \/ \E i \in 1..Len(segs) :
               /\ segs[i].span[s].has
               /\ segs[i].span[s].g = gen[s]
               /\ segs[i].span[s].lo <= l
               /\ l <= segs[i].span[s].hi

=============================================================================
