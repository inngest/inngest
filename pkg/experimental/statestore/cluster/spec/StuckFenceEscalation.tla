------------------------ MODULE StuckFenceEscalation ------------------------
(*
 * one escalation of a stuck fenced follower.  the code is assessFencedShard,
 * fenceTriggerCurrentLocked and escalateStuckFencedShardLocked in
 * pkg/experimental/statestore/cluster/node.go.
 *
 * the steps of the node.
 *   - Assess reads the fence, the WAL floor and the applied LSN, and picks the
 *     trigger.  the byte trigger wins when the shard pins too many bytes.
 *   - Cancel checks the values again and cancels the catchup.
 *   - CatchupStops waits for the batch in progress.
 *   - Release checks the values a last time, then writes the install marker
 *     and forgets the WAL records of the shard.
 *
 * replay, status reports, new fences, installs and table changes can run
 * between any two of these steps.  replay and reports have no bound.
 * SharedWALReclaim.tla checks which records the node can drop, and its
 * escalation is one step.  QueueCatchupReplay.tla checks the timer across
 * catchup retries with the byte trigger off.
 *
 * the byte trigger must not depend on replay.  a replay that never stops
 * would cancel every escalation while the WAL fills the disk.  a checkpoint
 * during replay can raise the WAL floor of the fenced shard, so the byte
 * trigger checks the pin at the current floor and not the floor that Assess
 * saw.
 *
 * a follower in InSync, PreBarrierInSync or Expanding is protected.  the node
 * does not escalate it.  it reports Stuck, and the controller removes it from
 * the protected set.  the byte trigger reports Stuck only after a grace, so a
 * short fence for a truncate does not remove the follower from InSync.
 *)
EXTENDS Naturals

CONSTANTS
    Bug,          \* "none" or one broken check
    MaxFences,    \* bound on new fences
    MaxInstalls,  \* bound on snapshot installs
    MaxTables,    \* bound on changes of the protected set
    MaxFaults     \* bound on failed marker writes

VARIABLES
    pc,           \* "idle", "assessed" or "canceled"
    trigger,      \* "none", "bytes" or "time"
    catchup,      \* "running", "stopping" or "stopped"
    pinned,       \* at its current floor the shard pins more WAL bytes than the byte trigger allows
    moved,        \* replay raised the applied LSN after Assess
    unseen,       \* replay raised the applied LSN after the last assessment
    restarted,    \* the fence timer restarted after Assess
    crept,        \* the WAL floor of the shard moved after Assess
    fence,        \* number of the current fence
    stFence,      \* the fence that Assess saw
    installing,   \* a snapshot install removed the shard from the WAL
    protected,    \* the table lists the follower in InSync or Expanding
    forgotten,    \* the node forgot the WAL records of the shard
    grace,        \* the byte grace of a protected follower.  "none", "running" or "over"
    stuck,        \* the last assessment reported the shard Stuck
    installs, tables, faults

env == <<pinned, moved, unseen, restarted, crept, fence, installing,
         protected, installs, tables>>
report == <<grace, stuck>>
vars == <<pc, trigger, catchup, pinned, moved, unseen, restarted, crept,
          fence, stFence, installing, protected, forgotten, grace, stuck,
          installs, tables, faults>>

TypeOK ==
    /\ pc \in {"idle", "assessed", "canceled"}
    /\ trigger \in {"none", "bytes", "time"}
    /\ catchup \in {"running", "stopping", "stopped"}
    /\ {pinned, moved, unseen, restarted, crept, installing, protected,
        forgotten, stuck} \subseteq BOOLEAN
    /\ fence \in 0..MaxFences /\ stFence \in 0..MaxFences
    /\ grace \in {"none", "running", "over"}
    /\ installs \in 0..MaxInstalls
    /\ tables \in 0..MaxTables
    /\ faults \in 0..MaxFaults

Init ==
    /\ pc = "idle"
    /\ trigger = "none"
    /\ catchup = "running"
    /\ pinned \in BOOLEAN
    /\ moved = FALSE
    /\ unseen = FALSE
    /\ restarted = FALSE
    /\ crept = FALSE
    /\ fence = 0
    /\ stFence = 0
    /\ installing = FALSE
    /\ protected = FALSE
    /\ forgotten = FALSE
    /\ grace = "none"
    /\ stuck = FALSE
    /\ installs = 0
    /\ tables = 0
    /\ faults = 0

-----------------------------------------------------------------------------
\* each assessment updates the byte grace.  the grace starts at the first
\* assessment that finds the shard above the cap, and it ends when an
\* assessment finds the shard at or below the cap.  progress does not restart
\* it.
NextGrace(progress) ==
    IF ~pinned THEN "none"
    ELSE IF grace = "none" \/ (progress /\ Bug = "grace") THEN "running"
    ELSE grace

\* a protected follower reports Stuck for bytes only after the grace.  the
\* time trigger needs an assessment without progress.
Observe(progress) ==
    LET g == NextGrace(progress)
    IN /\ grace' = g
       /\ \E late \in BOOLEAN :
            stuck' = ((pinned /\ (~protected \/ g = "over")) \/ (late /\ ~progress))

-----------------------------------------------------------------------------
\* the escalation.  one reclaim pass runs at a time and locks reconcileMu.

\* progress restarts the timer, so the time trigger needs an assessment
\* without progress.
Assess(t) ==
    /\ pc = "idle"
    /\ ~forgotten /\ ~installing /\ ~protected
    /\ IF pinned THEN t = "bytes" ELSE t = "time" /\ ~unseen
    /\ pc' = "assessed"
    /\ trigger' = t
    /\ stFence' = fence
    /\ moved' = FALSE
    /\ unseen' = FALSE
    /\ restarted' = FALSE
    /\ crept' = FALSE
    /\ grace' = NextGrace(unseen)
    /\ stuck' = TRUE
    /\ UNCHANGED <<catchup, pinned, fence, installing, protected, forgotten,
                   installs, tables, faults>>

\* the conditions that the code checks before the cancel and before the
\* release.  the byte trigger reads the pin at the current WAL floor.
Current ==
    /\ ~forgotten
    /\ installing => Bug = "install"
    /\ protected => Bug = "protected"
    /\ fence # stFence => Bug = "fence"
    /\ trigger = "bytes" =>
        /\ pinned
        /\ Bug = "floor" => ~crept
        /\ Bug = "applied" => ~moved
        /\ Bug = "timer" => ~restarted
    /\ trigger = "time" => (~moved /\ ~restarted) \/ Bug = "progress"

Cancel ==
    /\ pc = "assessed"
    /\ IF Current
         THEN /\ pc' = "canceled"
              /\ catchup' = IF catchup = "running" THEN "stopping" ELSE catchup
         ELSE pc' = "idle" /\ UNCHANGED catchup
    /\ UNCHANGED env
    /\ UNCHANGED report
    /\ UNCHANGED <<trigger, stFence, forgotten, faults>>

CatchupStops ==
    /\ catchup = "stopping"
    /\ catchup' = "stopped"
    /\ UNCHANGED env
    /\ UNCHANGED report
    /\ UNCHANGED <<pc, trigger, stFence, forgotten, faults>>

\* the node starts a new catchup when it does not release the WAL.  a release
\* clears the fence tracking of the shard.
Release ==
    /\ pc = "canceled"
    /\ catchup = "stopped"
    /\ pc' = "idle"
    /\ catchup' = "running"
    /\ forgotten' = (forgotten \/ Current)
    /\ pinned' = (pinned /\ ~forgotten')
    /\ grace' = IF forgotten' THEN "none" ELSE grace
    /\ stuck' = (stuck /\ ~forgotten')
    /\ UNCHANGED <<trigger, moved, unseen, restarted, crept, fence, stFence,
                   installing, protected, installs, tables, faults>>

\* a failed marker write keeps the fence and the WAL records.
MarkerFault ==
    /\ pc = "canceled"
    /\ catchup = "stopped"
    /\ Current
    /\ faults < MaxFaults
    /\ faults' = faults + 1
    /\ pc' = "idle"
    /\ catchup' = "running"
    /\ UNCHANGED env
    /\ UNCHANGED report
    /\ UNCHANGED <<trigger, stFence, forgotten>>

\* the reclaim pass assesses a protected follower and reports the result.  it
\* does not escalate it.
AssessProtected ==
    /\ pc = "idle"
    /\ protected /\ ~forgotten /\ ~installing
    /\ restarted' = (restarted \/ unseen)
    /\ unseen' = FALSE
    /\ Observe(unseen)
    /\ UNCHANGED <<pc, trigger, catchup, stFence, faults>>
    /\ UNCHANGED <<pinned, moved, crept, fence, installing, protected,
                   forgotten, installs, tables>>

-----------------------------------------------------------------------------
\* the rest of the node.

escalation == <<pc, trigger, catchup, stFence, faults>>

\* replay appends to the WAL of the fenced shard.
Replay ==
    /\ catchup # "stopped"
    /\ ~forgotten /\ ~installing
    /\ moved' = TRUE
    /\ unseen' = TRUE
    /\ pinned' \in {pinned, TRUE}
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<restarted, crept, fence, installing, protected, forgotten,
                   installs, tables>>

\* replay applies records and a checkpoint raises the WAL floor.  the shard
\* still pins more bytes than the byte trigger allows.  this repeats without a
\* bound when the floor moves slower than the node writes.
FloorCreeps ==
    /\ catchup # "stopped"
    /\ ~forgotten /\ ~installing
    /\ pinned
    /\ moved' = TRUE
    /\ unseen' = TRUE
    /\ crept' = TRUE
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<pinned, restarted, fence, installing, protected, forgotten,
                   installs, tables>>

\* replay applies records and a checkpoint raises the WAL floor until the
\* shard pins no more bytes than the byte trigger allows.
FloorDrops ==
    /\ catchup # "stopped"
    /\ ~forgotten /\ ~installing
    /\ pinned' = FALSE
    /\ moved' = TRUE
    /\ unseen' = TRUE
    /\ crept' = TRUE
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<restarted, fence, installing, protected, forgotten,
                   installs, tables>>

\* SendReport assesses the shard without reconcileMu.  it skips a shard that
\* an install removed from the WAL, and it reports that shard as not Stuck.
Report ==
    /\ restarted' = (restarted \/ (unseen /\ ~installing))
    /\ unseen' = (unseen /\ installing)
    /\ IF installing \/ forgotten
         THEN stuck' = FALSE /\ UNCHANGED grace
         ELSE Observe(unseen)
    /\ UNCHANGED escalation
    /\ UNCHANGED <<pinned, moved, crept, fence, installing, protected,
                   forgotten, installs, tables>>

\* the follower leaves the fence and enters it again.  a checkpoint between
\* the two can release the WAL.  the new fence starts a new grace.
NewFence ==
    /\ fence < MaxFences
    /\ ~forgotten /\ ~installing
    /\ fence' = fence + 1
    /\ restarted' = TRUE
    /\ unseen' = FALSE
    /\ pinned' \in {pinned, FALSE}
    /\ grace' = "none"
    /\ stuck' = FALSE
    /\ UNCHANGED escalation
    /\ UNCHANGED <<moved, crept, installing, protected, forgotten, installs,
                   tables>>

StartInstall ==
    /\ installs < MaxInstalls
    /\ catchup # "stopped"
    /\ ~installing
    /\ installs' = installs + 1
    /\ installing' = TRUE
    /\ pinned' = FALSE
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<moved, unseen, restarted, crept, fence, protected,
                   forgotten, tables>>

\* the snapshot moves the WAL floor.  it can have the applied LSN that the
\* shard had before.
FinishInstall ==
    /\ installing
    /\ catchup # "stopped"
    /\ installing' = FALSE
    /\ forgotten' = FALSE
    /\ crept' = TRUE
    /\ \E up \in BOOLEAN : moved' = (moved \/ up) /\ unseen' = (unseen \/ up)
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<pinned, restarted, fence, protected, installs, tables>>

Protect ==
    /\ tables < MaxTables
    /\ tables' = tables + 1
    /\ protected' = ~protected
    /\ UNCHANGED escalation
    /\ UNCHANGED report
    /\ UNCHANGED <<pinned, moved, unseen, restarted, crept, fence, installing,
                   forgotten, installs>>

\* time passes until the byte grace is over.
Tick ==
    /\ grace = "running"
    /\ grace' = "over"
    /\ UNCHANGED <<pc, trigger, catchup, pinned, moved, unseen, restarted,
                   crept, fence, stFence, installing, protected, forgotten,
                   stuck, installs, tables, faults>>

Next ==
    \/ \E t \in {"bytes", "time"} : Assess(t)
    \/ Cancel \/ CatchupStops \/ Release \/ MarkerFault \/ AssessProtected
    \/ Replay \/ FloorCreeps \/ FloorDrops \/ Report \/ NewFence
    \/ StartInstall \/ FinishInstall \/ Protect \/ Tick

\* Replay, FloorCreeps and Report have no fairness and no bound.  the node
\* must release the WAL whether they run or not.
Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(Assess("bytes")) /\ WF_vars(Cancel)
    /\ WF_vars(CatchupStops) /\ WF_vars(Release)
    /\ WF_vars(AssessProtected) /\ WF_vars(Tick)

-----------------------------------------------------------------------------
\* the node forgets only the fence that it assessed.  otherwise it drops
\* records of a healthy copy, of a running install, of a counted replica or of
\* a shard below the byte cap.
ReleaseIsCurrent ==
    [][(forgotten' /\ ~forgotten) =>
        /\ fence = stFence
        /\ ~installing
        /\ ~protected
        /\ trigger = "bytes" => pinned
        /\ trigger = "time" => ~moved]_vars

\* replay progress, checkpoints and reports alone never stop the byte trigger.
ByteDeclineHasCause ==
    [][(pc # "idle" /\ pc' = "idle" /\ trigger = "bytes" /\ ~forgotten' /\ faults' = faults) =>
        \/ fence # stFence
        \/ ~pinned
        \/ installing
        \/ protected]_vars

\* without this one fenced follower fills the WAL disk of the node.
PinEnds == pinned ~> (~pinned \/ protected)

\* a protected follower above the cap reports Stuck when the grace is over.
\* without this the controller keeps it in InSync, and the node never
\* escalates it while it fills the WAL disk.
ProtectedPinReported == (pinned /\ protected) ~> (stuck \/ ~pinned \/ ~protected)
=============================================================================
