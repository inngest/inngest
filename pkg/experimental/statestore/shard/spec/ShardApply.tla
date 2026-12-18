---------------------------- MODULE ShardApply ----------------------------
(*
 * Admission, budget reservation, apply lifecycle, error classification,
 * quiesce, and close for the shared statestore shard runtime.
 *
 * Models:
 *   - N16: budget reservation lifecycle (reserve, stage, release on apply /
 *     deterministic reject / truncate / reset / stage failure; fence keeps
 *     staged records and releases nothing).
 *   - N1 (apply portion): bounded committed-prefix apply (single and batch),
 *     partial apply with resume position, transient retries (head stays in
 *     staged queue through every retry), NeedPersistedCommit -> persist +
 *     SpillForHeadroom, and outcome publication keyed by StagedRecordID
 *     (term, LSN, stageGen) before record release.
 *   - Error classes: fatal storage error latches health and stops apply;
 *     transient apply error retries without latching; caller validation error
 *     on read never latches; CheckpointResult.Deferred is not an error.
 *   - N14: quiesce and close without locking any lock that apply needs, and
 *     draining apply before closing the engine.
 *
 * Environment actions (commit advance, persist commit, fence, unfence,
 * truncate including truncate while partly applied, reset) take facts from
 * ShardCommit and ShardInstall only through the named Assume* predicates,
 * which TestSpecAssumptionsAreProved checks against the owning module's
 * invariants.  fenced is TRUE once a fence completes, which is ShardCommit's
 * fenceState = "fenced".  no invariant here depends on staging stopping at a
 * fence, so staging stays enabled while fenced.
 *
 * PrimaryPreCommitSpec adds a running primary that applies records above C
 * (allowPrimaryApplyBeforeCommit) and a truncate that rebuilds engine memory
 * from the checkpoint and the WAL.  ShardApply_PrimaryPreCommit.cfg checks it.
 * the engine writes no run whose last change is above C, so a truncate and
 * rebuild finds no discarded record in the checkpoint.
 *
 * ShardApply_Liveness.cfg checks the QuiesceCompletes liveness property.
 *   everystate -workers 12 -config ShardApply_Liveness.cfg ShardApply.tla
 *
 * the positive configs check for deadlock.  the only legal end state is
 * Finished, a closed engine with no apply call, reservation or lock owner.
 *)
EXTENDS Naturals, Sequences, FiniteSets, ShardLSN

CONSTANTS
    MaxLSN,
    MaxTerm,
    MaxStageGen,
    MaxBudget,
    BugApplyBeforeCommit,
    BugPopBeforeApply,
    BugAppliedPastPartialRecord,
    BugOutcomeAfterRelease,
    BugOutcomeByLSNAfterTruncate,
    BugTruncateKeepsResumeState,
    BugTransientLatchesHealth,
    BugValidationLatchesHealth,
    BugFatalRetried,
    BugQuiesceLocksApplyBeforeDrain,
    BugDrainAfterEngineClose,
    BugFenceReleasesReservation,
    BugReleaseBudgetTwice,
    BugReservationOutlivesRecord,
    BugResetClearsHealthEarly,
    BugFlushAboveCommit

VARIABLES
    lsnS,                   \* Staged (and durable in Apply's view) watermark
    lsnC,                   \* Store commit point
    lsnP,                   \* Persisted commit watermark
    lsnA,                   \* Applied watermark
    lsnK,                   \* Engine checkpoint watermark
    wal,                    \* Sequence of WAL ops [key |-> k, val |-> v] up to lsnS
    engineMap,              \* Bounded KV map state of the engine (at lsnA; "partial" during partial apply)
    ckptMap,                \* Durable checkpoint KV map state (at lsnK)
    term,                   \* Current shard term
    stageGen,               \* Monotonic stage generation (bumped on fence/truncate)
    fenced,                 \* Whether a fence has completed
    staged,                 \* Sequence of [id |-> StagedRecordID, outcomePublished |-> BOOLEAN]
    budgetUsed,             \* Active budget reservations (INTEGER; bugs may under/overflow)
    pendingReserve,         \* TRUE while a caller has 1 pre-stage reservation
    partialApplyLSN,        \* 0 or LSN of head record currently partly applied
    resumePos,              \* 0 or 1: non-zero resume cursor for partialApplyLSN
    applyPC,                \* "idle" | "wait_lock" | "locked" | "need_persist"
    applyActive,            \* TRUE while an apply invocation is in flight
    applyLockHolder,        \* "none" | "apply" | "quiesce"
    quiescePC,              \* "idle" | "quiescing" | "wait_lock" | "locked" | "done"
    quiesceRequested,       \* TRUE once quiesce/close has requested apply to stop
    engineClosed,           \* TRUE once Engine.Close() has run
    health,                 \* "ok" | "unhealthy"
    fatalSeen,              \* TRUE iff a fatal storage error was observed
    appliedAfterFatal,      \* TRUE iff apply ran after fatalSeen
    appliedAfterClose,      \* TRUE iff apply ran while engineClosed
    releasedWithoutOutcome, \* TRUE iff a staged record was released before outcome published
    waiter,                 \* Distinguished waiting caller tracking expected vs delivered ID
    validationErrSeen,      \* TRUE once a read validation error has been observed
    ckptDeferredSeen,       \* TRUE once CheckpointResult.Deferred has been observed
    everFatal               \* History latch: TRUE once ApplyFatalError ran (never cleared by EnvReset)

vars == <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen,
          fenced, staged, budgetUsed, pendingReserve, partialApplyLSN, resumePos,
          applyPC, applyActive, applyLockHolder, quiescePC, quiesceRequested,
          engineClosed, health, fatalSeen, appliedAfterFatal, appliedAfterClose,
          releasedWithoutOutcome, waiter, validationErrSeen, ckptDeferredSeen,
          everFatal>>

NoID == [term |-> 0, lsn |-> 0, stageGen |-> 0]

Keys == {1, 2}
Vals == {1, 2}
PartialVal == 99
EmptyMap == [k \in Keys |-> 0]
AllOps == [key : Keys, val : Vals]

RECURSIVE FoldRange(_, _, _, _)
FoldRange(log, base, lo, hi) ==
    IF lo > hi THEN base
    ELSE FoldRange(log, [base EXCEPT ![log[lo].key] = log[lo].val], lo + 1, hi)

FoldCommitted(log, upto) ==
    FoldRange(log, EmptyMap, 1, upto)

Init ==
    /\ lsnS = 0
    /\ lsnC = 0
    /\ lsnP = 0
    /\ lsnA = 0
    /\ lsnK = 0
    /\ wal = <<>>
    /\ engineMap = EmptyMap
    /\ ckptMap = EmptyMap
    /\ term = 1
    /\ stageGen = 1
    /\ fenced = FALSE
    /\ staged = <<>>
    /\ budgetUsed = 0
    /\ pendingReserve = FALSE
    /\ partialApplyLSN = 0
    /\ resumePos = 0
    /\ applyPC = "idle"
    /\ applyActive = FALSE
    /\ applyLockHolder = "none"
    /\ quiescePC = "idle"
    /\ quiesceRequested = FALSE
    /\ engineClosed = FALSE
    /\ health = "ok"
    /\ fatalSeen = FALSE
    /\ appliedAfterFatal = FALSE
    /\ appliedAfterClose = FALSE
    /\ releasedWithoutOutcome = FALSE
    /\ waiter = [active |-> FALSE, expectedID |-> NoID, deliveredID |-> NoID]
    /\ validationErrSeen = FALSE
    /\ ckptDeferredSeen = FALSE
    /\ everFatal = FALSE

-----------------------------------------------------------------------------
\* Named assumptions (proved in ShardCommit and ShardInstall).  each environment
\* action picks its next values from a wide set and the assumption filters
\* them, so an assumption weakened to TRUE breaks an invariant here.

\* Proved in ShardCommit (FenceKeepsStagedRecords): a fence removes no staged record.
AssumeFenceKeepsStagedRecords(nextStaged) ==
    nextStaged = staged

\* Proved in ShardCommit (TruncateNeverBelowPersistedCommit):
\* truncate anchor never passes below MinNonTruncatableLSN = max(C, P, A, K).
AssumeTruncateNeverBelowPersistedCommit(anchor) ==
    /\ anchor >= lsnC
    /\ anchor >= lsnP
    /\ anchor >= lsnA
    /\ anchor >= lsnK

\* Proved in ShardCommit (CommitOnlyDecreasesByTruncate): a truncate leaves C
\* unchanged.  AssumeTruncateNeverBelowPersistedCommit keeps the anchor at or
\* above C.
AssumeCommitOnlyDecreasesByTruncate(nextC) ==
    nextC = lsnC

\* Proved in ShardCommit (LSNOrderInv): watermark ordering K <= P <= C <= S and A <= C.
AssumeLSNOrderInv(nextP, nextC) ==
    /\ lsnK <= nextP
    /\ nextP <= nextC
    /\ nextC <= lsnS
    /\ lsnA <= nextC

\* Proved in ShardInstall (ResetClearsStagedAndResume):
\* a reset clears staged records and every resume position.
AssumeResetClearsStagedAndResume(nextStaged, nextPartial, nextResume) ==
    /\ nextStaged = <<>>
    /\ nextPartial = 0
    /\ nextResume = 0

\* PrimaryCommitOrder is the order K <= P <= C <= S of a primary with A > C.
\* ShardCommit does not model apply before commit, so no module proves it.
\* ReclaimWAL persists at most min(A, C, D), which keeps P <= C.
PrimaryCommitOrder(nextP, nextC) ==
    /\ lsnK <= nextP
    /\ nextP <= nextC
    /\ nextC <= lsnS

\* CommitOrder picks the ordering fact for the next P and C.  A > C only
\* happens in PrimaryPreCommitSpec.
CommitOrder(nextP, nextC) ==
    IF lsnA > lsnC THEN PrimaryCommitOrder(nextP, nextC)
    ELSE AssumeLSNOrderInv(nextP, nextC)

-----------------------------------------------------------------------------
\* Helper: match a published outcome against the waiting caller.

DeliverOutcome(w, recID) ==
    IF w.active /\ w.deliveredID = NoID THEN
        IF BugOutcomeByLSNAfterTruncate THEN
            IF w.expectedID.lsn = recID.lsn THEN
                [w EXCEPT !.deliveredID = recID]
            ELSE w
        ELSE
            IF w.expectedID = recID THEN
                [w EXCEPT !.deliveredID = recID]
            ELSE w
    ELSE w

\* Keep only staged records with LSN <= anchor.
RECURSIVE KeepUpTo(_, _)
KeepUpTo(seq, anchor) ==
    IF seq = <<>> THEN <<>>
    ELSE IF Head(seq).id.lsn <= anchor THEN
        <<Head(seq)>> \o KeepUpTo(Tail(seq), anchor)
    ELSE
        <<>>

-----------------------------------------------------------------------------
\* N16: Budget reservation and staging admission.

ReserveBudget ==
    /\ ~engineClosed
    /\ ~fenced
    /\ ~pendingReserve
    /\ lsnS < MaxLSN
    /\ budgetUsed < MaxBudget
    /\ pendingReserve' = TRUE
    /\ budgetUsed' = budgetUsed + 1
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   partialApplyLSN, resumePos, applyPC, applyActive,
                   applyLockHolder, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

StageRecord ==
    /\ ~engineClosed
    /\ pendingReserve
    /\ lsnS < MaxLSN
    /\ \E op \in AllOps :
        LET newLSN == lsnS + 1
            newID  == StagedRecordID(term, newLSN, stageGen)
            newRec == [id |-> newID, outcomePublished |-> FALSE]
        IN
        /\ lsnS' = newLSN
        /\ wal' = Append(wal, op)
        /\ staged' = Append(staged, newRec)
        /\ pendingReserve' = FALSE
        /\ waiter' = IF ~waiter.active
                     THEN [active |-> TRUE, expectedID |-> newID, deliveredID |-> NoID]
                     ELSE waiter
    /\ UNCHANGED <<lsnC, lsnP, lsnA, lsnK, engineMap, ckptMap, term, stageGen, fenced, budgetUsed,
                   partialApplyLSN, resumePos, applyPC, applyActive,
                   applyLockHolder, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, validationErrSeen, ckptDeferredSeen, everFatal>>

StageFailRelease ==
    /\ pendingReserve
    /\ pendingReserve' = FALSE
    /\ budgetUsed' = budgetUsed - 1
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   partialApplyLSN, resumePos, applyPC, applyActive,
                   applyLockHolder, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

-----------------------------------------------------------------------------
\* Environment actions (guarded ONLY by named assumptions + finite bounds).

EnvAdvanceCommit ==
    /\ ~engineClosed
    /\ \E nextC \in (lsnC + 1)..MaxLSN :
        /\ CommitOrder(lsnP, nextC)
        /\ lsnC' = nextC
    /\ UNCHANGED <<lsnS, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

EnvPersistCommit ==
    /\ ~engineClosed
    /\ \E nextP \in (lsnP + 1)..MaxLSN :
        /\ CommitOrder(nextP, lsnC)
        /\ lsnP' = nextP
    /\ UNCHANGED <<lsnS, lsnC, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

EnvFence ==
    /\ ~fenced
    /\ ~engineClosed
    /\ stageGen < MaxStageGen
    /\ fenced' = TRUE
    /\ stageGen' = stageGen + 1
    /\ \E keep \in 0..Len(staged) :
        /\ AssumeFenceKeepsStagedRecords(SubSeq(staged, 1, keep))
        /\ staged' = SubSeq(staged, 1, keep)
    /\ budgetUsed' = IF BugFenceReleasesReservation /\ Len(staged) > 0
                     THEN (IF pendingReserve THEN 1 ELSE 0)
                     ELSE budgetUsed
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, pendingReserve,
                   partialApplyLSN, resumePos, applyPC, applyActive,
                   applyLockHolder, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

EnvUnfence ==
    /\ fenced
    /\ ~engineClosed
    /\ fenced' = FALSE
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

\* Truncate uncommitted tail above anchor >= max(C, P, A, K).  truncate can run
\* while an apply call is in flight.  it never drops the record under apply,
\* because that record is committed.
EnvTruncate ==
    /\ ~engineClosed
    /\ term < MaxTerm
    /\ stageGen < MaxStageGen
    /\ \E anchor \in 0..(lsnS - 1), nextC \in 0..MaxLSN :
        /\ AssumeTruncateNeverBelowPersistedCommit(anchor)
        /\ AssumeCommitOnlyDecreasesByTruncate(nextC)
        /\ LET kept    == KeepUpTo(staged, anchor)
               dropped == Len(staged) - Len(kept)
           IN
           /\ staged' = kept
           /\ wal' = SubSeq(wal, 1, anchor)
           /\ lsnS' = anchor
           /\ lsnC' = nextC
           /\ term' = term + 1
           /\ stageGen' = stageGen + 1
           /\ IF partialApplyLSN > anchor /\ ~BugTruncateKeepsResumeState THEN
                  /\ partialApplyLSN' = 0
                  /\ resumePos' = 0
              ELSE
                  /\ UNCHANGED <<partialApplyLSN, resumePos>>
           /\ budgetUsed' =
                IF BugReleaseBudgetTwice /\ dropped > 0 THEN
                    budgetUsed - dropped - 1
                ELSE IF BugReservationOutlivesRecord /\ dropped > 0 THEN
                    budgetUsed
                ELSE
                    budgetUsed - dropped
    /\ UNCHANGED <<lsnP, lsnA, lsnK, engineMap, ckptMap, fenced, pendingReserve, applyPC,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Reset (environment action from ShardInstall: clears staged records & resume,
\* bumps stageGen monotonically, and invalidates discarded pending waiters).
\* EnvReset models the mid-install reset/wipe and NEVER clears
\* health or fatalSeen; shard-local fatal health clears ONLY at install
\* completion after cut verification and marker removal (ShardInstall.tla),
\* and shared-WAL halt is never cleared by a shard install.
\* the apply runtime waits for the apply call to return and for quiesce to be
\* idle before a reset.  this wait is the runtime's own rule in shard/doc.go,
\* not a fact from another module.  a reset during apply breaks LSNOrderInv.
EnvReset ==
    /\ ~applyActive
    /\ ~engineClosed
    /\ applyPC = "idle"
    /\ quiescePC = "idle"
    /\ stageGen < MaxStageGen
    /\ (lsnS > 0 \/ lsnK > 0)
    /\ wal' = <<>>
    /\ engineMap' = EmptyMap
    /\ ckptMap' = EmptyMap
    /\ IF ~BugTruncateKeepsResumeState THEN
           \E keep \in 0..Len(staged), nextPartial \in 0..MaxLSN, nextResume \in 0..1 :
               /\ AssumeResetClearsStagedAndResume(SubSeq(staged, 1, keep), nextPartial, nextResume)
               /\ staged' = SubSeq(staged, 1, keep)
               /\ partialApplyLSN' = nextPartial
               /\ resumePos' = nextResume
       ELSE
           /\ staged' = <<>>
           /\ UNCHANGED <<partialApplyLSN, resumePos>>
    /\ lsnS' = 0
    /\ lsnC' = 0
    /\ lsnP' = 0
    /\ lsnA' = 0
    /\ lsnK' = 0
    /\ stageGen' = stageGen + 1
    /\ waiter' = IF waiter.active /\ waiter.deliveredID = NoID
                 THEN [active |-> FALSE, expectedID |-> NoID, deliveredID |-> NoID]
                 ELSE waiter
    /\ budgetUsed' = IF pendingReserve THEN 1 ELSE 0
    /\ health' = IF BugResetClearsHealthEarly THEN "ok" ELSE health
    /\ fatalSeen' = IF BugResetClearsHealthEarly THEN FALSE ELSE fatalSeen
    /\ UNCHANGED <<term, fenced, pendingReserve, applyPC, applyActive,
                   applyLockHolder, quiescePC, quiesceRequested, engineClosed,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

-----------------------------------------------------------------------------
\* N1 (apply portion): outcome publication, single/batch apply, partial apply,
\* retries, NeedPersistedCommit, and error classes.

\* Publish outcome for the committed head record by its StagedRecordID
\* BEFORE releasing the record from staged.
ApplyPublishOutcome ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ (health = "ok" \/ BugFatalRetried)
    /\ partialApplyLSN = 0
    /\ Len(staged) > 0
    /\ ~Head(staged).outcomePublished
    /\ (Head(staged).id.lsn <= lsnC \/ BugApplyBeforeCommit)
    /\ LET h == Head(staged)
       IN
       /\ staged' = <<[h EXCEPT !.outcomePublished = TRUE]>> \o Tail(staged)
       /\ waiter' = DeliverOutcome(waiter, h.id)
       /\ appliedAfterFatal' = IF fatalSeen THEN TRUE ELSE appliedAfterFatal
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterClose, releasedWithoutOutcome,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Complete and release the head record (either normal apply or deterministic
\* apply reject — both advance A, publish outcome, and release budget).
ApplyCompleteHead ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ (health = "ok" \/ BugFatalRetried)
    /\ partialApplyLSN = 0
    /\ Len(staged) > 0
    /\ (Head(staged).id.lsn <= lsnC \/ BugApplyBeforeCommit)
    /\ (Head(staged).outcomePublished \/ BugOutcomeAfterRelease)
    /\ LET h  == Head(staged)
           op == wal[h.id.lsn]
       IN
       /\ lsnA' = h.id.lsn
       /\ engineMap' = [engineMap EXCEPT ![op.key] = op.val]
       /\ staged' = Tail(staged)
       /\ releasedWithoutOutcome' = (releasedWithoutOutcome \/ ~h.outcomePublished)
       /\ budgetUsed' = IF BugReservationOutlivesRecord THEN budgetUsed ELSE budgetUsed - 1
       /\ appliedAfterFatal' = IF fatalSeen THEN TRUE ELSE appliedAfterFatal
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnK, wal, ckptMap, term, stageGen, fenced,
                   pendingReserve, partialApplyLSN, resumePos, applyPC,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterClose, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Apply a bounded committed prefix of 2 records in one batch (e.g. KV Pebble
\* batch), publishing outcomes by identity and releasing both records.
ApplyCompleteBatch ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ health = "ok"
    /\ partialApplyLSN = 0
    /\ Len(staged) >= 2
    /\ staged[2].id.lsn <= lsnC
    /\ LET r1  == staged[1]
           r2  == staged[2]
           op1 == wal[r1.id.lsn]
           op2 == wal[r2.id.lsn]
           m1  == [engineMap EXCEPT ![op1.key] = op1.val]
           w1  == DeliverOutcome(waiter, r1.id)
           w2  == DeliverOutcome(w1, r2.id)
       IN
       /\ lsnA' = r2.id.lsn
       /\ engineMap' = [m1 EXCEPT ![op2.key] = op2.val]
       /\ staged' = SubSeq(staged, 3, Len(staged))
       /\ waiter' = w2
       /\ budgetUsed' = budgetUsed - 2
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnK, wal, ckptMap, term, stageGen, fenced,
                   pendingReserve, partialApplyLSN, resumePos, applyPC,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Start or resume a partial multi-mutation apply on the head record.
\* Head stays in staged; engineMap records partial mutation on the target key;
\* A does NOT advance past the partly applied record (unless BugAppliedPastPartialRecord).
ApplyStartPartial ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ (health = "ok" \/ BugFatalRetried)
    /\ Len(staged) > 0
    /\ (Head(staged).id.lsn <= lsnC \/ BugApplyBeforeCommit)
    /\ LET h  == Head(staged)
           op == wal[h.id.lsn]
       IN
       /\ partialApplyLSN' = h.id.lsn
       /\ resumePos' = 1
       /\ engineMap' = [engineMap EXCEPT ![op.key] = PartialVal]
       /\ lsnA' = IF BugAppliedPastPartialRecord THEN h.id.lsn ELSE lsnA
       /\ applyActive' = TRUE
       /\ applyPC' = "wait_lock"
       /\ appliedAfterFatal' = IF fatalSeen THEN TRUE ELSE appliedAfterFatal
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnK, wal, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

ApplyAcquireLock ==
    /\ applyPC = "wait_lock"
    /\ applyLockHolder = "none"
    /\ applyLockHolder' = "apply"
    /\ applyPC' = "locked"
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyActive, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

\* Finish the partially applied head record under applyLock, publishing its
\* outcome before releasing it and clearing partialApplyLSN/resumePos.
ApplyFinishPartial ==
    /\ applyPC = "locked"
    /\ applyLockHolder = "apply"
    /\ (~engineClosed \/ BugDrainAfterEngineClose)
    /\ Len(staged) > 0
    /\ LET h  == Head(staged)
           op == wal[h.id.lsn]
       IN
       /\ lsnA' = h.id.lsn
       /\ engineMap' = [engineMap EXCEPT ![op.key] = op.val]
       /\ staged' = Tail(staged)
       /\ waiter' = DeliverOutcome(waiter, h.id)
       /\ partialApplyLSN' = 0
       /\ resumePos' = 0
       /\ budgetUsed' = budgetUsed - 1
       /\ applyLockHolder' = "none"
       /\ applyActive' = FALSE
       /\ applyPC' = "idle"
       /\ appliedAfterClose' = IF engineClosed THEN TRUE ELSE appliedAfterClose
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnK, wal, ckptMap, term, stageGen, fenced,
                   pendingReserve, quiescePC, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal,
                   releasedWithoutOutcome, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

\* Transient error during partial apply retry: head stays in staged (unless
\* BugPopBeforeApply), resume state is preserved, and health is NOT latched
\* (unless BugTransientLatchesHealth).
ApplyRetryTransient ==
    /\ applyPC = "locked"
    /\ applyLockHolder = "apply"
    /\ (~engineClosed \/ BugDrainAfterEngineClose)
    /\ Len(staged) > 0
    /\ staged' = IF BugPopBeforeApply THEN Tail(staged) ELSE staged
    /\ health' = IF BugTransientLatchesHealth THEN "unhealthy" ELSE health
    /\ applyLockHolder' = "none"
    /\ applyActive' = FALSE
    /\ applyPC' = "idle"
    /\ appliedAfterClose' = IF engineClosed THEN TRUE ELSE appliedAfterClose
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   quiescePC, quiesceRequested, engineClosed, fatalSeen,
                   appliedAfterFatal, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Apply returns NeedPersistedCommit (e.g. queue ErrArenaFull): head stays in
\* staged while runtime persists commit and calls SpillForHeadroom.
ApplyNeedPersistedCommit ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ health = "ok"
    /\ Len(staged) > 0
    /\ Head(staged).id.lsn <= lsnC
    /\ lsnP < Head(staged).id.lsn
    /\ applyPC' = "need_persist"
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

RuntimePersistAndSpill ==
    /\ applyPC = "need_persist"
    /\ ~engineClosed
    /\ lsnP' = lsnC
    /\ applyPC' = "idle"
    /\ UNCHANGED <<lsnS, lsnC, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* Fatal storage error during apply: latches UnhealthyError and stops apply.
ApplyFatalError ==
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ health = "ok"
    /\ Len(staged) > 0
    /\ Head(staged).id.lsn <= lsnC
    /\ health' = "unhealthy"
    /\ fatalSeen' = TRUE
    /\ everFatal' = TRUE
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen>>

\* Caller validation error on read: never latches health (unless buggy).
ReadValidationError ==
    /\ ~engineClosed
    /\ ~validationErrSeen
    /\ validationErrSeen' = TRUE
    /\ health' = IF BugValidationLatchesHealth THEN "unhealthy" ELSE health
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, ckptDeferredSeen, everFatal>>

-----------------------------------------------------------------------------
\* Checkpoint interaction (CheckpointNeverPassesPartialApply, Deferred != error).

\* the engine skips every run whose last change is above C, fenced or not, so
\* the checkpoint is the committed prefix up to the target.  the runtime does
\* not checkpoint a fenced shard with A > C, and BugFlushAboveCommit writes all
\* of engine memory when A > C.
CheckpointComplete ==
    /\ ~engineClosed
    /\ health = "ok"
    /\ partialApplyLSN = 0
    /\ (~fenced \/ lsnA <= lsnC)
    /\ lsnK < MinLSN(lsnA, lsnP)
    /\ LET target == MinLSN(lsnA, lsnP) IN
       /\ lsnK' = target
       /\ ckptMap' = IF target = lsnA \/ (BugFlushAboveCommit /\ lsnA > lsnC)
                     THEN engineMap
                     ELSE FoldCommitted(wal, target)
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, wal, engineMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

CheckpointDeferred ==
    /\ ~engineClosed
    /\ health = "ok"
    /\ partialApplyLSN > 0
    /\ ~ckptDeferredSeen
    /\ ckptDeferredSeen' = TRUE
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiescePC,
                   quiesceRequested, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen, everFatal>>

-----------------------------------------------------------------------------
\* primary apply before commit (allowPrimaryApplyBeforeCommit).  Next does not
\* list these steps, and PrimaryPreCommitSpec adds them.

\* a running primary applies the head record before C reaches it.  the commit
\* path publishes the outcome later, and this module does not model it.
PrimaryApplyBeforeCommit ==
    /\ ~fenced
    /\ applyPC = "idle"
    /\ ~quiesceRequested
    /\ ~engineClosed
    /\ health = "ok"
    /\ partialApplyLSN = 0
    /\ Len(staged) > 0
    /\ Head(staged).id.lsn > lsnC
    /\ LET h  == Head(staged)
           op == wal[h.id.lsn]
       IN
       /\ lsnA' = h.id.lsn
       /\ engineMap' = [engineMap EXCEPT ![op.key] = op.val]
       /\ staged' = Tail(staged)
       /\ budgetUsed' = budgetUsed - 1
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnK, wal, ckptMap, term, stageGen, fenced,
                   pendingReserve, partialApplyLSN, resumePos, applyPC,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

\* a fenced former primary discards the applied records above C.  the rebuild
\* loads the checkpoint at lsnK, replays the WAL up to the anchor and cuts the
\* WAL there.  the runtime refuses an anchor below C, P or the checkpoint.
EnvTruncateAndRebuild ==
    /\ fenced
    /\ ~engineClosed
    /\ ~applyActive
    /\ applyPC = "idle"
    /\ quiescePC = "idle"
    /\ term < MaxTerm
    /\ stageGen < MaxStageGen
    /\ lsnA > lsnC
    /\ \E anchor \in lsnC..(lsnA - 1) :
        /\ anchor >= lsnP
        /\ anchor >= lsnK
        /\ LET kept == KeepUpTo(staged, anchor) IN
           /\ staged' = kept
           /\ budgetUsed' = budgetUsed - (Len(staged) - Len(kept))
        /\ engineMap' = FoldRange(wal, ckptMap, lsnK + 1, anchor)
        /\ wal' = SubSeq(wal, 1, anchor)
        /\ lsnS' = anchor
        /\ lsnA' = anchor
    /\ term' = term + 1
    /\ stageGen' = stageGen + 1
    /\ partialApplyLSN' = 0
    /\ resumePos' = 0
    /\ UNCHANGED <<lsnC, lsnP, lsnK, ckptMap, fenced, pendingReserve, applyPC,
                   applyActive, applyLockHolder, quiescePC, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

-----------------------------------------------------------------------------
\* N14: Quiesce and close.

\* Clean quiesce requests apply to stop WITHOUT acquiring applyLock first.
\* BugQuiesceLocksApplyBeforeDrain grabs applyLock first and then waits for ~applyActive.
QuiesceStart ==
    /\ quiescePC = "idle"
    /\ ~engineClosed
    /\ IF BugQuiesceLocksApplyBeforeDrain THEN
           /\ applyLockHolder = "none"
           /\ applyLockHolder' = "quiesce"
           /\ quiesceRequested' = TRUE
           /\ quiescePC' = "locked"
       ELSE
           /\ quiesceRequested' = TRUE
           /\ quiescePC' = "quiescing"
           /\ UNCHANGED applyLockHolder
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, engineClosed, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

QuiesceDrainDone ==
    /\ quiescePC = "quiescing"
    /\ ~applyActive
    /\ applyPC = "idle"
    /\ quiescePC' = "wait_lock"
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, applyLockHolder, quiesceRequested,
                   engineClosed, health, fatalSeen, appliedAfterFatal,
                   appliedAfterClose, releasedWithoutOutcome, waiter,
                   validationErrSeen, ckptDeferredSeen, everFatal>>

QuiesceAcquireLock ==
    /\ quiescePC = "wait_lock"
    /\ applyLockHolder = "none"
    /\ ~engineClosed
    /\ applyLockHolder' = "quiesce"
    /\ quiescePC' = "locked"
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, quiesceRequested, engineClosed,
                   health, fatalSeen, appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

CloseEngine ==
    /\ ~engineClosed
    /\ IF BugQuiesceLocksApplyBeforeDrain THEN
           /\ quiescePC = "locked"
           /\ applyLockHolder = "quiesce"
           /\ ~applyActive
           /\ applyLockHolder' = "none"
           /\ engineClosed' = TRUE
           /\ quiescePC' = "done"
       ELSE IF BugDrainAfterEngineClose THEN
           /\ quiescePC \in {"quiescing", "wait_lock", "locked"}
           /\ engineClosed' = TRUE
           /\ quiescePC' = "done"
           /\ applyLockHolder' = IF applyLockHolder = "quiesce" THEN "none" ELSE applyLockHolder
       ELSE
           /\ quiescePC = "locked"
           /\ applyLockHolder = "quiesce"
           /\ ~applyActive
           /\ applyLockHolder' = "none"
           /\ engineClosed' = TRUE
           /\ quiescePC' = "done"
    /\ UNCHANGED <<lsnS, lsnC, lsnP, lsnA, lsnK, wal, engineMap, ckptMap, term, stageGen, fenced, staged,
                   budgetUsed, pendingReserve, partialApplyLSN, resumePos,
                   applyPC, applyActive, quiesceRequested, health, fatalSeen,
                   appliedAfterFatal, appliedAfterClose,
                   releasedWithoutOutcome, waiter, validationErrSeen,
                   ckptDeferredSeen, everFatal>>

-----------------------------------------------------------------------------
Next ==
    \/ ReserveBudget
    \/ StageRecord
    \/ StageFailRelease
    \/ EnvAdvanceCommit
    \/ EnvPersistCommit
    \/ EnvFence
    \/ EnvUnfence
    \/ EnvTruncate
    \/ EnvReset
    \/ ApplyPublishOutcome
    \/ ApplyCompleteHead
    \/ ApplyCompleteBatch
    \/ ApplyStartPartial
    \/ ApplyAcquireLock
    \/ ApplyFinishPartial
    \/ ApplyRetryTransient
    \/ ApplyNeedPersistedCommit
    \/ RuntimePersistAndSpill
    \/ ApplyFatalError
    \/ ReadValidationError
    \/ CheckpointComplete
    \/ CheckpointDeferred
    \/ QuiesceStart
    \/ QuiesceDrainDone
    \/ QuiesceAcquireLock
    \/ CloseEngine

\* Quiescent is TRUE when no apply call runs, no caller owns a budget
\* reservation, and nothing owns applyLock.
Quiescent ==
    /\ applyPC = "idle"
    /\ ~applyActive
    /\ applyLockHolder = "none"
    /\ ~pendingReserve

\* Finished is TRUE after Engine.Close in a quiescent shard.  a closed engine
\* takes no more steps.  staged records stay in the WAL for the next process
\* to replay.
Finished ==
    /\ engineClosed
    /\ quiescePC = "done"
    /\ Quiescent

\* Done is the only step in a Finished state and changes no variable.  a state
\* with no enabled step that is not Finished fails the deadlock check.  Next
\* lists protocol steps only, so Done is not in Next.
Done ==
    /\ Finished
    /\ UNCHANGED vars

Spec == Init /\ [][Next \/ Done]_vars

PrimaryPreCommitNext ==
    \/ Next
    \/ PrimaryApplyBeforeCommit
    \/ EnvTruncateAndRebuild

PrimaryPreCommitSpec == Init /\ [][PrimaryPreCommitNext \/ Done]_vars

\* Weak fairness on every step that drains an apply call and on every quiesce
\* and close step.  nothing else is fair, so the environment can stop forever.
LivenessSpec ==
    Spec
    /\ WF_vars(ApplyAcquireLock)
    /\ WF_vars(ApplyFinishPartial)
    /\ WF_vars(RuntimePersistAndSpill)
    /\ WF_vars(QuiesceDrainDone)
    /\ WF_vars(QuiesceAcquireLock)
    /\ WF_vars(CloseEngine)

-----------------------------------------------------------------------------
\* Invariants.

\* DoneOnlyWhenStuck fails when Done is enabled in a state where another step
\* can change a variable.  if Finished is weakened to TRUE, Done hides every
\* deadlock and this invariant fails in the initial state.
DoneOnlyWhenStuck ==
    ENABLED Done => ~ENABLED (Next /\ vars' /= vars)

LSNOrderInv ==
    LSNOrder(lsnK, lsnP, lsnC, lsnS, lsnS, lsnA, 0, 0)

HeadStaysUntilApplied ==
    (lsnA < lsnS) =>
        /\ Len(staged) > 0
        /\ Head(staged).id.lsn = lsnA + 1

AppliedIsCompletePrefix ==
    /\ lsnA <= lsnC
    /\ (partialApplyLSN = 0 => engineMap = FoldCommitted(wal, lsnA))
    /\ (partialApplyLSN > 0 =>
            /\ lsnA < partialApplyLSN
            /\ partialApplyLSN <= lsnS
            /\ Len(staged) > 0
            /\ Head(staged).id.lsn = partialApplyLSN)
    /\ (resumePos > 0 => partialApplyLSN > 0 /\ partialApplyLSN <= lsnS)

OutcomeBeforeRelease ==
    ~releasedWithoutOutcome

OutcomeMatchesStagedIdentity ==
    (waiter.active /\ waiter.deliveredID /= NoID) =>
        waiter.deliveredID = waiter.expectedID

CheckpointNeverPassesPartialApply ==
    /\ lsnK <= lsnA
    /\ (partialApplyLSN > 0 => lsnK < partialApplyLSN)
    /\ ckptMap = FoldCommitted(wal, lsnK)
    /\ \A k \in Keys : ckptMap[k] /= PartialVal

\* engine memory equals the WAL prefix up to A.  after a truncate, no record
\* that the truncate discarded is left in engine memory.
EngineHasNoTruncatedRecord ==
    partialApplyLSN = 0 => engineMap = FoldCommitted(wal, lsnA)

BudgetConservation ==
    /\ budgetUsed >= 0
    /\ budgetUsed <= MaxBudget
    /\ budgetUsed = Len(staged) + (IF pendingReserve THEN 1 ELSE 0)

HealthLatchOnlyOnFatal ==
    (health = "unhealthy") => fatalSeen

\* Fatal health latch survives EnvReset and checkpoint/reclaim
\* (clearing occurs only at install completion in ShardInstall.tla).
FatalHealthSurvivesReset ==
    everFatal => (health = "unhealthy" /\ fatalSeen)

FatalStopsApply ==
    /\ ~appliedAfterFatal
    /\ (fatalSeen => ~applyActive)

NoApplyAfterEngineClose ==
    /\ ~appliedAfterClose
    /\ ~(engineClosed /\ (applyActive \/ applyPC /= "idle"))

RecordLeavesOnlyWhenAppliedTruncatedOrReset ==
    /\ Len(staged) = lsnS - lsnA
    /\ \A i \in 1..Len(staged) : staged[i].id.lsn = lsnA + i

-----------------------------------------------------------------------------
\* Liveness.

\* Every quiesce request ends with a closed engine.  if quiesce takes applyLock
\* before apply drains, an apply call that waits for applyLock never returns
\* and Engine.Close never runs.
QuiesceCompletes ==
    quiesceRequested ~> engineClosed

=============================================================================
