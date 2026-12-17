---- MODULE ReplicaDeathTimer ----
EXTENDS Naturals

\* the trace starts when the controller first sees one silent node.
\* all other nodes stay healthy and have room for the first RF+1 copy.
CONSTANTS ReplaceAfter, Settle
VARIABLES holding, silent, settled, reset, added
vars == <<holding, silent, settled, reset, added>>

Init ==
    /\ holding \in BOOLEAN
    /\ silent = 0
    /\ settled = 0
    /\ reset = TRUE
    /\ added = FALSE

Cap(n, limit) == IF n < limit THEN n ELSE limit

\* a new leader or boot has no history of missed reports.
\* the settle window starts at the first step that sees the timeout.
Observe(seconds, event) ==
    /\ ~added
    /\ UNCHANGED holding
    /\ reset' = (event # "tick")
    /\ silent' = IF event = "tick" THEN Cap(silent + seconds, ReplaceAfter) ELSE 0
    /\ settled' = IF event = "tick" /\ silent = ReplaceAfter /\ ~holding
                   THEN Cap(settled + seconds, Settle) ELSE 0
    /\ added' = (silent' = ReplaceAfter /\ (holding \/ settled' = Settle))

Next ==
    \/ \E seconds \in 0..360, event \in {"tick", "leader", "boot", "report"} :
        Observe(seconds, event)
    \/ added /\ UNCHANGED vars

Spec == Init /\ [][Next]_vars

ResetOnChange == reset => silent = 0 /\ settled = 0 /\ ~added
WaitForReplacement == added => silent = ReplaceAfter
WaitForSettle == added /\ ~holding => settled = Settle
====
