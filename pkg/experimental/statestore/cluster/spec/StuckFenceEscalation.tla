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
 * would cancel every escalation while the WAL fills the disk.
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
    pinned,       \* the shard pins more WAL bytes than the byte trigger allows
    moved,        \* replay raised the applied LSN after Assess
    unseen,       \* replay raised the applied LSN after the last assessment
    restarted,    \* the fence timer restarted after Assess
    fence,        \* number of the current fence
    stFence,      \* the fence that Assess saw
    floor,        \* WAL floor of the shard
    stFloor,      \* the floor that Assess saw
    installing,   \* a snapshot install removed the shard from the WAL
    protected,    \* the table lists the follower in InSync or Expanding
    forgotten,    \* the node forgot the WAL records of the shard
    installs, tables, faults

env == <<pinned, moved, unseen, restarted, fence, floor, installing,
         protected, installs, tables>>
vars == <<pc, trigger, catchup, pinned, moved, unseen, restarted, fence,
          stFence, floor, stFloor, installing, protected, forgotten,
          installs, tables, faults>>

TypeOK ==
    /\ pc \in {"idle", "assessed", "canceled"}
    /\ trigger \in {"none", "bytes", "time"}
    /\ catchup \in {"running", "stopping", "stopped"}
    /\ {pinned, moved, unseen, restarted, installing, protected, forgotten} \subseteq BOOLEAN
    /\ fence \in 0..MaxFences /\ stFence \in 0..MaxFences
    /\ floor \in 0..MaxInstalls /\ stFloor \in 0..MaxInstalls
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
    /\ fence = 0
    /\ stFence = 0
    /\ floor = 0
    /\ stFloor = 0
    /\ installing = FALSE
    /\ protected = FALSE
    /\ forgotten = FALSE
    /\ installs = 0
    /\ tables = 0
    /\ faults = 0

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
    /\ stFloor' = floor
    /\ moved' = FALSE
    /\ unseen' = FALSE
    /\ restarted' = FALSE
    /\ UNCHANGED <<catchup, pinned, fence, floor, installing, protected,
                   forgotten, installs, tables, faults>>

\* the conditions that the code checks before the cancel and before the
\* release.
Current ==
    /\ ~forgotten
    /\ installing => Bug = "install"
    /\ protected => Bug = "protected"
    /\ fence # stFence => Bug = "fence"
    /\ trigger = "bytes" =>
        /\ floor = stFloor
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
    /\ UNCHANGED <<trigger, stFence, stFloor, forgotten, faults>>

CatchupStops ==
    /\ catchup = "stopping"
    /\ catchup' = "stopped"
    /\ UNCHANGED env
    /\ UNCHANGED <<pc, trigger, stFence, stFloor, forgotten, faults>>

\* the node starts a new catchup when it does not release the WAL.
Release ==
    /\ pc = "canceled"
    /\ catchup = "stopped"
    /\ pc' = "idle"
    /\ catchup' = "running"
    /\ forgotten' = (forgotten \/ Current)
    /\ pinned' = (pinned /\ ~forgotten')
    /\ UNCHANGED <<trigger, moved, unseen, restarted, fence, stFence, floor,
                   stFloor, installing, protected, installs, tables, faults>>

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
    /\ UNCHANGED <<trigger, stFence, stFloor, forgotten>>

-----------------------------------------------------------------------------
\* the rest of the node.

escalation == <<pc, trigger, catchup, stFence, stFloor, faults>>

\* replay appends to the WAL of the fenced shard, so the floor stays.
Replay ==
    /\ catchup # "stopped"
    /\ ~forgotten /\ ~installing
    /\ moved' = TRUE
    /\ unseen' = TRUE
    /\ pinned' \in {pinned, TRUE}
    /\ UNCHANGED escalation
    /\ UNCHANGED <<restarted, fence, floor, installing, protected, forgotten,
                   installs, tables>>

\* SendReport assesses the shard without reconcileMu.  it skips a shard that
\* an install removed from the WAL.
Report ==
    /\ restarted' = (restarted \/ (unseen /\ ~installing))
    /\ unseen' = (unseen /\ installing)
    /\ UNCHANGED escalation
    /\ UNCHANGED <<pinned, moved, fence, floor, installing, protected,
                   forgotten, installs, tables>>

\* the follower leaves the fence and enters it again.  a checkpoint between
\* the two can release the WAL.
NewFence ==
    /\ fence < MaxFences
    /\ ~forgotten /\ ~installing
    /\ fence' = fence + 1
    /\ restarted' = TRUE
    /\ unseen' = FALSE
    /\ pinned' \in {pinned, FALSE}
    /\ UNCHANGED escalation
    /\ UNCHANGED <<moved, floor, installing, protected, forgotten, installs,
                   tables>>

StartInstall ==
    /\ installs < MaxInstalls
    /\ catchup # "stopped"
    /\ ~installing
    /\ installs' = installs + 1
    /\ installing' = TRUE
    /\ pinned' = FALSE
    /\ UNCHANGED escalation
    /\ UNCHANGED <<moved, unseen, restarted, fence, floor, protected,
                   forgotten, tables>>

\* the snapshot can have the applied LSN that the shard had before.
FinishInstall ==
    /\ installing
    /\ catchup # "stopped"
    /\ installing' = FALSE
    /\ forgotten' = FALSE
    /\ floor' = floor + 1
    /\ \E up \in BOOLEAN : moved' = (moved \/ up) /\ unseen' = (unseen \/ up)
    /\ UNCHANGED escalation
    /\ UNCHANGED <<pinned, restarted, fence, protected, installs, tables>>

Protect ==
    /\ tables < MaxTables
    /\ tables' = tables + 1
    /\ protected' = ~protected
    /\ UNCHANGED escalation
    /\ UNCHANGED <<pinned, moved, unseen, restarted, fence, floor, installing,
                   forgotten, installs>>

Next ==
    \/ \E t \in {"bytes", "time"} : Assess(t)
    \/ Cancel \/ CatchupStops \/ Release \/ MarkerFault
    \/ Replay \/ Report \/ NewFence \/ StartInstall \/ FinishInstall \/ Protect

\* Replay and Report have no fairness and no bound.  the node must release
\* the WAL whether they run or not.
Spec ==
    /\ Init /\ [][Next]_vars
    /\ WF_vars(Assess("bytes")) /\ WF_vars(Cancel)
    /\ WF_vars(CatchupStops) /\ WF_vars(Release)

-----------------------------------------------------------------------------
\* the node forgets only the fence that it assessed.  otherwise it drops
\* records of a healthy copy, of a running install or of a counted replica.
ReleaseIsCurrent ==
    [][(forgotten' /\ ~forgotten) =>
        /\ fence = stFence
        /\ ~installing
        /\ ~protected
        /\ trigger = "bytes" => floor = stFloor
        /\ trigger = "time" => ~moved]_vars

\* replay progress and reports alone never stop the byte trigger.
ByteDeclineHasCause ==
    [][(pc # "idle" /\ pc' = "idle" /\ trigger = "bytes" /\ ~forgotten' /\ faults' = faults) =>
        \/ fence # stFence
        \/ floor # stFloor
        \/ installing
        \/ protected]_vars

\* without this one fenced follower fills the WAL disk of the node.
PinEnds == pinned ~> (~pinned \/ protected)
=============================================================================
