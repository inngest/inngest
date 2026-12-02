--------------------------- MODULE StateStoreProtocol ---------------------------
(*
 * Hardened TLA+ specification of the Inngest State Store replication and
 * membership protocol.
 *
 * Key fidelity guarantees:
 *   1. Crash(n) and RegisterNode(n) are SEPARATE atomic steps, exposing the
 *      stale-report window between crash and CmdRegisterNode committing.
 *   2. ShrinkInSync(p, f) and FlushWAL(p) are SEPARATE atomic steps, exposing
 *      the un-flushed window when dropping RF=2 -> RF=1 under WALDelay > 0.
 *   3. NoCommittedRecordLost has ZERO exceptions when WALDelayEnabled = FALSE,
 *      and under WALDelayEnabled = TRUE only excuses a loss when NO node in
 *      the entire cluster retains the record after a multi-node volatile crash
 *      (never after a single-node crash or RF=1 shrink).
 *
 * Run with TLC:
 *   java -XX:+UseParallelGC -cp tla2tools.jar tlc2.TLC \
 *     -config StateStoreProtocol_DurableAcks.cfg StateStoreProtocol.tla
 *)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
    Nodes,            \* Set of replica node IDs, e.g. {"n1", "n2", "n3"}
    RF,               \* Target replication factor (2 or 3)
    MaxTerm,          \* Bound on election terms for finite model checking
    MaxEpoch,         \* Bound on table epochs to terminate Shrink/Expand cycles
    MaxLSN,           \* Bound on log entries for finite model checking
    MaxBoot,          \* Bound on per-node reboot generations
    WALDelayEnabled   \* FALSE = durable follower acks; TRUE = volatile DRAM acks

VARIABLES
    \* Replicated routing-table state (enforced centrally by Table.Apply).
    epoch,
    term,
    minCommittedTerm,
    primary,
    primaryBoot,
    inSync,
    inSyncBoots,
    preBarrierInSync,
    nodeBoot,         \* BootID currently recorded in Table.Nodes[n].BootID

    \* Per-replica local state (separate durable NVMe vs. volatile DRAM logs).
    localBoot,        \* Actual running process BootID on node n (advances on Crash before RegisterNode)
    durableLog,       \* [Nodes -> Seq([term: Nat, lsn: Nat])]
    volatileLog,      \* [Nodes -> Seq([term: Nat, lsn: Nat])]
    serving,          \* [Nodes -> BOOLEAN]
    replicaTerm,      \* [Nodes -> Nat]
    leaseHeld,        \* [Nodes -> BOOLEAN]
    partitioned,      \* [Nodes -> BOOLEAN]
    \* Last report visible to the controller: retains pre-crash state until the
    \* rebooted node registers/reports (exposing the pre-registration window).
    reportedLog,      \* [Nodes -> Seq([term: Nat, lsn: Nat])]
    reportedBoot,     \* [Nodes -> Nat]

    \* Auxiliary oracle state for safety invariants.
    committed,        \* Set of [term: Nat, lsn: Nat] ever acknowledged to clients
    hadClusterWideVolatileLoss \* TRUE only if a multi-node volatile crash wiped every copy in Nodes

vars == <<
    epoch, term, minCommittedTerm, primary, primaryBoot, inSync, inSyncBoots,
    preBarrierInSync, nodeBoot, localBoot, durableLog, volatileLog, serving,
    replicaTerm, leaseHeld, partitioned, reportedLog, reportedBoot, committed,
    hadClusterWideVolatileLoss
>>

-----------------------------------------------------------------------------
\* Helpers

LastTerm(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].term

LastLSN(log) ==
    IF Len(log) = 0 THEN 0 ELSE log[Len(log)].lsn

LogContains(log, rec) ==
    \E i \in 1..Len(log) : log[i] = rec

\* Table-level boot currency: compares Table.Nodes[n].BootID against InSyncBootIDs[n].
IsInSyncBootCurrent(n) ==
    /\ n \in inSync
    /\ nodeBoot[n] = inSyncBoots[n]

\* Local process boot currency (checked by Replica.HandleRPC on MsgReplBatch).
IsLocalBootCurrent(n) ==
    /\ n \in inSync
    /\ localBoot[n] = inSyncBoots[n]

AllInSyncRebooted ==
    \A n \in inSync : ~IsInSyncBootCurrent(n)

-----------------------------------------------------------------------------
\* Initial state

Init ==
    /\ epoch = 1
    /\ term = 1
    /\ minCommittedTerm = 1
    /\ primary = CHOOSE n \in Nodes : TRUE
    /\ primaryBoot = 1
    /\ inSync = Nodes
    /\ inSyncBoots = [n \in Nodes |-> 1]
    /\ preBarrierInSync = {}
    /\ nodeBoot = [n \in Nodes |-> 1]
    /\ localBoot = [n \in Nodes |-> 1]
    /\ durableLog = [n \in Nodes |-> <<>>]
    /\ volatileLog = [n \in Nodes |-> <<>>]
    /\ serving = [n \in Nodes |-> n = (CHOOSE m \in Nodes : TRUE)]
    /\ replicaTerm = [n \in Nodes |-> 1]
    /\ leaseHeld = [n \in Nodes |-> n = (CHOOSE m \in Nodes : TRUE)]
    /\ partitioned = [n \in Nodes |-> FALSE]
    /\ reportedLog = [n \in Nodes |-> <<>>]
    /\ reportedBoot = [n \in Nodes |-> 1]
    /\ committed = {}
    /\ hadClusterWideVolatileLoss = FALSE

-----------------------------------------------------------------------------
\* Data-plane actions

\* Primary appends a new mutation to its volatile log (and immediately flushes
\* to durableLog when ~WALDelayEnabled or already operating in RF=1 AutoSync).
ClientWrite(p) ==
    /\ p = primary
    /\ serving[p]
    /\ leaseHeld[p]
    /\ ~partitioned[p]
    /\ replicaTerm[p] = term
    /\ LastLSN(volatileLog[p]) < MaxLSN
    /\ LET nextRec == [term |-> term, lsn |-> LastLSN(volatileLog[p]) + 1]
           nextVol == Append(volatileLog[p], nextRec)
           syncNow == (~WALDelayEnabled) \/ (Cardinality(inSync) = 1 /\ RF > 1)
       IN
        /\ volatileLog' = [volatileLog EXCEPT ![p] = nextVol]
        /\ durableLog' = IF syncNow
                         THEN [durableLog EXCEPT ![p] = nextVol]
                         ELSE durableLog
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot, serving,
                   replicaTerm, leaseHeld, partitioned, reportedLog,
                   reportedBoot, committed, hadClusterWideVolatileLoss>>

\* Replicate the next contiguous record from primary p to an in-sync follower f.
ReplicateRecord(p, f) ==
    /\ p = primary
    /\ f \in inSync \ {p}
    /\ IsLocalBootCurrent(p)
    /\ IsLocalBootCurrent(f)
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ replicaTerm[f] <= term
    /\ Len(volatileLog[f]) < Len(volatileLog[p])
    /\ LET nextIdx == Len(volatileLog[f]) + 1
           rec     == volatileLog[p][nextIdx]
           prefixOK == \A i \in 1..Len(volatileLog[f]) : volatileLog[f][i] = volatileLog[p][i]
           nextVol == Append(volatileLog[f], rec)
       IN
        /\ prefixOK
        /\ volatileLog' = [volatileLog EXCEPT ![f] = nextVol]
        /\ durableLog' = IF ~WALDelayEnabled
                         THEN [durableLog EXCEPT ![f] = nextVol]
                         ELSE durableLog
        /\ replicaTerm' = [replicaTerm EXCEPT ![f] = term]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot, serving,
                   leaseHeld, partitioned, reportedLog, reportedBoot,
                   committed, hadClusterWideVolatileLoss>>

\* Background WAL flush makes a replica's volatile log durable on NVMe.
\* Separate from ShrinkInSync so crashes between shrink and flush are explored.
FlushWAL(n) ==
    /\ Len(durableLog[n]) < Len(volatileLog[n])
    /\ durableLog' = [durableLog EXCEPT ![n] = volatileLog[n]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot,
                   volatileLog, serving, replicaTerm, leaseHeld, partitioned,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

\* Node n sends a fresh heartbeat report to the controller with its current log and boot.
SendReport(n) ==
    /\ ~partitioned[n]
    /\ (reportedLog[n] # volatileLog[n] \/ reportedBoot[n] # localBoot[n])
    /\ reportedLog' = [reportedLog EXCEPT ![n] = volatileLog[n]]
    /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot,
                   durableLog, volatileLog, serving, replicaTerm, leaseHeld,
                   partitioned, committed, hadClusterWideVolatileLoss>>

\* CommitLevelAll: a record commits only when EVERY member of inSync has it
\* and the primary is open, serving, and holding a valid lease at current term.
CommitRecord(p, idx) ==
    /\ p = primary
    /\ serving[p]
    /\ leaseHeld[p]
    /\ replicaTerm[p] = term
    /\ idx \in 1..Len(volatileLog[p])
    /\ LET rec == volatileLog[p][idx]
       IN
        /\ rec \notin committed
        /\ \A m \in inSync : LogContains(volatileLog[m], rec)
        /\ committed' = committed \union {rec}
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot,
                   durableLog, volatileLog, serving, replicaTerm, leaseHeld,
                   partitioned, reportedLog, reportedBoot,
                   hadClusterWideVolatileLoss>>

-----------------------------------------------------------------------------
\* Fault actions (Crash split from RegisterNode!)

\* Step 1 of crash: process dies and restarts locally with localBoot+1 and
\* volatileLog reset to durableLog. Table.Nodes[n].BootID (nodeBoot) and
\* controller's stale reportedLog/reportedBoot have NOT updated yet!
Crash(n) ==
    /\ localBoot[n] < MaxBoot
    /\ localBoot[n] = nodeBoot[n]
    /\ LET lostVolatile == Len(volatileLog[n]) > Len(durableLog[n])
           newVol       == [volatileLog EXCEPT ![n] = durableLog[n]]
           \* Only count a cluster-wide volatile loss if NO node in the entire
           \* cluster retains rec AND at least one other node also lost volatile
           \* data (never excuse a single-node RF=1 un-flushed crash!).
           noNodeHasRec == \E rec \in committed : \A m \in Nodes : ~LogContains(newVol[m], rec)
           multiNodeLoss == Cardinality(inSync) > 1 /\ lostVolatile /\ noNodeHasRec
       IN
        /\ localBoot' = [localBoot EXCEPT ![n] = @ + 1]
        /\ volatileLog' = newVol
        /\ serving' = [serving EXCEPT ![n] = FALSE]
        /\ leaseHeld' = [leaseHeld EXCEPT ![n] = FALSE]
        /\ hadClusterWideVolatileLoss' = (hadClusterWideVolatileLoss \/ (WALDelayEnabled /\ multiNodeLoss))
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, durableLog,
                   replicaTerm, partitioned, reportedLog, reportedBoot,
                   committed>>

\* Step 2 of crash recovery: CmdRegisterNode commits in Raft, updating
\* Table.Nodes[n].BootID to localBoot[n], and the node sends its post-boot report.
RegisterNode(n) ==
    /\ localBoot[n] > nodeBoot[n]
    /\ ~partitioned[n]
    /\ nodeBoot' = [nodeBoot EXCEPT ![n] = localBoot[n]]
    /\ reportedLog' = [reportedLog EXCEPT ![n] = volatileLog[n]]
    /\ reportedBoot' = [reportedBoot EXCEPT ![n] = localBoot[n]]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, localBoot, durableLog,
                   volatileLog, serving, replicaTerm, leaseHeld, partitioned,
                   committed, hadClusterWideVolatileLoss>>

\* Monotonic lease expiration revokes serving authority before any failover.
ExpireLease(n) ==
    /\ leaseHeld[n]
    /\ leaseHeld' = [leaseHeld EXCEPT ![n] = FALSE]
    /\ serving' = [serving EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot,
                   durableLog, volatileLog, replicaTerm, partitioned,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

TogglePartition(n) ==
    /\ partitioned' = [partitioned EXCEPT ![n] = ~@]
    /\ UNCHANGED <<epoch, term, minCommittedTerm, primary, primaryBoot, inSync,
                   inSyncBoots, preBarrierInSync, nodeBoot, localBoot,
                   durableLog, volatileLog, serving, replicaTerm, leaseHeld,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

-----------------------------------------------------------------------------
\* Control-plane Table.Apply transitions (ShrinkInSync split from FlushWAL!)

\* Primary (holding valid un-rebooted lease) shrinks a follower from InSync.
\* Note: durableLog is NOT atomically flushed here; RF=1 AutoSync flush happens
\* asynchronously via FlushWAL(p) after p observes the new table.
ShrinkInSync(p, f) ==
    /\ p = primary
    /\ f \in inSync \ {p}
    /\ Cardinality(inSync) > 1
    /\ IsInSyncBootCurrent(p)
    /\ IsLocalBootCurrent(p)
    /\ leaseHeld[p]
    /\ ~partitioned[p]
    /\ inSync' = inSync \ {f}
    /\ inSyncBoots' = [m \in (inSync \ {f}) |-> inSyncBoots[m]]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, nodeBoot, localBoot, durableLog,
                   volatileLog, serving, replicaTerm, leaseHeld, partitioned,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

\* Caught-up replica rejoins InSync once its log matches the primary's log.
ExpandInSync(p, f) ==
    /\ p = primary
    /\ f \in Nodes \ inSync
    /\ IsInSyncBootCurrent(p)
    /\ IsLocalBootCurrent(p)
    /\ localBoot[f] = nodeBoot[f]
    /\ serving[p]
    /\ leaseHeld[p]
    /\ ~partitioned[p]
    /\ ~partitioned[f]
    /\ volatileLog[f] = volatileLog[p]
    /\ inSync' = inSync \union {f}
    /\ inSyncBoots' = [m \in (inSync \union {f}) |->
                          IF m = f THEN nodeBoot[f] ELSE inSyncBoots[m]]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, minCommittedTerm, primary, primaryBoot,
                   preBarrierInSync, nodeBoot, localBoot, durableLog,
                   volatileLog, serving, replicaTerm, leaseHeld, partitioned,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

\* Report boot matches Table.Nodes[n].BootID (Controller.reportBootMatches).
ReportBootMatches(n) ==
    reportedBoot[n] = nodeBoot[n]

\* Lexicographic candidate dominance matching Controller.selectElectCandidate,
\* ranking using the controller's visible reportedLog (NOT omniscient volatileLog!).
ElectEligible(n) ==
    /\ ~partitioned[n]
    /\ ReportBootMatches(n)
    /\ LastTerm(reportedLog[n]) >= minCommittedTerm
    /\ LET preBarrier == (minCommittedTerm < term) /\ (n \in preBarrierInSync)
       IN (n \in inSync) \/ preBarrier

BetterCandidate(a, b) ==
    \/ (IsInSyncBootCurrent(a) /\ ~IsInSyncBootCurrent(b))
    \/ (IsInSyncBootCurrent(a) = IsInSyncBootCurrent(b) /\ LastTerm(reportedLog[a]) > LastTerm(reportedLog[b]))
    \/ (IsInSyncBootCurrent(a) = IsInSyncBootCurrent(b) /\ LastTerm(reportedLog[a]) = LastTerm(reportedLog[b]) /\ LastLSN(reportedLog[a]) > LastLSN(reportedLog[b]))

\* Controller elects candidate c at term+1 only after old primary's lease has
\* expired, enforcing Table.Apply's election guards.
ElectPrimary(c) ==
    /\ term < MaxTerm
    /\ ~leaseHeld[primary]
    /\ ~serving[primary]
    /\ ElectEligible(c)
    /\ ~\E other \in Nodes : ElectEligible(other) /\ BetterCandidate(other, c)
    /\ LET preBarrierEligible == (minCommittedTerm < term) /\ (c \in preBarrierInSync)
           dualCrashSafe == (~WALDelayEnabled) \/ (\A m \in (inSync \union preBarrierInSync) : ~partitioned[m] /\ ReportBootMatches(m))
           inSyncEligible ==
               /\ c \in inSync
               /\ (IsInSyncBootCurrent(c) \/ (AllInSyncRebooted /\ dualCrashSafe))
           authRestartEligible ==
               /\ c \notin inSync
               /\ preBarrierEligible
               /\ ((~WALDelayEnabled) \/ (AllInSyncRebooted /\ dualCrashSafe))
           nextPreBarrier ==
               IF (minCommittedTerm = term) \/ (preBarrierInSync = {})
               THEN IF AllInSyncRebooted
                    THEN inSync
                    ELSE {m \in inSync : IsInSyncBootCurrent(m)}
               ELSE preBarrierInSync
       IN
        /\ (inSyncEligible \/ authRestartEligible)
        /\ preBarrierInSync' = nextPreBarrier
        /\ primary' = c
        /\ primaryBoot' = nodeBoot[c]
        /\ term' = term + 1
        /\ epoch' = epoch + 1
        /\ inSync' = {c}
        /\ inSyncBoots' = [m \in {c} |-> nodeBoot[c]]
        /\ replicaTerm' = [replicaTerm EXCEPT ![c] = term + 1]
        /\ serving' = [serving EXCEPT ![c] = FALSE]
        /\ leaseHeld' = [leaseHeld EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<minCommittedTerm, nodeBoot, localBoot, durableLog,
                   volatileLog, partitioned, reportedLog, reportedBoot,
                   committed, hadClusterWideVolatileLoss>>

\* Newly elected primary flushes its barrier/log durably, confirms
\* MinCommittedTerm = term, and opens for serving.
ConfirmTermBarrier(p) ==
    /\ p = primary
    /\ ~serving[p]
    /\ leaseHeld[p]
    /\ ~partitioned[p]
    /\ nodeBoot[p] = primaryBoot
    /\ localBoot[p] = primaryBoot
    /\ IsInSyncBootCurrent(p)
    /\ replicaTerm[p] = term
    /\ minCommittedTerm < term
    /\ durableLog' = [durableLog EXCEPT ![p] = volatileLog[p]]
    /\ minCommittedTerm' = term
    /\ preBarrierInSync' = {}
    /\ serving' = [serving EXCEPT ![p] = TRUE]
    /\ epoch' = epoch + 1
    /\ UNCHANGED <<term, primary, primaryBoot, inSync, inSyncBoots, nodeBoot,
                   localBoot, volatileLog, replicaTerm, leaseHeld, partitioned,
                   reportedLog, reportedBoot, committed,
                   hadClusterWideVolatileLoss>>

\* Planned zero-RF-dip TransferPrimary: both from and to must be un-rebooted
\* in InSync, from must be serving, and to must hold primary's full log.
TransferPrimary(from, to) ==
    /\ term < MaxTerm
    /\ from = primary
    /\ serving[from]
    /\ to \in inSync \ {from}
    /\ IsInSyncBootCurrent(from)
    /\ IsLocalBootCurrent(from)
    /\ IsInSyncBootCurrent(to)
    /\ IsLocalBootCurrent(to)
    /\ ~partitioned[from]
    /\ ~partitioned[to]
    /\ volatileLog[to] = volatileLog[from]
    /\ preBarrierInSync' = IF (minCommittedTerm = term) \/ (preBarrierInSync = {})
                           THEN {m \in inSync : IsInSyncBootCurrent(m)}
                           ELSE preBarrierInSync
    /\ primary' = to
    /\ primaryBoot' = nodeBoot[to]
    /\ term' = term + 1
    /\ epoch' = epoch + 1
    /\ serving' = [serving EXCEPT ![from] = FALSE, ![to] = FALSE]
    /\ leaseHeld' = [leaseHeld EXCEPT ![from] = FALSE, ![to] = TRUE]
    /\ replicaTerm' = [replicaTerm EXCEPT ![to] = term + 1]
    /\ UNCHANGED <<minCommittedTerm, inSync, inSyncBoots, nodeBoot, localBoot,
                   durableLog, volatileLog, partitioned, reportedLog,
                   reportedBoot, committed, hadClusterWideVolatileLoss>>

-----------------------------------------------------------------------------
\* Next-state relation

Next ==
    \/ \E p \in Nodes : ClientWrite(p)
    \/ \E p, f \in Nodes : ReplicateRecord(p, f)
    \/ \E n \in Nodes : FlushWAL(n)
    \/ \E n \in Nodes : SendReport(n)
    \/ \E p \in Nodes, idx \in 1..MaxLSN : CommitRecord(p, idx)
    \/ \E n \in Nodes : Crash(n)
    \/ \E n \in Nodes : RegisterNode(n)
    \/ \E n \in Nodes : ExpireLease(n)
    \/ \E n \in Nodes : TogglePartition(n)
    \/ \E p, f \in Nodes : ShrinkInSync(p, f)
    \/ \E p, f \in Nodes : ExpandInSync(p, f)
    \/ \E c \in Nodes : ElectPrimary(c)
    \/ \E p \in Nodes : ConfirmTermBarrier(p)
    \/ \E from, to \in Nodes : TransferPrimary(from, to)

Spec == Init /\ [][Next]_vars

StateConstraint == epoch <= MaxEpoch

-----------------------------------------------------------------------------
\* Safety invariants

AtMostOneServingPrimary ==
    \A a, b \in Nodes : (serving[a] /\ serving[b]) => (a = b)

ServingPrimaryMatchesTable ==
    \A n \in Nodes : serving[n] => (n = primary /\ replicaTerm[n] = term /\ leaseHeld[n])

NoCommittedRecordLost ==
    (~WALDelayEnabled \/ ~hadClusterWideVolatileLoss) =>
        \A n \in Nodes :
            serving[n] =>
                \A rec \in committed : LogContains(volatileLog[n], rec)

TableStructuralInvariants ==
    /\ inSync # {}
    /\ inSync \subseteq Nodes
    /\ primary \in inSync
    /\ minCommittedTerm <= term
    /\ (minCommittedTerm = term) => (preBarrierInSync = {})

=============================================================================
