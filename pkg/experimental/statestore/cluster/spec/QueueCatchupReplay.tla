------------------------- MODULE QueueCatchupReplay -------------------------
EXTENDS Naturals, Sequences

\* one fenced follower outside InSync hears from its primary.  the byte
\* trigger is off so only the timer can release a stuck WAL.
CONSTANT Bug
VARIABLES phase, chunks, atomic, part, spillable, free, ioFault, markerFault,
          age, applied, high, gen
vars == <<phase, chunks, atomic, part, spillable, free, ioFault, markerFault,
          age, applied, high, gen>>

Limit == 2
Last == 3
Max(a,b) == IF a > b THEN a ELSE b
Min(a,b) == IF a < b THEN a ELSE b
Prefix(i) == chunks[1] + (IF i >= 2 THEN chunks[2] ELSE 0)
                       + (IF i >= 3 THEN chunks[3] ELSE 0)
Total == Prefix(Len(chunks))

\* sizes are in arena chunks.  leased items cannot spill.  an atomic
\* batch releases all earlier allocations when one fails.
Init ==
    /\ phase = "first"
    /\ chunks \in {<<1>>, <<4>>, <<1,2>>, <<1,2,2>>, <<2,1,1>>}
    /\ atomic \in BOOLEAN
    /\ part = 1
    /\ spillable \in 0..5
    /\ free = 0
    /\ ioFault \in BOOLEAN
    /\ markerFault \in BOOLEAN
    /\ age = 0
    /\ applied = 0
    /\ high = 0
    /\ gen = 0

\* a wipe removes the WAL floor.  a retry can finish before the next
\* timer check or a long download can use the rest of the time.
Install ==
    /\ phase \in {"first", "install"}
    /\ applied' \in 0..Last
    /\ age' \in IF phase = "first" \/ Bug = "reset" THEN {0} ELSE age..Limit
    /\ phase' \in IF phase = "install" /\ age' < Limit THEN {"assess", "replay"} ELSE {"assess"}
    /\ free' = 0
    /\ part' = 1
    /\ UNCHANGED <<chunks, atomic, spillable, ioFault, markerFault, high, gen>>

\* high is the largest applied LSN observed across failures and retries.
\* staging a record in the WAL does not change applied.
Assess ==
    /\ phase = "assess"
    /\ LET progress == applied > high /\ Bug # "ignore"
       IN /\ age' = IF progress THEN 0 ELSE age
          /\ high' = IF progress THEN applied ELSE high
    /\ phase' = IF age' = Limit THEN "timeout" ELSE "replay"
    /\ UNCHANGED <<chunks, atomic, part, spillable, free, ioFault, markerFault, applied, gen>>

\* a new fence can replace the expired timer once, even at the same LSN.
\* a failed retry can also raise high without replacing the timer.  the
\* canceled catchup can fail after the cancel and before it stops.
Wait(at, next, skip) ==
    /\ phase = at
    /\ gen' \in gen..1
    /\ age' = IF gen' # gen THEN 0 ELSE age
    /\ applied' \in IF gen' # gen THEN 0..Last ELSE applied..Last
    /\ high' \in IF gen' # gen THEN {applied'} ELSE {high, Max(high, applied')}
    /\ LET stale == gen' # gen /\ Bug # at
           overtaken == high' > high /\ Bug = "overtaken"
           progress == applied' > high' /\ Bug # skip
       IN phase' = IF stale \/ overtaken \/ progress THEN "assess" ELSE next
    /\ UNCHANGED <<chunks, atomic, part, spillable, free, ioFault, markerFault>>

WaitForLock == Wait("timeout", "cancel", "stale")
WaitForApply == Wait("cancel", "marker", "late")

\* one failed write of install.inprogress leaves the floor registered.
WriteMarker ==
    /\ phase = "marker"
    /\ phase' = IF markerFault THEN "assess" ELSE "forgotten"
    /\ markerFault' = FALSE
    /\ UNCHANGED <<chunks, atomic, part, spillable, free, ioFault, age, applied, high, gen>>

\* free counts cumulative bytes freed.  a sequential retry retains the
\* prefix.  a cold claim or lease commit must allocate the whole batch.
Target == IF atomic THEN (IF Bug = "rollback" THEN chunks[part] ELSE Total)
          ELSE Prefix(part)
Spill ==
    /\ phase = "replay"
    /\ phase' = "retry"
    /\ free' = IF Bug = "partial" /\ spillable > 0 THEN 1
               ELSE Max(free, Min(Target, spillable))
    /\ ioFault' \in {ioFault, FALSE}
    /\ UNCHANGED <<chunks, atomic, part, spillable, markerFault, age, applied, high, gen>>

\* a later mutation may need another spill at the same applied LSN.
Retry ==
    /\ phase = "retry"
    /\ LET force == free = spillable \/ (part = 2 /\ Bug \in {"repeated", "rollback"})
       IN phase' = IF ioFault \/ (free < Target /\ ~force) THEN "failed"
                   ELSE IF force \/ free >= Total THEN "applied" ELSE "replay"
    /\ part' = IF phase' = "replay" THEN part + 1 ELSE part
    /\ applied' \in IF phase' = "replay" THEN {applied} ELSE applied..Last
    /\ UNCHANGED <<chunks, atomic, spillable, free, ioFault, markerFault, age, high, gen>>

\* each failed attempt takes one tick.  an older snapshot cannot lower
\* the LSN that the next retry must pass.
Fail ==
    /\ phase = "failed"
    /\ phase' = "install"
    /\ high' = IF Bug = "lower" THEN applied ELSE Max(high, applied)
    /\ age' = age + 1
    /\ UNCHANGED <<chunks, atomic, part, spillable, free, ioFault, markerFault, applied, gen>>

Next == Install \/ Assess \/ WaitForLock \/ WaitForApply \/ WriteMarker
        \/ Spill \/ Retry \/ Fail
Spec == Init /\ [][Next]_vars /\ WF_vars(Next)

ReplayCompletes == ~ioFault ~> phase = "applied"
FenceEnds == <>(phase \in {"applied", "forgotten"})
SpillBeforeForce == phase = "applied" => (free >= Total \/ free = spillable)
ProgressGetsTime == phase \in {"timeout", "cancel", "marker", "forgotten"} => applied <= high
CurrentTimer == phase \in {"cancel", "marker", "forgotten"} => age = Limit
FailureKeepsTimeout ==
    [][(phase = "timeout" /\ high' > high /\ gen' = gen /\ applied' <= high')
        => phase' = "cancel"]_vars
TimerTracksProgress ==
    [][phase = "assess" => age' = (IF applied > high THEN 0 ELSE age)]_vars
HighNeverDrops == [][gen' = gen => high' >= high]_vars
MarkerBeforeForget ==
    [][phase' = "forgotten" => (phase = "marker" /\ ~markerFault)]_vars
=============================================================================
