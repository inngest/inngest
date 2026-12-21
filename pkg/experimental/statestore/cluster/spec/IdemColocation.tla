---------------------------- MODULE IdemColocation ----------------------------
EXTENDS Integers, Sequences, FiniteSets

(*
 * Formal specification of Phase 3.1 Idem + Run Colocation with Unified
 * Slot-to-Partition Routing, Durable External-RunID Outbox Protocol,
 * Independent Tombstone Retention, and Real 7-Step Live Partition Migration
 * (ClusterPartitionMove.tla semantics).
 *
 * Key architectural invariants verified:
 *   1. Unified Single Slot-to-Partition Table:
 *      SlotOwner[slot] -> partID owns BOTH Idem keys (IdemSlot(k)) and Runs
 *      (RunSlot(r)), replacing time-epoch PlacementEpoch for Runs.
 *      Every Run partition p stores BOTH its Run records AND its colocated
 *      Idem entries (plus outbox state and monotonic PartitionSeq), and a
 *      7-step partition migration of p moves all of them atomically.
 *      LookupKey(k) routes strictly via SlotOwner[IdemSlot(k)] without RunID.
 *   2. Generated vs External RunIDs:
 *      - Generated RunID (RunSlot(r) = IdemSlot(k) => P_idem = P_run):
 *        Single-WAL-record atomic ClaimIfAbsent + CreateRun on P_idem,
 *        advancing partSeq by 1. Retry after lost reply returns original owner.
 *      - External RunID (RunSlot(r) /= IdemSlot(k) => P_idem /= P_run):
 *        Authoritative ClaimIfAbsent lands on P_idem with an embedded durable
 *        outbox intent (opID = partSeq of claim on P_idem). Delivery to P_run
 *        uses destination-side monotonic dstRetiredThrough watermark + sparse
 *        outcomes > dstRetiredThrough, explicit retireMsgs channel (SrcSendRetire
 *        + DropRetireMsg + DstApplyRetire), lost replies, out-of-order delivery,
 *        delayed post-retire duplicates, and atomic single-WAL-record owner-CAS
 *        ReleaseClaim + outbox resolution on rejection.
 *      - Competing generated vs external requests for the SAME key k BOTH
 *        claim against P_idem = SlotOwner[IdemSlot(k)], preventing split-brain.
 *   3. Full Idem Lifecycle & Independent Retention:
 *      - ClaimIfAbsent, TombstoneIfOwner (strict owner CAS, never extends exp,
 *        supports genuine expiry shortening Min(cur.exp, origExp) < cur.exp),
 *        atomic owner-CAS ReleaseClaim (on outbox rejection; never erases a
 *        tombstone or another owner's claim), DeleteRun (leaves unexpired Idem
 *        claim/tombstone on P_idem intact), AdvanceClock, WAL-logged SweepExpired.
 *   4. Real 7-Step Live Partition Migration (ClusterPartitionMove.tla):
 *      StartMigration -> InstallSnap at S <= F -> StreamTail (S, F] ->
 *      SendFreezeCmd / DeliverFreezeCmd / CommitFreeze at F / ObserveFreeze ->
 *      InstallFrozenTail / VerifyDestDurable -> PublishOwner (epoch bump) ->
 *      ActivateDest (refuses serving until OwnerActivated) -> AckActivated ->
 *      ReclaimSource, multi-hop G1 -> G2 -> G1 bounce-back reuse, plus primary
 *      GroupFailover with term fencing.
 *)

CONSTANTS
    MaxClaims,
    MaxTombstones,
    MaxDeletes,
    MaxTime,
    MaxMoves,
    MaxEpoch,
    MaxTerm,
    MaxFailovers,
    MaxDroppedMsgs,
    MaxEvents,
    \* Negative control bug switches (all FALSE in clean/liveness configs)
    BugGeneratedExternalSplitBrain,
    BugTombstoneExtendsExpiry,
    BugUncheckedReleaseClaim,
    BugDropTombstoneOnRunDelete,
    BugExternalOutboxPrematureRetire

ASSUME MaxEpoch >= 1 + MaxMoves
ASSUME MaxTime >= 3

Slots == {1, 2}
Partitions == {"P1", "P2"}
Groups == {"G1", "G2"}
Keys == {"K1"}
GenRuns == {"GR1"}
ExtRuns == {"ER1", "ER2"}
RunIDs == GenRuns \cup ExtRuns
ClaimTTL == 2
\* Exps spans below cur.exp (genuine shortening), equal to cur.exp, and above
\* cur.exp (testing Min clamping vs BugTombstoneExtendsExpiry).
Exps == 2..(MaxTime + ClaimTTL + 1)

\* Unified single slot-to-partition table owning BOTH Idem keys and Runs.
SlotOwner == [s \in Slots |-> IF s = 1 THEN "P1" ELSE "P2"]

IdemSlot(k) == 1
IdemPart(k) == SlotOwner[IdemSlot(k)]

RunSlot(r) == IF r \in GenRuns THEN 1 ELSE 2
RunPart(r) == SlotOwner[RunSlot(r)]

\* Upper bound on PartitionSeq per partition (never blocks protocol completion).
MaxSeq == (5 * MaxClaims) + MaxTombstones + MaxDeletes + 4

MigPhases == {
    "idle", "preparing", "snapshotted", "streaming",
    "freezing", "frozen", "dest_ready", "published", "active"
}
FreezeStates == {"none", "appended", "committed"}
Outcomes == {"applied", "rejected"}

EmptyIdem == [present |-> FALSE, owner |-> "None", exp |-> 0, origExp |-> 0, tomb |-> FALSE]

IsIdemEntry(e) ==
    \/ e = EmptyIdem
    \/ /\ e.present = TRUE
       /\ e.owner \in RunIDs
       /\ e.exp \in Exps
       /\ e.origExp \in Exps
       /\ e.tomb \in BOOLEAN

IsRunEntry(re) ==
    /\ re[1] \in RunIDs
    /\ re[2] \in Keys

IsOutboxIntent(o) ==
    /\ o.opID \in 1..MaxSeq
    /\ o.key \in Keys
    /\ o.runID \in ExtRuns
    /\ o.claimTime \in 1..MaxTime
    /\ o.exp \in Exps

IsOutcomePair(pair) ==
    /\ pair[1] \in 1..MaxSeq
    /\ pair[2] \in Outcomes

IsLogRecord(r) ==
    /\ r.op \in {"ClaimAndCreate", "ClaimExternal", "Tombstone", "SweepExpired",
                 "DeleteRun", "OutboxExec", "OutboxResolve", "OutboxRetire"}
    /\ r.seq \in 1..MaxSeq
    /\ r.key \in Keys \cup {"None"}
    /\ r.runID \in RunIDs \cup {"None"}
    /\ r.claimTime \in 0..MaxTime
    /\ r.exp \in 0..(MaxTime + ClaimTTL + 1)
    /\ r.origExp \in 0..(MaxTime + ClaimTTL + 1)
    /\ r.opID \in 0..MaxSeq
    /\ r.outcome \in Outcomes \cup {"none"}
    /\ r.retireW \in 0..MaxSeq
    /\ r.releaseKey \in BOOLEAN
    /\ r.dropTomb \in BOOLEAN
    /\ r.prematureRetire \in BOOLEAN

IsCreatedRun(c) ==
    /\ c.key \in Keys
    /\ c.runID \in RunIDs
    /\ c.claimTime \in 1..MaxTime
    /\ c.exp \in Exps

IsLiveTombstone(t) ==
    /\ t.present \in BOOLEAN
    /\ t.owner \in RunIDs \cup {"None"}
    /\ t.exp \in 0..(MaxTime + ClaimTTL + 1)

-----------------------------------------------------------------------------
(* Helpers *)

Min(a, b) == IF a <= b THEN a ELSE b
Max(a, b) == IF a >= b THEN a ELSE b

MaxSet(S) == CHOOSE x \in S : \A y \in S : x >= y

HasOutcome(pairs, opID) ==
    \E pair \in pairs : pair[1] = opID

GetOutcome(pairs, opID) ==
    (CHOOSE pair \in pairs : pair[1] = opID)[2]

\* Deterministic replay of a single committed PartitionSeq WAL record onto
\* a partition replica's colocated Idem, Run, and Outbox state.
ApplyIdem(idem, rec) ==
    CASE rec.op = "ClaimAndCreate" ->
            [idem EXCEPT ![rec.key] =
                [present |-> TRUE, owner |-> rec.runID,
                 exp |-> rec.exp, origExp |-> rec.exp, tomb |-> FALSE]]
      [] rec.op = "ClaimExternal" ->
            [idem EXCEPT ![rec.key] =
                [present |-> TRUE, owner |-> rec.runID,
                 exp |-> rec.exp, origExp |-> rec.exp, tomb |-> FALSE]]
      [] rec.op = "Tombstone" ->
            [idem EXCEPT ![rec.key] =
                [present |-> TRUE, owner |-> rec.runID,
                 exp |-> rec.exp, origExp |-> rec.origExp, tomb |-> TRUE]]
      [] rec.op = "SweepExpired" ->
            [idem EXCEPT ![rec.key] = EmptyIdem]
      [] rec.op = "OutboxResolve" ->
            IF rec.releaseKey /\ rec.key \in Keys
            THEN [idem EXCEPT ![rec.key] = EmptyIdem]
            ELSE idem
      [] rec.op = "DeleteRun" ->
            IF rec.dropTomb /\ rec.key \in Keys
            THEN [idem EXCEPT ![rec.key] = EmptyIdem]
            ELSE idem
      [] OTHER -> idem

ApplyRuns(runs, rec) ==
    CASE rec.op = "ClaimAndCreate" -> runs \cup {<<rec.runID, rec.key>>}
      [] rec.op = "DeleteRun"      -> runs \ {<<rec.runID, rec.key>>}
      [] rec.op = "OutboxExec"     ->
            IF rec.outcome = "applied" THEN runs \cup {<<rec.runID, rec.key>>} ELSE runs
      [] OTHER -> runs

ApplyOutbox(ob, rec) ==
    CASE rec.op = "ClaimExternal" ->
            ob \cup {[opID |-> rec.seq, key |-> rec.key, runID |-> rec.runID,
                      claimTime |-> rec.claimTime, exp |-> rec.exp]}
      [] rec.op = "OutboxResolve" ->
            { o \in ob : o.opID # rec.opID }
      [] OTHER -> ob

ApplySrcResolvedThrough(srcRes, rec) ==
    IF rec.op = "OutboxResolve" THEN rec.retireW ELSE srcRes

ApplySrcResolvedOps(srcOps, rec) ==
    IF rec.op = "OutboxResolve"
    THEN { id \in (srcOps \cup {rec.opID}) : id > rec.retireW }
    ELSE srcOps

ApplyDstRetiredThrough(dstRet, rec) ==
    CASE rec.op = "OutboxRetire" -> Max(dstRet, rec.retireW)
      [] rec.op = "OutboxExec"   ->
            IF rec.prematureRetire THEN Max(dstRet, rec.opID) ELSE dstRet
      [] OTHER -> dstRet

ApplyDstOutcomes(dstOut, dstRet, rec) ==
    CASE rec.op = "OutboxRetire" ->
            { pair \in dstOut : pair[1] > Max(dstRet, rec.retireW) }
      [] rec.op = "OutboxExec" ->
            IF rec.prematureRetire
            THEN { pair \in dstOut : pair[1] > Max(dstRet, rec.opID) }
            ELSE dstOut \cup {<<rec.opID, rec.outcome>>}
      [] OTHER -> dstOut

-----------------------------------------------------------------------------
(* State Variables *)

VARIABLES
    \* Control plane per-partition ownership state
    cpOwnerGroup,           \* [Partitions -> Groups]
    cpEpoch,                \* [Partitions -> 1..MaxEpoch]
    cpOwnerActivated,       \* [Partitions -> BOOLEAN]

    \* 7-step live partition migration coordinator state
    migPart,                \* {"None"} \cup Partitions
    migSrc,                 \* {"None"} \cup Groups
    migTarget,              \* {"None"} \cup Groups
    migPhase,               \* MigPhases
    movesStarted,           \* 0..MaxMoves
    destSnapInstalled,      \* BOOLEAN (for current migration attempt)
    destDurableSeq,         \* [Partitions -> 0..MaxSeq]
    freezeCmds,             \* SUBSET (Partitions \X Groups \X (1..MaxEpoch))
    activateCmds,           \* SUBSET (Partitions \X Groups \X (1..MaxEpoch))

    \* Per-(partition, group) durable storage & replication state
    partActive,             \* [Partitions -> [Groups -> BOOLEAN]]
    partReclaimed,          \* [Partitions -> [Groups -> BOOLEAN]]
    partEpoch,              \* [Partitions -> [Groups -> 0..MaxEpoch]]
    partAckedEpoch,         \* [Partitions -> [Groups -> 0..MaxEpoch]]
    partTerm,               \* [Partitions -> [Groups -> 1..MaxTerm]]
    partSeq,                \* [Partitions -> [Groups -> 0..MaxSeq]]
    partFreezeState,        \* [Partitions -> [Groups -> FreezeStates]]
    partFrozenAt,           \* [Partitions -> [Groups -> 0..MaxSeq]]
    partFrozenEpoch,        \* [Partitions -> [Groups -> 0..MaxEpoch]]
    partFrozenTerm,         \* [Partitions -> [Groups -> 0..MaxTerm]]

    \* Colocated Idem + Run + Outbox state per (partition, group)
    partIdem,               \* [Partitions -> [Groups -> [Keys -> IdemEntry]]]
    partRuns,               \* [Partitions -> [Groups -> SUBSET (RunIDs \X Keys)]]
    partOutbox,             \* [Partitions -> [Groups -> SUBSET OutboxIntent]]
    partSrcResolvedThrough, \* [Partitions -> [Groups -> 0..MaxSeq]]
    partSrcResolvedOps,     \* [Partitions -> [Groups -> SUBSET (1..MaxSeq)]]
    partDstRetiredThrough,  \* [Partitions -> [Groups -> 0..MaxSeq]]
    partDstOutcomes,        \* [Partitions -> [Groups -> SUBSET OutboxOutcomePair]]

    \* Authoritative committed per-partition WAL log
    partLog,                \* [Partitions -> Seq(LogRecord)]

    \* Asynchronous persistent outbox & retire network channels
    outboxMsgs,             \* SUBSET OutboxIntent (persistent: reorder & delayed dup)
    outboxReplies,          \* SUBSET OutboxOutcomePair
    retireMsgs,             \* SUBSET (1..MaxSeq) (explicit P1 -> P2 retire channel)

    \* Wall clock & bounded workload / fault counters
    now,                    \* 1..MaxTime
    claimsStarted,          \* 0..MaxClaims
    tombstonesDone,         \* 0..MaxTombstones
    deletesDone,            \* 0..MaxDeletes
    failoversSoFar,         \* 0..MaxFailovers
    droppedMsgsSoFar,       \* 0..MaxDroppedMsgs
    usedRuns,               \* SUBSET RunIDs

    \* Ghost oracles
    authClaim,              \* [Keys -> IdemEntry] authoritative Idem entry on P_idem
    liveTombstone,          \* [Keys -> LiveTombstone]
    runEffectiveExp,        \* [RunIDs -> 0..(MaxTime + ClaimTTL + 1)]
    createdRuns,            \* SUBSET CreatedRun
    deletedRuns,            \* SUBSET RunIDs
    allCreatedOutboxOps,    \* SUBSET (1..MaxSeq)
    executedOutboxOutcomes, \* SUBSET OutboxOutcomePair
    resolvedOutboxOps,      \* SUBSET (1..MaxSeq)
    appliedExtRuns,         \* SUBSET ExtRuns
    globalSrcResolvedThrough, \* 0..MaxSeq
    globalDstRetiredThrough,  \* 0..MaxSeq
    badReleaseObserved,     \* BOOLEAN
    duplicateExtApply       \* BOOLEAN

cpVars == <<cpOwnerGroup, cpEpoch, cpOwnerActivated>>
migVars == <<migPart, migSrc, migTarget, migPhase, movesStarted,
             destSnapInstalled, destDurableSeq, freezeCmds, activateCmds>>
partMetaVars == <<partActive, partReclaimed, partEpoch, partAckedEpoch,
                  partTerm, partSeq, partFreezeState, partFrozenAt,
                  partFrozenEpoch, partFrozenTerm>>
partDataVars == <<partIdem, partRuns, partOutbox, partSrcResolvedThrough,
                  partSrcResolvedOps, partDstRetiredThrough, partDstOutcomes, partLog>>
netVars == <<outboxMsgs, outboxReplies, retireMsgs>>
boundVars == <<now, claimsStarted, tombstonesDone, deletesDone,
               failoversSoFar, droppedMsgsSoFar, usedRuns>>
oracleVars == <<authClaim, liveTombstone, runEffectiveExp, createdRuns, deletedRuns,
                allCreatedOutboxOps, executedOutboxOutcomes, resolvedOutboxOps,
                appliedExtRuns, globalSrcResolvedThrough, globalDstRetiredThrough,
                badReleaseObserved, duplicateExtApply>>

vars == <<cpOwnerGroup, cpEpoch, cpOwnerActivated,
          migPart, migSrc, migTarget, migPhase, movesStarted,
          destSnapInstalled, destDurableSeq, freezeCmds, activateCmds,
          partActive, partReclaimed, partEpoch, partAckedEpoch,
          partTerm, partSeq, partFreezeState, partFrozenAt,
          partFrozenEpoch, partFrozenTerm,
          partIdem, partRuns, partOutbox, partSrcResolvedThrough,
          partSrcResolvedOps, partDstRetiredThrough, partDstOutcomes, partLog,
          outboxMsgs, outboxReplies, retireMsgs,
          now, claimsStarted, tombstonesDone, deletesDone,
          failoversSoFar, droppedMsgsSoFar, usedRuns,
          authClaim, liveTombstone, runEffectiveExp, createdRuns, deletedRuns,
          allCreatedOutboxOps, executedOutboxOutcomes, resolvedOutboxOps,
          appliedExtRuns, globalSrcResolvedThrough, globalDstRetiredThrough,
          badReleaseObserved, duplicateExtApply>>

-----------------------------------------------------------------------------
(* Writability, Lookup & Liveness Predicates *)

\* Group g is effectively frozen for partition p if freeze is quorum-committed
\* or appended in the current replication term (stale-term appended freeze is
\* fenced by failover term advance).
PartEffectivelyFrozen(p, g) ==
    \/ partFreezeState[p][g] = "committed"
    \/ (partFreezeState[p][g] = "appended" /\ partFrozenTerm[p][g] = partTerm[p][g])

\* Strictly group-local writability check: must be active, unreclaimed, have
\* observed CP OwnerActivated at its epoch, and not effectively frozen.
PartLocallyWritable(p, g) ==
    /\ partActive[p][g]
    /\ ~partReclaimed[p][g]
    /\ partEpoch[p][g] > 0
    /\ partEpoch[p][g] <= partAckedEpoch[p][g]
    /\ ~PartEffectivelyFrozen(p, g)

PartWritable(p) ==
    /\ cpOwnerActivated[p]
    /\ partEpoch[p][cpOwnerGroup[p]] = cpEpoch[p]
    /\ PartLocallyWritable(p, cpOwnerGroup[p])

BothPartitionsWritable ==
    \A p \in Partitions : PartWritable(p)

\* LookupKey(k) routes strictly via the unified SlotOwner table without knowing RunID.
LookupKey(k) ==
    LET p == SlotOwner[IdemSlot(k)]
        g == cpOwnerGroup[p]
        e == partIdem[p][g][k]
    IN IF e.present /\ now < e.exp THEN e.owner ELSE "None"

AllExternalIntentsRetired ==
    /\ allCreatedOutboxOps = resolvedOutboxOps
    /\ \A opID \in allCreatedOutboxOps :
         /\ HasOutcome(executedOutboxOutcomes, opID)
         /\ opID <= partDstRetiredThrough["P2"][cpOwnerGroup["P2"]]

\* Combined count of voluntary client-initiated and fault-injection triggers
\* (never bounds protocol completion, outbox delivery/retire, sweeps, or migration steps).
EventsUsed ==
    claimsStarted + tombstonesDone + deletesDone + movesStarted + failoversSoFar + droppedMsgsSoFar

-----------------------------------------------------------------------------
(* Type Invariant & Initial State *)

TypeOK ==
    /\ cpOwnerGroup \in [Partitions -> Groups]
    /\ cpEpoch \in [Partitions -> 1..MaxEpoch]
    /\ cpOwnerActivated \in [Partitions -> BOOLEAN]
    /\ migPart \in {"None"} \cup Partitions
    /\ migSrc \in {"None"} \cup Groups
    /\ migTarget \in {"None"} \cup Groups
    /\ migPhase \in MigPhases
    /\ movesStarted \in 0..MaxMoves
    /\ destSnapInstalled \in BOOLEAN
    /\ destDurableSeq \in [Partitions -> 0..MaxSeq]
    /\ freezeCmds \subseteq (Partitions \X Groups \X (1..MaxEpoch))
    /\ activateCmds \subseteq (Partitions \X Groups \X (1..MaxEpoch))
    /\ partActive \in [Partitions -> [Groups -> BOOLEAN]]
    /\ partReclaimed \in [Partitions -> [Groups -> BOOLEAN]]
    /\ partEpoch \in [Partitions -> [Groups -> 0..MaxEpoch]]
    /\ partAckedEpoch \in [Partitions -> [Groups -> 0..MaxEpoch]]
    /\ partTerm \in [Partitions -> [Groups -> 1..MaxTerm]]
    /\ partSeq \in [Partitions -> [Groups -> 0..MaxSeq]]
    /\ partFreezeState \in [Partitions -> [Groups -> FreezeStates]]
    /\ partFrozenAt \in [Partitions -> [Groups -> 0..MaxSeq]]
    /\ partFrozenEpoch \in [Partitions -> [Groups -> 0..MaxEpoch]]
    /\ partFrozenTerm \in [Partitions -> [Groups -> 0..MaxTerm]]
    /\ \A p \in Partitions, g \in Groups, k \in Keys : IsIdemEntry(partIdem[p][g][k])
    /\ \A p \in Partitions, g \in Groups : \A re \in partRuns[p][g] : IsRunEntry(re)
    /\ \A p \in Partitions, g \in Groups : \A o \in partOutbox[p][g] : IsOutboxIntent(o)
    /\ partSrcResolvedThrough \in [Partitions -> [Groups -> 0..MaxSeq]]
    /\ \A p \in Partitions, g \in Groups : partSrcResolvedOps[p][g] \subseteq 1..MaxSeq
    /\ partDstRetiredThrough \in [Partitions -> [Groups -> 0..MaxSeq]]
    /\ \A p \in Partitions, g \in Groups : \A pair \in partDstOutcomes[p][g] : IsOutcomePair(pair)
    /\ \A p \in Partitions, g \in Groups :
         \A a, b \in partDstOutcomes[p][g] : a[1] = b[1] => a[2] = b[2]
    /\ \A p \in Partitions :
         /\ Len(partLog[p]) <= MaxSeq
         /\ \A i \in 1..Len(partLog[p]) : IsLogRecord(partLog[p][i])
    /\ \A o \in outboxMsgs : IsOutboxIntent(o)
    /\ \A pair \in outboxReplies : IsOutcomePair(pair)
    /\ retireMsgs \subseteq 1..MaxSeq
    /\ now \in 1..MaxTime
    /\ claimsStarted \in 0..MaxClaims
    /\ tombstonesDone \in 0..MaxTombstones
    /\ deletesDone \in 0..MaxDeletes
    /\ failoversSoFar \in 0..MaxFailovers
    /\ droppedMsgsSoFar \in 0..MaxDroppedMsgs
    /\ usedRuns \subseteq RunIDs
    /\ \A k \in Keys : IsIdemEntry(authClaim[k])
    /\ \A k \in Keys : IsLiveTombstone(liveTombstone[k])
    /\ runEffectiveExp \in [RunIDs -> 0..(MaxTime + ClaimTTL + 1)]
    /\ \A c \in createdRuns : IsCreatedRun(c)
    /\ deletedRuns \subseteq RunIDs
    /\ allCreatedOutboxOps \subseteq 1..MaxSeq
    /\ \A pair \in executedOutboxOutcomes : IsOutcomePair(pair)
    /\ \A a, b \in executedOutboxOutcomes : a[1] = b[1] => a[2] = b[2]
    /\ resolvedOutboxOps \subseteq 1..MaxSeq
    /\ appliedExtRuns \subseteq ExtRuns
    /\ globalSrcResolvedThrough \in 0..MaxSeq
    /\ globalDstRetiredThrough \in 0..MaxSeq
    /\ badReleaseObserved \in BOOLEAN
    /\ duplicateExtApply \in BOOLEAN

InitOwner(p) == IF p = "P1" THEN "G1" ELSE "G2"

Init ==
    /\ cpOwnerGroup = [p \in Partitions |-> InitOwner(p)]
    /\ cpEpoch = [p \in Partitions |-> 1]
    /\ cpOwnerActivated = [p \in Partitions |-> TRUE]
    /\ migPart = "None"
    /\ migSrc = "None"
    /\ migTarget = "None"
    /\ migPhase = "idle"
    /\ movesStarted = 0
    /\ destSnapInstalled = FALSE
    /\ destDurableSeq = [p \in Partitions |-> 0]
    /\ freezeCmds = {}
    /\ activateCmds = {}
    /\ partActive = [p \in Partitions |-> [g \in Groups |-> g = InitOwner(p)]]
    /\ partReclaimed = [p \in Partitions |-> [g \in Groups |-> FALSE]]
    /\ partEpoch = [p \in Partitions |-> [g \in Groups |-> IF g = InitOwner(p) THEN 1 ELSE 0]]
    /\ partAckedEpoch = [p \in Partitions |-> [g \in Groups |-> IF g = InitOwner(p) THEN 1 ELSE 0]]
    /\ partTerm = [p \in Partitions |-> [g \in Groups |-> 1]]
    /\ partSeq = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partFreezeState = [p \in Partitions |-> [g \in Groups |-> "none"]]
    /\ partFrozenAt = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partFrozenEpoch = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partFrozenTerm = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partIdem = [p \in Partitions |-> [g \in Groups |-> [k \in Keys |-> EmptyIdem]]]
    /\ partRuns = [p \in Partitions |-> [g \in Groups |-> {}]]
    /\ partOutbox = [p \in Partitions |-> [g \in Groups |-> {}]]
    /\ partSrcResolvedThrough = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partSrcResolvedOps = [p \in Partitions |-> [g \in Groups |-> {}]]
    /\ partDstRetiredThrough = [p \in Partitions |-> [g \in Groups |-> 0]]
    /\ partDstOutcomes = [p \in Partitions |-> [g \in Groups |-> {}]]
    /\ partLog = [p \in Partitions |-> <<>>]
    /\ outboxMsgs = {}
    /\ outboxReplies = {}
    /\ retireMsgs = {}
    /\ now = 1
    /\ claimsStarted = 0
    /\ tombstonesDone = 0
    /\ deletesDone = 0
    /\ failoversSoFar = 0
    /\ droppedMsgsSoFar = 0
    /\ usedRuns = {}
    /\ authClaim = [k \in Keys |-> EmptyIdem]
    /\ liveTombstone = [k \in Keys |-> [present |-> FALSE, owner |-> "None", exp |-> 0]]
    /\ runEffectiveExp = [r \in RunIDs |-> 0]
    /\ createdRuns = {}
    /\ deletedRuns = {}
    /\ allCreatedOutboxOps = {}
    /\ executedOutboxOutcomes = {}
    /\ resolvedOutboxOps = {}
    /\ appliedExtRuns = {}
    /\ globalSrcResolvedThrough = 0
    /\ globalDstRetiredThrough = 0
    /\ badReleaseObserved = FALSE
    /\ duplicateExtApply = FALSE

-----------------------------------------------------------------------------
(* Part 1: Generated RunID Colocated Claim + CreateRun (Single WAL Record) *)

\* Generated RunID (RunSlot(r) = IdemSlot(k) => P_idem = P_run = "P1"):
\* Single-WAL-record atomic ClaimIfAbsent + CreateRun on P_idem, advancing
\* partSeq by 1. Succeeds only if key k is absent or expired (now >= exp).
ClaimGenerated(k, r) ==
    /\ k \in Keys
    /\ r \in GenRuns
    /\ r \notin usedRuns
    /\ claimsStarted < MaxClaims
    /\ EventsUsed < MaxEvents
    /\ LET p == IdemPart(k)
           g == cpOwnerGroup[p]
           cur == partIdem[p][g][k]
       IN /\ RunPart(r) = p
          /\ PartLocallyWritable(p, g)
          /\ (~cur.present \/ now >= cur.exp)
          /\ LET nextSeq == partSeq[p][g] + 1
                 exp == now + ClaimTTL
                 rec == [op |-> "ClaimAndCreate", seq |-> nextSeq,
                         key |-> k, runID |-> r,
                         claimTime |-> now, exp |-> exp, origExp |-> exp,
                         opID |-> 0, outcome |-> "none", retireW |-> 0,
                         releaseKey |-> FALSE, dropTomb |-> FALSE,
                         prematureRetire |-> FALSE]
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                /\ partRuns' = [partRuns EXCEPT ![p][g] = ApplyRuns(@, rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                /\ claimsStarted' = claimsStarted + 1
                /\ usedRuns' = usedRuns \cup {r}
                /\ authClaim' = [authClaim EXCEPT ![k] =
                        [present |-> TRUE, owner |-> r, exp |-> exp,
                         origExp |-> exp, tomb |-> FALSE]]
                /\ runEffectiveExp' = [runEffectiveExp EXCEPT ![r] = exp]
                /\ createdRuns' = createdRuns \cup
                        {[key |-> k, runID |-> r, claimTime |-> now, exp |-> exp]}
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   partDstRetiredThrough, partDstOutcomes, netVars,
                   now, tombstonesDone, deletesDone, failoversSoFar, droppedMsgsSoFar,
                   liveTombstone, deletedRuns, allCreatedOutboxOps,
                   executedOutboxOutcomes, resolvedOutboxOps, appliedExtRuns,
                   globalSrcResolvedThrough, globalDstRetiredThrough,
                   badReleaseObserved, duplicateExtApply>>

\* Client retry after lost reply on P_idem: observes existing active claim on
\* P_idem and returns cur.owner idempotently with zero duplicate run creation
\* and zero partSeq mutation.
RetryClaimAfterLostReply(k) ==
    /\ k \in Keys
    /\ LET p == IdemPart(k)
           g == cpOwnerGroup[p]
           cur == partIdem[p][g][k]
       IN /\ PartLocallyWritable(p, g)
          /\ cur.present
          /\ now < cur.exp
          /\ ~cur.tomb
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Part 2: External RunID Authoritative Claim + Durable Outbox Protocol *)

\* External RunID (RunSlot(r) /= IdemSlot(k) => P_idem = "P1", P_run = "P2"):
\* - Clean protocol: authoritative ClaimIfAbsent lands on P_idem with embedded
\*   durable outbox intent (opID = partSeq of the claim on P_idem).
\* - BugGeneratedExternalSplitBrain: mistakenly routes external RunID claim
\*   locally to P_run instead of P_idem, causing split-brain with generated runs!
ClaimExternal(k, r) ==
    /\ k \in Keys
    /\ r \in ExtRuns
    /\ r \notin usedRuns
    /\ (r # "ER2" \/ "ER1" \in usedRuns)
    /\ claimsStarted < MaxClaims
    /\ EventsUsed < MaxEvents
    /\ IF BugGeneratedExternalSplitBrain
       THEN \* Buggy path: claims + creates locally on P_run instead of P_idem!
            LET p == RunPart(r)
                g == cpOwnerGroup[p]
                cur == partIdem[p][g][k]
            IN /\ PartLocallyWritable(p, g)
               /\ (~cur.present \/ now >= cur.exp)
               /\ LET nextSeq == partSeq[p][g] + 1
                      exp == now + ClaimTTL
                      rec == [op |-> "ClaimAndCreate", seq |-> nextSeq,
                              key |-> k, runID |-> r,
                              claimTime |-> now, exp |-> exp, origExp |-> exp,
                              opID |-> 0, outcome |-> "none", retireW |-> 0,
                              releaseKey |-> FALSE, dropTomb |-> FALSE,
                              prematureRetire |-> FALSE]
                  IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                     /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                     /\ partRuns' = [partRuns EXCEPT ![p][g] = ApplyRuns(@, rec)]
                     /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                     /\ claimsStarted' = claimsStarted + 1
                     /\ usedRuns' = usedRuns \cup {r}
                     /\ runEffectiveExp' = [runEffectiveExp EXCEPT ![r] = exp]
                     /\ createdRuns' = createdRuns \cup
                            {[key |-> k, runID |-> r, claimTime |-> now, exp |-> exp]}
                     /\ UNCHANGED <<partOutbox, authClaim, allCreatedOutboxOps>>
       ELSE \* Clean path: authoritative claim + durable outbox intent on P_idem!
            LET p == IdemPart(k)
                g == cpOwnerGroup[p]
                cur == partIdem[p][g][k]
            IN /\ PartLocallyWritable(p, g)
               /\ (~cur.present \/ now >= cur.exp)
               /\ LET nextSeq == partSeq[p][g] + 1
                      exp == now + ClaimTTL
                      rec == [op |-> "ClaimExternal", seq |-> nextSeq,
                              key |-> k, runID |-> r,
                              claimTime |-> now, exp |-> exp, origExp |-> exp,
                              opID |-> nextSeq, outcome |-> "none", retireW |-> 0,
                              releaseKey |-> FALSE, dropTomb |-> FALSE,
                              prematureRetire |-> FALSE]
                  IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                     /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                     /\ partOutbox' = [partOutbox EXCEPT ![p][g] = ApplyOutbox(@, rec)]
                     /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                     /\ claimsStarted' = claimsStarted + 1
                     /\ usedRuns' = usedRuns \cup {r}
                     /\ authClaim' = [authClaim EXCEPT ![k] =
                            [present |-> TRUE, owner |-> r, exp |-> exp,
                             origExp |-> exp, tomb |-> FALSE]]
                     /\ runEffectiveExp' = [runEffectiveExp EXCEPT ![r] = exp]
                     /\ allCreatedOutboxOps' = allCreatedOutboxOps \cup {nextSeq}
                     /\ UNCHANGED <<partRuns, createdRuns>>
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partSrcResolvedThrough, partSrcResolvedOps,
                   partDstRetiredThrough, partDstOutcomes, netVars,
                   now, tombstonesDone, deletesDone, failoversSoFar, droppedMsgsSoFar,
                   liveTombstone, deletedRuns, executedOutboxOutcomes, resolvedOutboxOps,
                   appliedExtRuns, globalSrcResolvedThrough, globalDstRetiredThrough,
                   badReleaseObserved, duplicateExtApply>>

\* Outbox worker on P_idem sends a durable pending intent onto persistent network.
SendOutboxMsg(o) ==
    /\ LET p == "P1"
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ o \in partOutbox[p][g]
          /\ o \notin outboxMsgs
          /\ outboxMsgs' = outboxMsgs \cup {o}
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars,
                   outboxReplies, retireMsgs, boundVars, oracleVars>>

\* Destination P_run executes an external CreateRun outbox intent (may arrive
\* out of order relative to other opIDs!).
\* - Clean: applies at most once (guarded by dstRetiredThrough + sparse dstOutcomes),
\*   persists durable outcome in sparse dstOutcomes > dstRetiredThrough, emits reply.
\* - BugExternalOutboxPrematureRetire: prematurely advances dstRetiredThrough to
\*   o.opID before P_idem durably resolves it!
DeliverOutboxCreate(o, outcome) ==
    /\ o \in outboxMsgs
    /\ outcome \in Outcomes
    /\ LET p == RunPart(o.runID)
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ o.opID > partDstRetiredThrough[p][g]
          /\ ~HasOutcome(partDstOutcomes[p][g], o.opID)
          /\ LET nextSeq == partSeq[p][g] + 1
                 rec == [op |-> "OutboxExec", seq |-> nextSeq,
                         key |-> o.key, runID |-> o.runID,
                         claimTime |-> o.claimTime, exp |-> o.exp, origExp |-> o.exp,
                         opID |-> o.opID, outcome |-> outcome, retireW |-> 0,
                         releaseKey |-> FALSE, dropTomb |-> FALSE,
                         prematureRetire |-> BugExternalOutboxPrematureRetire]
                 newRet == ApplyDstRetiredThrough(partDstRetiredThrough[p][g], rec)
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partRuns' = [partRuns EXCEPT ![p][g] = ApplyRuns(@, rec)]
                /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][g] = newRet]
                /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][g] =
                        ApplyDstOutcomes(@, partDstRetiredThrough[p][g], rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                /\ outboxReplies' = outboxReplies \cup {<<o.opID, outcome>>}
                /\ duplicateExtApply' = (duplicateExtApply \/ HasOutcome(executedOutboxOutcomes, o.opID))
                /\ executedOutboxOutcomes' = executedOutboxOutcomes \cup {<<o.opID, outcome>>}
                /\ createdRuns' = IF outcome = "applied"
                                  THEN createdRuns \cup
                                       {[key |-> o.key, runID |-> o.runID,
                                         claimTime |-> o.claimTime, exp |-> o.exp]}
                                  ELSE createdRuns
                /\ appliedExtRuns' = IF outcome = "applied"
                                     THEN appliedExtRuns \cup {o.runID}
                                     ELSE appliedExtRuns
                /\ globalDstRetiredThrough' = Max(globalDstRetiredThrough, newRet)
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partIdem, partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   outboxMsgs, retireMsgs, boundVars,
                   authClaim, liveTombstone, runEffectiveExp, deletedRuns,
                   allCreatedOutboxOps, resolvedOutboxOps, globalSrcResolvedThrough,
                   badReleaseObserved>>

\* Drop an in-flight outbox reply (bounded, strictly before P_run retires it —
\* allows drops both before AND after P_idem resolves, without bloating post-retire
\* states where a dropped reply has no effect).
DropOutboxReply(pair) ==
    /\ droppedMsgsSoFar < MaxDroppedMsgs
    /\ EventsUsed < MaxEvents
    /\ pair \in outboxReplies
    /\ pair[1] > partDstRetiredThrough["P2"][cpOwnerGroup["P2"]]
    /\ outboxReplies' = outboxReplies \ {pair}
    /\ droppedMsgsSoFar' = droppedMsgsSoFar + 1
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars,
                   outboxMsgs, retireMsgs,
                   now, claimsStarted, tombstonesDone, deletesDone,
                   failoversSoFar, usedRuns, oracleVars>>

\* Retry delivery of an already-executed outbox message on P_run:
\* Strictly P_run-local (never peeks at P_idem's resolvedOutboxOps!).
\* If opID > dstRetiredThrough hits sparse dstOutcomes and reply is not currently
\* in flight, re-emits the cached outcome without re-creating the run!
RetryLostOutboxReply(o) ==
    /\ o \in outboxMsgs
    /\ LET p == RunPart(o.runID)
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ o.opID > partDstRetiredThrough[p][g]
          /\ HasOutcome(partDstOutcomes[p][g], o.opID)
          /\ LET cached == GetOutcome(partDstOutcomes[p][g], o.opID)
             IN /\ <<o.opID, cached>> \notin outboxReplies
                /\ outboxReplies' = outboxReplies \cup {<<o.opID, cached>>}
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars,
                   outboxMsgs, retireMsgs, boundVars, oracleVars>>

\* Delayed post-retire duplicate arriving at P_run after opID <= dstRetiredThrough:
\* rejected cleanly by monotonic watermark check without re-creating the run!
DropPostRetireDuplicate(o) ==
    /\ o \in outboxMsgs
    /\ LET p == RunPart(o.runID)
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ o.opID <= partDstRetiredThrough[p][g]
    /\ UNCHANGED vars

\* Source P_idem durably resolves an outbox intent upon receiving its reply,
\* advancing partSrcResolvedThrough monotonically across contiguous resolved ops
\* (supporting out-of-order resolution!).
\*
\* Because partIdem and partOutbox are colocated on P_idem, a "rejected" reply
\* performs owner-CAS ReleaseClaim AND outbox intent resolution in ONE atomic
\* WAL record on P_idem (zero unreplicated compensation queue!):
\*   - Clean: releases cur ONLY if (cur.present /\ now < cur.exp /\ ~cur.tomb
\*     /\ cur.owner = o.runID); if key was already tombstoned or expired &
\*     re-claimed by another owner, owner-CAS leaves partIdem untouched and
\*     cleanly resolves the outbox intent!
\*   - BugUncheckedReleaseClaim: drops (~cur.tomb /\ cur.owner = o.runID) inside
\*     this exact compensation handler, erasing a tombstone or another owner's
\*     claim and setting badReleaseObserved' = TRUE!
ResolveOutboxReply(o, outcome) ==
    /\ <<o.opID, outcome>> \in outboxReplies
    /\ LET p == "P1"
           g == cpOwnerGroup[p]
           cur == partIdem[p][g][o.key]
       IN /\ PartLocallyWritable(p, g)
          /\ o \in partOutbox[p][g]
          /\ LET remPending == { x.opID : x \in partOutbox[p][g] \ {o} }
                 candResolved == partSrcResolvedOps[p][g] \cup {o.opID}
                 eligible == { id \in candResolved : \A pid \in remPending : id < pid }
                 newW == IF eligible = {} THEN partSrcResolvedThrough[p][g] ELSE MaxSet(eligible)
                 ownerMatches == cur.present /\ now < cur.exp /\ ~cur.tomb /\ cur.owner = o.runID
                 bugBadRelease == BugUncheckedReleaseClaim /\ cur.present /\ now < cur.exp
                                  /\ (cur.tomb \/ cur.owner # o.runID)
                 doRelease == (outcome = "rejected") /\ (ownerMatches \/ bugBadRelease)
                 nextSeq == partSeq[p][g] + 1
                 rec == [op |-> "OutboxResolve", seq |-> nextSeq,
                         key |-> o.key, runID |-> o.runID,
                         claimTime |-> o.claimTime, exp |-> o.exp, origExp |-> o.exp,
                         opID |-> o.opID, outcome |-> outcome, retireW |-> newW,
                         releaseKey |-> doRelease, dropTomb |-> FALSE,
                         prematureRetire |-> FALSE]
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                /\ partOutbox' = [partOutbox EXCEPT ![p][g] = ApplyOutbox(@, rec)]
                /\ partSrcResolvedThrough' = [partSrcResolvedThrough EXCEPT ![p][g] =
                        ApplySrcResolvedThrough(@, rec)]
                /\ partSrcResolvedOps' = [partSrcResolvedOps EXCEPT ![p][g] =
                        ApplySrcResolvedOps(@, rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                /\ resolvedOutboxOps' = resolvedOutboxOps \cup {o.opID}
                /\ globalSrcResolvedThrough' = Max(globalSrcResolvedThrough, newW)
                /\ authClaim' = IF outcome = "rejected" /\ ownerMatches
                                THEN [authClaim EXCEPT ![o.key] = EmptyIdem]
                                ELSE authClaim
                /\ badReleaseObserved' = (badReleaseObserved \/ (outcome = "rejected" /\ bugBadRelease))
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partRuns, partDstRetiredThrough, partDstOutcomes,
                   netVars, boundVars,
                   liveTombstone, runEffectiveExp, createdRuns, deletedRuns,
                   allCreatedOutboxOps, executedOutboxOutcomes, appliedExtRuns,
                   globalDstRetiredThrough, duplicateExtApply>>

\* Source P_idem explicitly advertises its durable partSrcResolvedThrough
\* watermark onto the asynchronous retireMsgs channel (zero telepathy!).
SrcSendRetire ==
    /\ LET p == "P1"
           g == cpOwnerGroup[p]
           w == partSrcResolvedThrough[p][g]
       IN /\ PartLocallyWritable(p, g)
          /\ w > 0
          /\ w \notin retireMsgs
          /\ retireMsgs' = retireMsgs \cup {w}
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars,
                   outboxMsgs, outboxReplies, boundVars, oracleVars>>

\* Network may drop an unapplied in-flight retire watermark message (bounded so
\* liveness recovers cleanly via SrcSendRetire resend without post-retire bloat).
DropRetireMsg(w) ==
    /\ droppedMsgsSoFar < MaxDroppedMsgs
    /\ EventsUsed < MaxEvents
    /\ w \in retireMsgs
    /\ w > partDstRetiredThrough["P2"][cpOwnerGroup["P2"]]
    /\ retireMsgs' = retireMsgs \ {w}
    /\ droppedMsgsSoFar' = droppedMsgsSoFar + 1
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars,
                   outboxMsgs, outboxReplies,
                   now, claimsStarted, tombstonesDone, deletesDone,
                   failoversSoFar, usedRuns, oracleVars>>

\* Destination P_run consumes an explicit retire watermark w \in retireMsgs,
\* monotonically advancing dstRetiredThrough and pruning sparse outcomes <= w.
DstApplyRetire(w) ==
    /\ w \in retireMsgs
    /\ LET p == "P2"
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ w > partDstRetiredThrough[p][g]
          /\ LET nextSeq == partSeq[p][g] + 1
                 rec == [op |-> "OutboxRetire", seq |-> nextSeq,
                         key |-> "None", runID |-> "None",
                         claimTime |-> 0, exp |-> 0, origExp |-> 0,
                         opID |-> 0, outcome |-> "none", retireW |-> w,
                         releaseKey |-> FALSE, dropTomb |-> FALSE,
                         prematureRetire |-> FALSE]
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][g] =
                        ApplyDstRetiredThrough(@, rec)]
                /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][g] =
                        ApplyDstOutcomes(@, partDstRetiredThrough[p][g], rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                /\ globalDstRetiredThrough' = Max(globalDstRetiredThrough, w)
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partIdem, partRuns, partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   netVars, boundVars,
                   authClaim, liveTombstone, runEffectiveExp, createdRuns, deletedRuns,
                   allCreatedOutboxOps, executedOutboxOutcomes, resolvedOutboxOps,
                   appliedExtRuns, globalSrcResolvedThrough,
                   badReleaseObserved, duplicateExtApply>>

-----------------------------------------------------------------------------
(* Part 3: Idem Lifecycle (Tombstone, DeleteRun, Clock, WAL-Logged Sweep) *)

\* TombstoneIfOwner(k, r, origExp):
\* Strict owner CAS (cur.owner = r), never extends expiry (Min(cur.exp, origExp)).
\* With ClaimTTL = 2, origExp can be < cur.exp (genuine expiry shortening),
\* = cur.exp, or > cur.exp (clamped to cur.exp when clean; extends past origExp
\* under BugTombstoneExtendsExpiry!).
TombstoneIfOwner(k, r, origExp) ==
    /\ k \in Keys
    /\ r \in RunIDs
    /\ origExp \in Exps
    /\ tombstonesDone < MaxTombstones
    /\ EventsUsed < MaxEvents
    /\ LET p == IdemPart(k)
           g == cpOwnerGroup[p]
           cur == partIdem[p][g][k]
       IN /\ PartLocallyWritable(p, g)
          /\ cur.present
          /\ now < cur.exp
          /\ cur.owner = r
          /\ LET targetExp == IF BugTombstoneExtendsExpiry
                              THEN Max(cur.exp, origExp)
                              ELSE Min(cur.exp, origExp)
             IN /\ targetExp > now
                /\ ~(cur.tomb /\ cur.exp <= targetExp /\ ~BugTombstoneExtendsExpiry)
                /\ (~BugTombstoneExtendsExpiry \/ targetExp > cur.origExp)
                /\ LET nextSeq == partSeq[p][g] + 1
                       rec == [op |-> "Tombstone", seq |-> nextSeq,
                               key |-> k, runID |-> r,
                               claimTime |-> now, exp |-> targetExp, origExp |-> cur.origExp,
                               opID |-> 0, outcome |-> "none", retireW |-> 0,
                               releaseKey |-> FALSE, dropTomb |-> FALSE,
                               prematureRetire |-> FALSE]
                   IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                      /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                      /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                      /\ tombstonesDone' = tombstonesDone + 1
                      /\ authClaim' = [authClaim EXCEPT ![k] =
                              [@ EXCEPT !.tomb = TRUE, !.exp = targetExp]]
                      /\ liveTombstone' = [liveTombstone EXCEPT ![k] =
                              [present |-> TRUE, owner |-> r, exp |-> targetExp]]
                      /\ runEffectiveExp' = [runEffectiveExp EXCEPT ![r] =
                              Min(@, targetExp)]
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partRuns, partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   partDstRetiredThrough, partDstOutcomes, netVars,
                   now, claimsStarted, deletesDone, failoversSoFar, droppedMsgsSoFar, usedRuns,
                   createdRuns, deletedRuns, allCreatedOutboxOps,
                   executedOutboxOutcomes, resolvedOutboxOps, appliedExtRuns,
                   globalSrcResolvedThrough, globalDstRetiredThrough,
                   badReleaseObserved, duplicateExtApply>>

\* DeleteRun(r, k):
\* Deletes Run record <<r, k>> on P_run = SlotOwner[RunSlot(r)], matching the
\* run's actual associated key k (multi-key safe, no CHOOSE), while leaving Idem
\* claim and tombstone expiry on P_idem completely intact.
\* BugDropTombstoneOnRunDelete mistakenly clears an unexpired tombstone on P_idem!
DeleteRun(r, k) ==
    /\ r \in RunIDs
    /\ k \in Keys
    /\ deletesDone < MaxDeletes
    /\ EventsUsed < MaxEvents
    /\ LET p == RunPart(r)
           g == cpOwnerGroup[p]
       IN /\ PartLocallyWritable(p, g)
          /\ <<r, k>> \in partRuns[p][g]
          /\ LET cur == partIdem[p][g][k]
                 doDrop == BugDropTombstoneOnRunDelete /\ p = IdemPart(k)
                           /\ cur.present /\ cur.owner = r /\ cur.tomb /\ now < cur.exp
                 nextSeq == partSeq[p][g] + 1
                 rec == [op |-> "DeleteRun", seq |-> nextSeq,
                         key |-> k, runID |-> r,
                         claimTime |-> now, exp |-> 0, origExp |-> 0,
                         opID |-> 0, outcome |-> "none", retireW |-> 0,
                         releaseKey |-> FALSE, dropTomb |-> doDrop,
                         prematureRetire |-> FALSE]
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partRuns' = [partRuns EXCEPT ![p][g] = ApplyRuns(@, rec)]
                /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
                /\ deletesDone' = deletesDone + 1
                /\ deletedRuns' = deletedRuns \cup {r}
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   partDstRetiredThrough, partDstOutcomes, netVars,
                   now, claimsStarted, tombstonesDone, failoversSoFar, droppedMsgsSoFar, usedRuns,
                   authClaim, liveTombstone, runEffectiveExp, createdRuns,
                   allCreatedOutboxOps, executedOutboxOutcomes, resolvedOutboxOps,
                   appliedExtRuns, globalSrcResolvedThrough, globalDstRetiredThrough,
                   badReleaseObserved, duplicateExtApply>>

\* Advance wall clock directly to the next active expiry boundary (now + 1
\* for shortened tombstones, or now + 2 for full ClaimTTL entries) without
\* mirroring redundant intermediate ticks where nothing expires.
HasEntryAtExp(t) ==
    \E p \in Partitions, k \in Keys :
        LET e == partIdem[p][cpOwnerGroup[p]][k]
        IN e.present /\ e.exp = t

AdvanceClock ==
    /\ claimsStarted > 0
    /\ \/ /\ now + 1 <= MaxTime
          /\ HasEntryAtExp(now + 1)
          /\ now' = now + 1
       \/ /\ now + 2 <= MaxTime
          /\ ~HasEntryAtExp(now + 1)
          /\ HasEntryAtExp(now + 2)
          /\ now' = now + 2
    /\ UNCHANGED <<cpVars, migVars, partMetaVars, partDataVars, netVars,
                   claimsStarted, tombstonesDone, deletesDone,
                   failoversSoFar, droppedMsgsSoFar, usedRuns, oracleVars>>

\* WAL-logged sweep of an expired Idem entry strictly when now >= exp:
\* advances partSeq and appends to partLog so StreamTail replays sweeps
\* deterministically onto migTarget with zero state divergence!
SweepExpired(p, k) ==
    /\ p \in Partitions
    /\ k \in Keys
    /\ LET g == cpOwnerGroup[p]
           cur == partIdem[p][g][k]
       IN /\ PartLocallyWritable(p, g)
          /\ cur.present
          /\ now >= cur.exp
          /\ LET nextSeq == partSeq[p][g] + 1
                 rec == [op |-> "SweepExpired", seq |-> nextSeq,
                         key |-> k, runID |-> "None",
                         claimTime |-> now, exp |-> 0, origExp |-> 0,
                         opID |-> 0, outcome |-> "none", retireW |-> 0,
                         releaseKey |-> FALSE, dropTomb |-> FALSE,
                         prematureRetire |-> FALSE]
             IN /\ partSeq' = [partSeq EXCEPT ![p][g] = nextSeq]
                /\ partIdem' = [partIdem EXCEPT ![p][g] = ApplyIdem(@, rec)]
                /\ partLog' = [partLog EXCEPT ![p] = Append(@, rec)]
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partRuns, partOutbox, partSrcResolvedThrough, partSrcResolvedOps,
                   partDstRetiredThrough, partDstOutcomes,
                   netVars, boundVars, oracleVars>>

-----------------------------------------------------------------------------
(* Part 4: Real 7-Step Live Partition Migration (ClusterPartitionMove.tla) *)

\* Step 1a — StartMigration(p, t):
\* Initiate live migration of partition p (either P1 or P2) from its current
\* owner group to target group t (supports multi-hop G1 -> G2 -> G1 reuse!).
StartMigration(p, t) ==
    /\ migPhase = "idle"
    /\ claimsStarted > 0
    /\ movesStarted < MaxMoves
    /\ EventsUsed < MaxEvents
    /\ p \in Partitions
    /\ cpEpoch[p] < MaxEpoch
    /\ PartWritable(p)
    /\ t \in Groups \ {cpOwnerGroup[p]}
    /\ migPart' = p
    /\ migSrc' = cpOwnerGroup[p]
    /\ migTarget' = t
    /\ migPhase' = "preparing"
    /\ movesStarted' = movesStarted + 1
    /\ destSnapInstalled' = FALSE
    /\ destDurableSeq' = [destDurableSeq EXCEPT ![p] = 0]
    /\ UNCHANGED <<cpVars, freezeCmds, activateCmds, partMetaVars, partDataVars,
                   netVars, boundVars, oracleVars>>

\* Step 1b — InstallSnap at S <= F:
\* Atomically copies Idem + Run + Outbox + Watermark state of partition migPart
\* at committed PartitionSeq S onto migTarget.
InstallSnap ==
    /\ migPhase = "preparing"
    /\ migPart \in Partitions
    /\ LET p == migPart
           s == migSrc
           t == migTarget
       IN /\ cpOwnerGroup[p] = s
          /\ ~PartEffectivelyFrozen(p, s)
          /\ ~destSnapInstalled
          /\ LET cut == partSeq[p][s]
             IN /\ migPhase' = "snapshotted"
                /\ destSnapInstalled' = TRUE
                /\ destDurableSeq' = [destDurableSeq EXCEPT ![p] = cut]
                /\ partActive' = [partActive EXCEPT ![p][t] = FALSE]
                /\ partReclaimed' = [partReclaimed EXCEPT ![p][t] = FALSE]
                /\ partAckedEpoch' = [partAckedEpoch EXCEPT ![p][t] = 0]
                /\ partIdem' = [partIdem EXCEPT ![p][t] = partIdem[p][s]]
                /\ partRuns' = [partRuns EXCEPT ![p][t] = partRuns[p][s]]
                /\ partOutbox' = [partOutbox EXCEPT ![p][t] = partOutbox[p][s]]
                /\ partSrcResolvedThrough' = [partSrcResolvedThrough EXCEPT ![p][t] =
                        partSrcResolvedThrough[p][s]]
                /\ partSrcResolvedOps' = [partSrcResolvedOps EXCEPT ![p][t] =
                        partSrcResolvedOps[p][s]]
                /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][t] =
                        partDstRetiredThrough[p][s]]
                /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][t] =
                        partDstOutcomes[p][s]]
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, movesStarted, freezeCmds, activateCmds,
                   partEpoch, partTerm, partSeq,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partLog, netVars, boundVars, oracleVars>>

\* Step 2 — StreamTail (S, committedSeq]:
\* Streams next contiguous committed WAL mutation after snapshot S onto target.
StreamTail ==
    /\ migPhase \in {"snapshotted", "streaming"}
    /\ migPart \in Partitions
    /\ destSnapInstalled
    /\ LET p == migPart
           s == migSrc
           t == migTarget
       IN /\ cpOwnerGroup[p] = s
          /\ destDurableSeq[p] < partSeq[p][s]
          /\ LET nextSeq == destDurableSeq[p] + 1
                 rec == partLog[p][nextSeq]
             IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![p] = nextSeq]
                /\ partIdem' = [partIdem EXCEPT ![p][t] = ApplyIdem(@, rec)]
                /\ partRuns' = [partRuns EXCEPT ![p][t] = ApplyRuns(@, rec)]
                /\ partOutbox' = [partOutbox EXCEPT ![p][t] = ApplyOutbox(@, rec)]
                /\ partSrcResolvedThrough' = [partSrcResolvedThrough EXCEPT ![p][t] =
                        ApplySrcResolvedThrough(@, rec)]
                /\ partSrcResolvedOps' = [partSrcResolvedOps EXCEPT ![p][t] =
                        ApplySrcResolvedOps(@, rec)]
                /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][t] =
                        ApplyDstRetiredThrough(@, rec)]
                /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][t] =
                        ApplyDstOutcomes(@, partDstRetiredThrough[p][t], rec)]
                /\ migPhase' = "streaming"
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, movesStarted, destSnapInstalled,
                   freezeCmds, activateCmds, partMetaVars, partLog,
                   netVars, boundVars, oracleVars>>

\* Step 3a — SendFreezeCmd:
\* Enqueues persistent epoch-tagged FreezeCmd <<p, src, cpEpoch[p]>>.
SendFreezeCmd ==
    /\ migPhase \in {"snapshotted", "streaming", "freezing"}
    /\ migPart \in Partitions
    /\ cpOwnerGroup[migPart] = migSrc
    /\ (migPhase # "freezing" \/ <<migPart, migSrc, cpEpoch[migPart]>> \notin freezeCmds)
    /\ freezeCmds' = freezeCmds \cup {<<migPart, migSrc, cpEpoch[migPart]>>}
    /\ migPhase' = "freezing"
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, movesStarted,
                   destSnapInstalled, destDurableSeq, activateCmds,
                   partMetaVars, partDataVars, netVars, boundVars, oracleVars>>

\* Step 3b — DeliverFreezeCmd(p, g, expEpoch):
\* Source appends uncommitted freeze at F = partSeq[p][g] in current term,
\* immediately blocking all local writes/claims/creates/deliveries!
\* Stale-epoch FreezeCmds from prior hops (G1 -> G2 -> G1) are fenced by expEpoch = partEpoch[p][g].
DeliverFreezeCmd(p, g, expEpoch) ==
    /\ <<p, g, expEpoch>> \in freezeCmds
    /\ partActive[p][g]
    /\ ~partReclaimed[p][g]
    /\ ~PartEffectivelyFrozen(p, g)
    /\ expEpoch = partEpoch[p][g]
    /\ partFreezeState' = [partFreezeState EXCEPT ![p][g] = "appended"]
    /\ partFrozenAt' = [partFrozenAt EXCEPT ![p][g] = partSeq[p][g]]
    /\ partFrozenEpoch' = [partFrozenEpoch EXCEPT ![p][g] = partEpoch[p][g]]
    /\ partFrozenTerm' = [partFrozenTerm EXCEPT ![p][g] = partTerm[p][g]]
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm, partSeq,
                   partDataVars, netVars, boundVars, oracleVars>>

\* Step 3c — CommitFreeze(p, g):
\* Quorum-commits appended freeze record (now survives primary failover!).
CommitFreeze(p, g) ==
    /\ p \in Partitions
    /\ g \in Groups
    /\ partFreezeState[p][g] = "appended"
    /\ partFrozenTerm[p][g] = partTerm[p][g]
    /\ partFreezeState' = [partFreezeState EXCEPT ![p][g] = "committed"]
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partTerm, partSeq,
                   partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partDataVars, netVars, boundVars, oracleVars>>

\* Step 3d — ObserveFreeze:
\* Coordinator observes quorum-committed freeze on migSrc at cpEpoch[migPart].
ObserveFreeze ==
    /\ migPhase = "freezing"
    /\ migPart \in Partitions
    /\ cpOwnerGroup[migPart] = migSrc
    /\ partFreezeState[migPart][migSrc] = "committed"
    /\ partFrozenEpoch[migPart][migSrc] = cpEpoch[migPart]
    /\ migPhase' = "frozen"
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, movesStarted,
                   destSnapInstalled, destDurableSeq, freezeCmds, activateCmds,
                   partMetaVars, partDataVars, netVars, boundVars, oracleVars>>

\* Step 4a — InstallFrozenTail:
\* Target installs remaining contiguous frozen tail mutations up to F.
InstallFrozenTail ==
    /\ migPhase = "frozen"
    /\ migPart \in Partitions
    /\ destSnapInstalled
    /\ LET p == migPart
           s == migSrc
           t == migTarget
       IN /\ cpOwnerGroup[p] = s
          /\ partFreezeState[p][s] = "committed"
          /\ destDurableSeq[p] < partFrozenAt[p][s]
          /\ LET nextSeq == destDurableSeq[p] + 1
                 rec == partLog[p][nextSeq]
             IN /\ destDurableSeq' = [destDurableSeq EXCEPT ![p] = nextSeq]
                /\ partIdem' = [partIdem EXCEPT ![p][t] = ApplyIdem(@, rec)]
                /\ partRuns' = [partRuns EXCEPT ![p][t] = ApplyRuns(@, rec)]
                /\ partOutbox' = [partOutbox EXCEPT ![p][t] = ApplyOutbox(@, rec)]
                /\ partSrcResolvedThrough' = [partSrcResolvedThrough EXCEPT ![p][t] =
                        ApplySrcResolvedThrough(@, rec)]
                /\ partSrcResolvedOps' = [partSrcResolvedOps EXCEPT ![p][t] =
                        ApplySrcResolvedOps(@, rec)]
                /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][t] =
                        ApplyDstRetiredThrough(@, rec)]
                /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][t] =
                        ApplyDstOutcomes(@, partDstRetiredThrough[p][t], rec)]
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, migPhase, movesStarted,
                   destSnapInstalled, freezeCmds, activateCmds,
                   partMetaVars, partLog, netVars, boundVars, oracleVars>>

\* Step 4b — VerifyDestDurable:
\* Verifies target is durable through frozen cut F before publishing new owner.
VerifyDestDurable ==
    /\ migPhase = "frozen"
    /\ migPart \in Partitions
    /\ destSnapInstalled
    /\ LET p == migPart
           s == migSrc
       IN /\ cpOwnerGroup[p] = s
          /\ partFreezeState[p][s] = "committed"
          /\ partFrozenEpoch[p][s] = cpEpoch[p]
          /\ destDurableSeq[p] = partFrozenAt[p][s]
    /\ migPhase' = "dest_ready"
    /\ UNCHANGED <<cpVars, migPart, migSrc, migTarget, movesStarted,
                   destSnapInstalled, destDurableSeq, freezeCmds, activateCmds,
                   partMetaVars, partDataVars, netVars, boundVars, oracleVars>>

\* Step 5 — PublishOwner:
\* Control plane bumps OwnershipEpoch and publishes new owner group with
\* cpOwnerActivated = FALSE (destination cannot serve until Step 6b!).
PublishOwner ==
    /\ migPhase = "dest_ready"
    /\ migPart \in Partitions
    /\ LET p == migPart
           t == migTarget
       IN /\ cpOwnerGroup[p] = migSrc
          /\ cpEpoch[p] < MaxEpoch
          /\ cpOwnerGroup' = [cpOwnerGroup EXCEPT ![p] = t]
          /\ cpEpoch' = [cpEpoch EXCEPT ![p] = @ + 1]
          /\ cpOwnerActivated' = [cpOwnerActivated EXCEPT ![p] = FALSE]
          /\ activateCmds' = activateCmds \cup {<<p, t, cpEpoch[p] + 1>>}
          /\ migPhase' = "published"
    /\ UNCHANGED <<migPart, migSrc, migTarget, movesStarted,
                   destSnapInstalled, destDurableSeq, freezeCmds,
                   partMetaVars, partDataVars, netVars, boundVars, oracleVars>>

\* Step 6a — ActivateDest(p, t, ep):
\* Destination installs local epoch ep and partSeq = destDurableSeq[p], but
\* partAckedEpoch[p][t] remains < ep so destination refuses serving until Step 6b!
\* Stale-epoch ActivateCmds from prior hops are fenced by ep = cpEpoch[p] /\ partEpoch[p][t] < ep.
ActivateDest(p, t, ep) ==
    /\ <<p, t, ep>> \in activateCmds
    /\ ~partActive[p][t]
    /\ ~partReclaimed[p][t]
    /\ partEpoch[p][t] < ep
    /\ ep = cpEpoch[p]
    /\ cpOwnerGroup[p] = t
    /\ ~cpOwnerActivated[p]
    /\ partActive' = [partActive EXCEPT ![p][t] = TRUE]
    /\ partEpoch' = [partEpoch EXCEPT ![p][t] = ep]
    /\ partSeq' = [partSeq EXCEPT ![p][t] = destDurableSeq[p]]
    /\ UNCHANGED <<cpVars, migVars,
                   partReclaimed, partAckedEpoch, partTerm,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partDataVars, netVars, boundVars, oracleVars>>

\* Step 6b — AckActivated(p, t, ep):
\* Control plane commits OwnerActivated = TRUE and propagates partAckedEpoch = ep
\* to destination t, unlocking serving on t!
AckActivated(p, t, ep) ==
    /\ migPhase = "published"
    /\ migPart = p
    /\ cpOwnerGroup[p] = t
    /\ cpEpoch[p] = ep
    /\ ~cpOwnerActivated[p]
    /\ partActive[p][t]
    /\ partEpoch[p][t] = ep
    /\ cpOwnerActivated' = [cpOwnerActivated EXCEPT ![p] = TRUE]
    /\ partAckedEpoch' = [partAckedEpoch EXCEPT ![p][t] = ep]
    /\ migPhase' = "active"
    /\ UNCHANGED <<cpOwnerGroup, cpEpoch, migPart, migSrc, migTarget, movesStarted,
                   destSnapInstalled, destDurableSeq, freezeCmds, activateCmds,
                   partActive, partReclaimed, partEpoch, partTerm, partSeq,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partDataVars, netVars, boundVars, oracleVars>>

\* Step 7 — ReclaimSource:
\* Reclaims old source group data strictly after Step 6b cpOwnerActivated = TRUE,
\* returning coordinator cleanly to migPhase = "idle".
ReclaimSource ==
    /\ migPhase = "active"
    /\ migPart \in Partitions
    /\ LET p == migPart
           s == migSrc
       IN /\ cpOwnerGroup[p] # s
          /\ cpOwnerActivated[p]
          /\ ~partReclaimed[p][s]
          /\ partReclaimed' = [partReclaimed EXCEPT ![p][s] = TRUE]
          /\ partActive' = [partActive EXCEPT ![p][s] = FALSE]
          /\ partAckedEpoch' = [partAckedEpoch EXCEPT ![p][s] = 0]
          /\ partIdem' = [partIdem EXCEPT ![p][s] = [k \in Keys |-> EmptyIdem]]
          /\ partRuns' = [partRuns EXCEPT ![p][s] = {}]
          /\ partOutbox' = [partOutbox EXCEPT ![p][s] = {}]
          /\ partSrcResolvedThrough' = [partSrcResolvedThrough EXCEPT ![p][s] = 0]
          /\ partSrcResolvedOps' = [partSrcResolvedOps EXCEPT ![p][s] = {}]
          /\ partDstRetiredThrough' = [partDstRetiredThrough EXCEPT ![p][s] = 0]
          /\ partDstOutcomes' = [partDstOutcomes EXCEPT ![p][s] = {}]
          /\ partFreezeState' = [partFreezeState EXCEPT ![p][s] = "none"]
          /\ partFrozenAt' = [partFrozenAt EXCEPT ![p][s] = 0]
          /\ partFrozenEpoch' = [partFrozenEpoch EXCEPT ![p][s] = 0]
          /\ partFrozenTerm' = [partFrozenTerm EXCEPT ![p][s] = 0]
          /\ migPart' = "None"
          /\ migSrc' = "None"
          /\ migTarget' = "None"
          /\ migPhase' = "idle"
          /\ destSnapInstalled' = FALSE
    /\ UNCHANGED <<cpVars, movesStarted, destDurableSeq, freezeCmds, activateCmds,
                   partEpoch, partTerm, partSeq, partLog,
                   netVars, boundVars, oracleVars>>

\* Primary failover on (p, g): bumps partTerm[p][g], fencing any uncommitted
\* freeze from the deposed primary while preserving committed freeze, partSeq,
\* Idem, Run, and durable Outbox/watermark state.
GroupFailover(p, g) ==
    /\ p \in Partitions
    /\ g \in Groups
    /\ failoversSoFar < MaxFailovers
    /\ EventsUsed < MaxEvents
    /\ partTerm[p][g] < MaxTerm
    /\ ~partReclaimed[p][g]
    /\ (g = cpOwnerGroup[p] \/ (p = migPart /\ g = migSrc))
    /\ (partSeq[p][g] > 0 \/ p = migPart)
    /\ failoversSoFar' = failoversSoFar + 1
    /\ partTerm' = [partTerm EXCEPT ![p][g] = @ + 1]
    /\ UNCHANGED <<cpVars, migVars,
                   partActive, partReclaimed, partEpoch, partAckedEpoch, partSeq,
                   partFreezeState, partFrozenAt, partFrozenEpoch, partFrozenTerm,
                   partDataVars, netVars,
                   now, claimsStarted, tombstonesDone, deletesDone,
                   droppedMsgsSoFar, usedRuns, oracleVars>>

\* Quiescent terminal step (enabled only when idle, both partitions writable,
\* and all external outbox intents delivered/resolved/retired). Deadlock
\* checking ON proves zero wedged states!
Done ==
    /\ migPhase = "idle"
    /\ BothPartitionsWritable
    /\ AllExternalIntentsRetired
    /\ UNCHANGED vars

-----------------------------------------------------------------------------
(* Next-State Relation & Specifications *)

Next ==
    \/ \E k \in Keys, r \in GenRuns : ClaimGenerated(k, r)
    \/ \E k \in Keys : RetryClaimAfterLostReply(k)
    \/ \E k \in Keys, r \in ExtRuns : ClaimExternal(k, r)
    \/ \E o \in partOutbox["P1"][cpOwnerGroup["P1"]] : SendOutboxMsg(o)
    \/ \E o \in outboxMsgs, outcome \in Outcomes : DeliverOutboxCreate(o, outcome)
    \/ \E pair \in outboxReplies : DropOutboxReply(pair)
    \/ \E o \in outboxMsgs : RetryLostOutboxReply(o)
    \/ \E o \in outboxMsgs : DropPostRetireDuplicate(o)
    \/ \E o \in partOutbox["P1"][cpOwnerGroup["P1"]], outcome \in Outcomes :
            ResolveOutboxReply(o, outcome)
    \/ SrcSendRetire
    \/ \E w \in retireMsgs : DropRetireMsg(w)
    \/ \E w \in retireMsgs : DstApplyRetire(w)
    \/ \E k \in Keys, r \in RunIDs, origExp \in Exps : TombstoneIfOwner(k, r, origExp)
    \/ \E r \in RunIDs, k \in Keys : DeleteRun(r, k)
    \/ AdvanceClock
    \/ \E p \in Partitions, k \in Keys : SweepExpired(p, k)
    \/ \E p \in Partitions, t \in Groups : StartMigration(p, t)
    \/ InstallSnap
    \/ StreamTail
    \/ SendFreezeCmd
    \/ \E p \in Partitions, g \in Groups, ep \in 1..MaxEpoch : DeliverFreezeCmd(p, g, ep)
    \/ \E p \in Partitions, g \in Groups : CommitFreeze(p, g)
    \/ ObserveFreeze
    \/ InstallFrozenTail
    \/ VerifyDestDurable
    \/ PublishOwner
    \/ \E p \in Partitions, t \in Groups, ep \in 1..MaxEpoch : ActivateDest(p, t, ep)
    \/ \E p \in Partitions, t \in Groups, ep \in 1..MaxEpoch : AckActivated(p, t, ep)
    \/ ReclaimSource
    \/ \E p \in Partitions, g \in Groups : GroupFailover(p, g)
    \/ Done

Spec == Init /\ [][Next]_vars

\* Per-item weak fairness ensuring every migration completes and every
\* external create intent eventually delivers, resolves, and retires without
\* any coarse cross-item disjunction masking starvation.
Fairness ==
    /\ \A r \in ExtRuns :
           WF_vars(\E o \in partOutbox["P1"][cpOwnerGroup["P1"]] :
                       o.runID = r /\ SendOutboxMsg(o))
    /\ \A r \in ExtRuns :
           WF_vars(\E o \in outboxMsgs, outcome \in Outcomes :
                       o.runID = r /\ DeliverOutboxCreate(o, outcome))
    /\ \A r \in ExtRuns :
           WF_vars(\E o \in outboxMsgs :
                       o.runID = r /\ RetryLostOutboxReply(o))
    /\ \A r \in ExtRuns :
           WF_vars(\E o \in partOutbox["P1"][cpOwnerGroup["P1"]], outcome \in Outcomes :
                       o.runID = r /\ ResolveOutboxReply(o, outcome))
    /\ WF_vars(SrcSendRetire)
    /\ WF_vars(\E w \in retireMsgs : DstApplyRetire(w))
    /\ WF_vars(InstallSnap)
    /\ WF_vars(StreamTail)
    /\ WF_vars(SendFreezeCmd)
    /\ \A p \in Partitions, g \in Groups :
           WF_vars(\E ep \in 1..MaxEpoch : DeliverFreezeCmd(p, g, ep))
    /\ \A p \in Partitions, g \in Groups : WF_vars(CommitFreeze(p, g))
    /\ WF_vars(ObserveFreeze)
    /\ WF_vars(InstallFrozenTail)
    /\ WF_vars(VerifyDestDurable)
    /\ WF_vars(PublishOwner)
    /\ \A p \in Partitions, t \in Groups :
           WF_vars(\E ep \in 1..MaxEpoch : ActivateDest(p, t, ep))
    /\ \A p \in Partitions, t \in Groups :
           WF_vars(\E ep \in 1..MaxEpoch : AckActivated(p, t, ep))
    /\ WF_vars(ReclaimSource)

LivenessSpec ==
    /\ Init
    /\ [][Next]_vars
    /\ Fairness

-----------------------------------------------------------------------------
(* Safety Invariants *)

LiveIdemPartitions(k) ==
    { p \in Partitions :
        LET e == partIdem[p][cpOwnerGroup[p]][k]
        IN e.present /\ now < e.exp }

\* 1. For every key k, at most one live/tombstoned owner exists globally across
\*    all partitions, and it resides strictly on SlotOwner[IdemSlot(k)].
SingleAuthoritativeOwner ==
    \A k \in Keys :
        /\ Cardinality(LiveIdemPartitions(k)) <= 1
        /\ LiveIdemPartitions(k) \subseteq {IdemPart(k)}
        /\ \A p1, p2 \in Partitions :
            LET e1 == partIdem[p1][cpOwnerGroup[p1]][k]
                e2 == partIdem[p2][cpOwnerGroup[p2]][k]
            IN (e1.present /\ now < e1.exp /\ e2.present /\ now < e2.exp)
               => (p1 = p2 /\ e1.owner = e2.owner)

\* 2. LookupKey(k) routing strictly via SlotOwner[IdemSlot(k)] (without RunID)
\*    always reflects the unique authoritative owner.
LookupMatchesAuthoritativeOwner ==
    \A k \in Keys :
        /\ LET expected == IF authClaim[k].present /\ now < authClaim[k].exp
                           THEN authClaim[k].owner
                           ELSE "None"
           IN LookupKey(k) = expected
        /\ \A p \in Partitions :
            LET e == partIdem[p][cpOwnerGroup[p]][k]
            IN (e.present /\ now < e.exp) => LookupKey(k) = e.owner

\* 3. No key k ever has runs created for two different non-expired owners
\*    (prevents split-brain between competing generated and external RunIDs,
\*    accounting for genuine tombstone expiry shortening via runEffectiveExp).
NoGeneratedExternalSplitBrain ==
    \A c1, c2 \in createdRuns :
        LET e1 == runEffectiveExp[c1.runID]
            e2 == runEffectiveExp[c2.runID]
        IN (c1.key = c2.key /\ c1.claimTime < e2 /\ c2.claimTime < e1) =>
            c1.runID = c2.runID

\* 4. Tombstone expiry is always <= the claim's original expiry.
TombstoneNeverExtendsExpiry ==
    /\ \A p \in Partitions, g \in Groups, k \in Keys :
        LET e == partIdem[p][g][k]
        IN (e.present /\ e.tomb) => e.exp <= e.origExp
    /\ \A p \in Partitions : \A i \in 1..Len(partLog[p]) :
        partLog[p][i].op = "Tombstone" =>
            partLog[p][i].exp <= partLog[p][i].origExp

\* 5. Atomic ReleaseClaim enforces strict owner CAS and never erases a tombstone
\*    or releases another owner's active claim.
ReleaseClaimOwnerCAS ==
    ~badReleaseObserved

\* 6. Deleting a Run never prematurely drops an unexpired tombstone on P_idem
\*    (survives DeleteRun, failover, and live migration).
IndependentTombstoneRetention ==
    \A k \in Keys :
        (liveTombstone[k].present /\ now < liveTombstone[k].exp) =>
            LET p == IdemPart(k)
                g == cpOwnerGroup[p]
                e == partIdem[p][g][k]
            IN /\ e.present
               /\ e.tomb
               /\ e.owner = liveTombstone[k].owner
               /\ e.exp = liveTombstone[k].exp

\* Sparse outcomes on every replica remain strictly above dstRetiredThrough.
BoundedSparseOutcomes ==
    \A p \in Partitions, g \in Groups :
        \A pair \in partDstOutcomes[p][g] :
            pair[1] > partDstRetiredThrough[p][g]

\* 7. External RunID creation outbox safety:
\*    - Applied at most once on P_run (~duplicateExtApply)
\*    - dstRetiredThrough never exceeds P_idem's durable resolution watermark
\*    - Both watermarks are monotonic across failover and migration
\*    - Unresolved external creates survive failover & migration on P_idem
\*    - Sparse outcomes > dstRetiredThrough survive failover & migration on P_run
\*      and all outcomes <= dstRetiredThrough are bounded/pruned (BoundedSparseOutcomes)
\*    - Applied external runs survive failover & migration on P_run (until DeleteRun)
ExternalCreateOutboxSafety ==
    LET g1 == cpOwnerGroup["P1"]
        g2 == cpOwnerGroup["P2"]
    IN /\ ~duplicateExtApply
       /\ BoundedSparseOutcomes
       /\ partDstRetiredThrough["P2"][g2] <= partSrcResolvedThrough["P1"][g1]
       /\ partSrcResolvedThrough["P1"][g1] = globalSrcResolvedThrough
       /\ partDstRetiredThrough["P2"][g2] = globalDstRetiredThrough
       /\ globalDstRetiredThrough <= globalSrcResolvedThrough
       /\ (allCreatedOutboxOps \ resolvedOutboxOps) \subseteq { o.opID : o \in partOutbox["P1"][g1] }
       /\ \A pair \in executedOutboxOutcomes :
            pair[1] > partDstRetiredThrough["P2"][g2] =>
                pair \in partDstOutcomes["P2"][g2]
       /\ \A r \in appliedExtRuns :
            (\E k \in Keys : <<r, k>> \in partRuns["P2"][g2]) \/ r \in deletedRuns

\* 8. Every partition's PartitionSeq is strictly monotonic with zero gaps or
\*    regressions across failover and live migration.
MonotonicPartitionSeq ==
    \A p \in Partitions :
        /\ \A i \in 1..Len(partLog[p]) : partLog[p][i].seq = i
        /\ cpOwnerActivated[p] => partSeq[p][cpOwnerGroup[p]] = Len(partLog[p])
        /\ ~cpOwnerActivated[p] => destDurableSeq[p] = Len(partLog[p])

\* 9. Only the CP-published, Step-6b-acked, current-epoch owner group may serve.
ServeAfterAckOnly ==
    \A p \in Partitions, g \in Groups :
        PartLocallyWritable(p, g) =>
            /\ g = cpOwnerGroup[p]
            /\ partEpoch[p][g] = cpEpoch[p]
            /\ cpOwnerActivated[p]
            /\ partAckedEpoch[p][g] = cpEpoch[p]

-----------------------------------------------------------------------------
(* Liveness Properties *)

\* Every external create intent eventually delivers to P_run, resolves on
\* P_idem, and retires in P_run's monotonic dstRetiredThrough watermark.
ExternalOutboxEventuallyRetired ==
    []((\E opID \in allCreatedOutboxOps :
            opID \notin resolvedOutboxOps
            \/ opID > partDstRetiredThrough["P2"][cpOwnerGroup["P2"]])
       => <>AllExternalIntentsRetired)

\* Every started 7-step partition migration eventually finishes and restores
\* both partitions to writable state.
MigrationEventuallyCompletes ==
    [](migPhase # "idle" => <>(migPhase = "idle" /\ BothPartitionsWritable))

=============================================================================
