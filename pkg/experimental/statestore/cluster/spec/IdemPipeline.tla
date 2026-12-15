---------------------------- MODULE IdemPipeline ----------------------------
(*
 * Stage 4 Idempotency shard pipeline on the shared shard runtime LSN vocabulary
 * (ShardLSN.tla).
 *
 * Models the primary and follower lifecycle of one tracked idempotency key
 * across ListStaging (shard/list_staging.go), IdemStore stripes (committed
 * entries only), durable checkpoint/snapshot, WAL reclamation, fencing,
 * truncation, crash recovery, and snapshot catchup install.
 *
 * Key Stage 4 semantics modeled here:
 *   1. Resolved WAL mutations: Claim and TombstoneWithRunID compute resolved
 *      (op, runID, exp) payloads on the primary and stage them in WAL +
 *      ListStaging. Apply is deterministic so every replica evaluating the same
 *      committed WAL prefix produces the identical stripe state (Eval).
 *   2. Committed-only stripes: stripes hold applied (committed) entries only;
 *      uncommitted staged mutations stay in ListStaging until AdvanceCommit +
 *      ApplyCommitted.
 *   3. Per-key in-flight serialization gate on the primary: a primary write
 *      acquires keyGate before reading stripe state and holds keyGate until its
 *      staged record is applied (visible in stripes) or truncated — even if the
 *      caller cancels its context while waiting.
 *   4. Same-key decision rules (matching cluster/idem_shard.go):
 *      - Active unexpired claim or tombstone blocks new Claim mutations.
 *      - Expired entry (now >= exp) may be re-claimed with a new runID and exp.
 *      - TombstoneWithRunID enforces strict runID owner matching on any active
 *        unexpired entry and NEVER extends an existing entry's expiration time.
 *      - When no unexpired entry exists, TombstoneWithRunID writes a tombstone
 *        if origExp > now.
 *
 * Cross-directory sharing: `ShardLSN == INSTANCE ShardLSN` loads
 * `cluster/spec/ShardLSN.tla -> ../../shard/spec/ShardLSN.tla`.
 *
 * ShardLSN watermark mapping:
 *   K = ckptLSN        P = persistedCommit   C = commitLSN
 *   D = S = Len(wal)   A = appliedLSN        R = F = walCkpt
 *
 * Run with everystate:
 *   everystate -workers auto -deadlock -config IdemPipeline.cfg IdemPipeline.tla
 *)
EXTENDS Naturals, Sequences, FiniteSets

ShardLSN == INSTANCE ShardLSN

CONSTANTS
  MaxLSN,
  MaxTime,
  BugConcurrentClaimRace,               \* Claim ignores keyGate and races with an in-flight staged mutation
  BugTombstoneExtendsExpiry,            \* TombstoneWithRunID extends expiry past an active entry's exp
  BugTombstoneWrongOwner,               \* TombstoneWithRunID overwrites an active entry owned by another runID
  BugApplyUncommitted,                  \* ApplyCommitted reads staged records above commitLSN into stripes
  BugCancelReleasesKeyGateBeforeCommit, \* Caller cancellation releases keyGate before commit/apply or truncate
  BugTruncateBelowCommitted,            \* Truncate accepts a target below commitLSN / persistedCommit
  BugSkipInstallVerifyCut,              \* N13 bug: VerifyInstallCut skips snapshot LSN vs manifest snapLSN check
  BugSkipInstallPrefixHash              \* N13 bug: VerifyInstallCut skips non-zero matching PrefixHash check

VARIABLES
  wal,
  staging,
  commitLSN,
  persistedCommit,
  appliedLSN,
  ckptLSN,
  walCkpt,
  stripe,
  disk,
  snap,
  now,
  fenced,
  role,
  needsCatchup,
  keyGate,
  installState

vars == <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
          walCkpt, stripe, disk, snap, now, fenced, role, needsCatchup,
          keyGate, installState>>

LSNs == 1..MaxLSN
RunIDs == 1..2
Exps == 2..(MaxTime + 1)

NoRec == [op |-> "none", runID |-> 0, exp |-> 0, now |-> 0]
EmptyEntry == [present |-> FALSE, runID |-> 0, exp |-> 0, tomb |-> FALSE, lsn |-> 0]
EmptyDisk == [lsn |-> 0, entry |-> EmptyEntry]
\* PrefixHash(log) is the WAL prefix hash of the records in log.  the spec
\* uses the record sequence as the hash, so two histories that differ in any
\* record have different hashes.  <<>> is the zero hash (no PrefixHash).
PrefixHash(log) == log

\* ForkedPrefixHash(h) is the hash of a history that has the same length as h
\* but a different last record: the same op by the other run ID, as written by
\* a deposed primary at the same LSN.
ForkedPrefixHash(h) ==
  [h EXCEPT ![Len(h)] = [@ EXCEPT !.runID = 3 - @]]

EmptySnap == [valid |-> FALSE, lsn |-> 0, prefixHash |-> PrefixHash(<<>>), entry |-> EmptyEntry, log |-> <<>>]
EmptyStaging == [i \in LSNs |-> NoRec]
IdleGate == [held |-> FALSE, lsn |-> 0, canceled |-> FALSE]
IdleInstall == [
  phase              |-> "idle",
  manifestLSN        |-> 0,
  manifestPrefixHash |-> PrefixHash(<<>>),
  snapLSN            |-> 0,
  snapPrefixHash     |-> PrefixHash(<<>>),
  cutVerified        |-> FALSE,
  prefixHashVerified |-> FALSE
]

InstallCutMatches ==
  installState.snapLSN = installState.manifestLSN

InstallPrefixHashMatches ==
  installState.manifestLSN = 0
  \/ (installState.manifestPrefixHash # PrefixHash(<<>>)
      /\ installState.snapPrefixHash = installState.manifestPrefixHash)

\* Deterministic apply of one resolved WAL record at lsn onto stripe entry e.
ApplyRec(e, r, lsn) ==
  CASE r.op = "Claim" ->
         [present |-> TRUE, runID |-> r.runID, exp |-> r.exp, tomb |-> FALSE, lsn |-> lsn]
    [] r.op = "Tombstone" ->
         [present |-> TRUE, runID |-> r.runID, exp |-> r.exp, tomb |-> TRUE, lsn |-> lsn]
    [] OTHER -> e

RECURSIVE Fold(_, _, _, _)
Fold(f, i, n, e) ==
  IF i > n THEN e ELSE Fold(f, i + 1, n, ApplyRec(e, f[i], i))

\* Pure deterministic evaluation of committed WAL prefix 1..n.
Eval(log, n) == Fold(log, 1, ShardLSN!MinLSN(n, Len(log)), EmptyEntry)

OpenPrimary == ~fenced /\ role = "primary" /\ ~needsCatchup
OpenFollower == ~fenced /\ role = "follower" /\ ~needsCatchup
Usable == ~needsCatchup

Init ==
  /\ wal = <<>>
  /\ staging = EmptyStaging
  /\ commitLSN = 0
  /\ persistedCommit = 0
  /\ appliedLSN = 0
  /\ ckptLSN = 0
  /\ walCkpt = 1
  /\ stripe = EmptyEntry
  /\ disk = EmptyDisk
  /\ snap = EmptySnap
  /\ now = 1
  /\ fenced = FALSE
  /\ role = "primary"
  /\ needsCatchup = FALSE
  /\ keyGate = IdleGate
  /\ installState = IdleInstall

-----------------------------------------------------------------------------
\* Primary Claim and TombstoneWithRunID (Stage 4.1).

\* Primary acquires keyGate, reads committed stripe state, stages a resolved
\* Claim record into WAL + ListStaging, and holds keyGate until apply or truncate.
PrimaryStageClaim ==
  /\ OpenPrimary
  /\ Len(wal) < MaxLSN
  /\ (~keyGate.held \/ BugConcurrentClaimRace)
  /\ (~stripe.present \/ now >= stripe.exp)
  /\ \E runID \in RunIDs :
       LET lsn == Len(wal) + 1
           rec == [op |-> "Claim", runID |-> runID, exp |-> now + 1, now |-> now]
       IN
       /\ wal' = Append(wal, rec)
       /\ staging' = [staging EXCEPT ![lsn] = rec]
       /\ keyGate' = [held |-> TRUE, lsn |-> lsn, canceled |-> FALSE]
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, ckptLSN, walCkpt,
                 stripe, disk, snap, now, fenced, role, needsCatchup, installState>>

\* Primary acquires keyGate, reads committed stripe state, checks strict owner
\* matching and non-extending expiry, stages a resolved Tombstone record, and
\* holds keyGate until apply or truncate.
PrimaryStageTombstone ==
  /\ OpenPrimary
  /\ Len(wal) < MaxLSN
  /\ ~keyGate.held
  /\ \E runID \in RunIDs, origExp \in Exps :
       LET active == stripe.present /\ now < stripe.exp
           lsn == Len(wal) + 1
       IN
       IF active THEN
         /\ (stripe.runID = runID \/ BugTombstoneWrongOwner)
         /\ LET targetExp ==
                  IF BugTombstoneExtendsExpiry
                  THEN origExp
                  ELSE ShardLSN!MinLSN(stripe.exp, origExp)
            IN
            /\ targetExp > now
            /\ ~(stripe.tomb /\ stripe.exp <= targetExp)
            /\ LET rec == [op |-> "Tombstone", runID |-> runID, exp |-> targetExp, now |-> now] IN
               /\ wal' = Append(wal, rec)
               /\ staging' = [staging EXCEPT ![lsn] = rec]
               /\ keyGate' = [held |-> TRUE, lsn |-> lsn, canceled |-> FALSE]
       ELSE
         /\ origExp > now
         /\ LET rec == [op |-> "Tombstone", runID |-> runID, exp |-> origExp, now |-> now] IN
            /\ wal' = Append(wal, rec)
            /\ staging' = [staging EXCEPT ![lsn] = rec]
            /\ keyGate' = [held |-> TRUE, lsn |-> lsn, canceled |-> FALSE]
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, ckptLSN, walCkpt,
                 stripe, disk, snap, now, fenced, role, needsCatchup, installState>>

\* A waiting primary caller cancels its context after staging.  In the intended
\* design keyGate remains held until the staged record is applied or truncated.
CallerCancel ==
  /\ OpenPrimary
  /\ keyGate.held
  /\ ~keyGate.canceled
  /\ keyGate' = IF BugCancelReleasesKeyGateBeforeCommit
                THEN IdleGate
                ELSE [keyGate EXCEPT !.canceled = TRUE]
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, fenced, role, needsCatchup, installState>>

-----------------------------------------------------------------------------
\* Follower replication append (receives resolved leader records).

\* Follower replication append (receives resolved leader records).
\* Matching idemStagingWrapper.Add, any staged LSN > appliedLSN is registered in
\* keyGate so a later promotion to primary cannot race with an unapplied suffix.
FollowerAppend ==
  /\ OpenFollower
  /\ Len(wal) < MaxLSN
  /\ LET prev == Eval(wal, Len(wal))
         active == prev.present /\ now < prev.exp
         lsn == Len(wal) + 1
     IN
     /\ ( \/ /\ ~active
             /\ \E runID \in RunIDs :
                  LET rec == [op |-> "Claim", runID |-> runID, exp |-> now + 1, now |-> now] IN
                  /\ wal' = Append(wal, rec)
                  /\ staging' = [staging EXCEPT ![lsn] = rec]
          \/ /\ active
             /\ ~prev.tomb
             /\ LET rec == [op |-> "Tombstone", runID |-> prev.runID, exp |-> prev.exp, now |-> now] IN
                /\ wal' = Append(wal, rec)
                /\ staging' = [staging EXCEPT ![lsn] = rec] )
     /\ keyGate' = [held |-> TRUE, lsn |-> lsn, canceled |-> FALSE]
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, ckptLSN, walCkpt,
                 stripe, disk, snap, now, fenced, role, needsCatchup, installState>>

-----------------------------------------------------------------------------
\* Commit, persist commit, and apply from ListStaging into committed-only stripes.

AdvanceCommit ==
  /\ Usable
  /\ commitLSN < Len(wal)
  /\ commitLSN' = commitLSN + 1
  /\ UNCHANGED <<wal, staging, persistedCommit, appliedLSN, ckptLSN, walCkpt,
                 stripe, disk, snap, now, fenced, role, needsCatchup, keyGate, installState>>

PersistCommit ==
  /\ Usable
  /\ persistedCommit < commitLSN
  /\ persistedCommit' = commitLSN
  /\ UNCHANGED <<wal, staging, commitLSN, appliedLSN, ckptLSN, walCkpt,
                 stripe, disk, snap, now, fenced, role, needsCatchup, keyGate, installState>>

ApplyLimit ==
  IF BugApplyUncommitted THEN Len(wal) ELSE ShardLSN!MinLSN(commitLSN, Len(wal))

\* Apply a bounded contiguous prefix from ListStaging into committed-only stripes,
\* pop the applied entries, and release keyGate once its staged LSN is visible.
ApplyCommitted ==
  /\ Usable
  /\ appliedLSN < ApplyLimit
  /\ \E nextA \in (appliedLSN + 1)..ApplyLimit :
       /\ stripe' = Fold(staging, appliedLSN + 1, nextA, stripe)
       /\ staging' = [i \in LSNs |-> IF i <= nextA THEN NoRec ELSE staging[i]]
       /\ appliedLSN' = nextA
       /\ keyGate' = IF keyGate.held /\ nextA >= keyGate.lsn
                     THEN IdleGate
                     ELSE keyGate
  /\ UNCHANGED <<wal, commitLSN, persistedCommit, ckptLSN, walCkpt, disk,
                 snap, now, fenced, role, needsCatchup, installState>>

-----------------------------------------------------------------------------
\* Checkpoint, WAL reclaim, snapshot export, and wall clock.

\* Durable checkpoint saves committed stripe state when appliedLSN <= persistedCommit
\* so K <= P and K <= A always hold.
Checkpoint ==
  /\ Usable
  /\ appliedLSN > ckptLSN
  /\ appliedLSN <= persistedCommit
  /\ ckptLSN' = appliedLSN
  /\ disk' = [lsn |-> appliedLSN, entry |-> stripe]
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, walCkpt,
                 stripe, snap, now, fenced, role, needsCatchup, keyGate, installState>>

ReclaimWAL ==
  /\ ~fenced /\ Usable
  /\ ckptLSN + 1 > walCkpt
  /\ walCkpt' = ckptLSN + 1
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 stripe, disk, snap, now, fenced, role, needsCatchup, keyGate, installState>>

ExportSnapshot ==
  /\ ~fenced /\ Usable
  /\ ckptLSN > 0
  /\ (~snap.valid \/ snap.lsn < ckptLSN)
  /\ snap' = [valid |-> TRUE, lsn |-> ckptLSN, prefixHash |-> PrefixHash(SubSeq(wal, 1, ckptLSN)),
              entry |-> disk.entry, log |-> SubSeq(wal, 1, ckptLSN)]
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, now, fenced, role, needsCatchup, keyGate,
                 installState>>

AdvanceClock ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, fenced, role, needsCatchup, keyGate, installState>>

-----------------------------------------------------------------------------
\* Fencing, truncation, crash recovery, and snapshot catchup install.

Fence ==
  /\ ~fenced /\ Usable
  /\ fenced' = TRUE
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, role, needsCatchup, keyGate, installState>>

\* Unfencing as primary may occur with an uncommitted/unapplied WAL suffix still
\* staged (e.g., after crash recovery or follower promotion); keyGate populated
\* by idemStagingWrapper.Add serializes new primary writes until that suffix is
\* applied or truncated.
UnfencePrimary ==
  /\ fenced /\ Usable
  /\ fenced' = FALSE
  /\ role' = "primary"
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, needsCatchup, keyGate, installState>>

UnfenceFollower ==
  /\ fenced /\ Usable
  /\ fenced' = FALSE
  /\ role' = "follower"
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, needsCatchup, keyGate, installState>>

\* Truncate discards uncommitted WAL and ListStaging entries above target and
\* releases keyGate if its staged record was truncated.
Truncate ==
  /\ fenced /\ Usable
  /\ Len(wal) > 0
  /\ LET minAllowed == ShardLSN!MaxLSN(ShardLSN!MaxLSN(commitLSN, persistedCommit), appliedLSN) IN
     \E target \in 0..(Len(wal) - 1) :
       /\ (target >= minAllowed \/ BugTruncateBelowCommitted)
       /\ wal' = SubSeq(wal, 1, target)
       /\ staging' = [i \in LSNs |-> IF i > target THEN NoRec ELSE staging[i]]
       /\ walCkpt' = ShardLSN!MinLSN(walCkpt, target + 1)
       /\ keyGate' = IF keyGate.held /\ keyGate.lsn > target
                     THEN IF target > appliedLSN
                          THEN [held |-> TRUE, lsn |-> target, canceled |-> FALSE]
                          ELSE IdleGate
                     ELSE keyGate
  /\ UNCHANGED <<commitLSN, persistedCommit, appliedLSN, ckptLSN, stripe, disk,
                 snap, now, fenced, role, needsCatchup, installState>>

\* Crash and restart: open durable disk checkpoint at ckptLSN, compute initial
\* commit using ShardLSN!InitialRecoveryCommit, replay committed prefix into
\* stripes, retain uncommitted durable records in ListStaging AND register them
\* in keyGate (matching idemStagingWrapper.Add), and start fenced.
CrashAndRecover ==
  /\ Usable
  /\ LET initC == ShardLSN!InitialRecoveryCommit(0, persistedCommit, ckptLSN, walCkpt, Len(wal))
         from == ShardLSN!MaxLSN(ckptLSN + 1, walCkpt)
         newA == ShardLSN!MaxLSN(ckptLSN, initC)
     IN
     /\ commitLSN' = initC
     /\ appliedLSN' = newA
     /\ stripe' = Fold(wal, from, newA, disk.entry)
     /\ staging' = [i \in LSNs |->
                      IF i > newA /\ i >= walCkpt /\ i <= Len(wal)
                      THEN wal[i]
                      ELSE NoRec]
     /\ fenced' = TRUE
     /\ keyGate' = IF Len(wal) > newA
                   THEN [held |-> TRUE, lsn |-> Len(wal), canceled |-> FALSE]
                   ELSE IdleGate
  /\ UNCHANGED <<wal, persistedCommit, ckptLSN, walCkpt, disk, snap, now,
                 role, needsCatchup, installState>>

BeginInstall ==
  /\ fenced /\ Usable
  /\ needsCatchup' = TRUE
  /\ keyGate' = IdleGate
  /\ installState' = IdleInstall
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, fenced, role>>

\* StageInstallFiles opens installed snapshot files against the manifest
\* (manifestLSN = snap.lsn, manifestPrefixHash).  For non-empty snapshots, a
\* bounded fault may deliver a mismatched snapshot LSN, a missing PrefixHash
\* (manifestPrefixHash = <<>>), or files from a forked history with a
\* different PrefixHash, which VerifyInstallCut must reject.
StageInstallFiles ==
  /\ needsCatchup
  /\ installState.phase = "idle"
  /\ LET choices ==
           IF snap.lsn = 0 THEN
             {<<0, PrefixHash(<<>>), PrefixHash(<<>>)>>}
           ELSE
             {<<snap.lsn, snap.prefixHash, snap.prefixHash>>,
              <<snap.lsn - 1, snap.prefixHash, snap.prefixHash>>,
              <<snap.lsn, PrefixHash(<<>>), snap.prefixHash>>,
              <<snap.lsn, snap.prefixHash, ForkedPrefixHash(snap.prefixHash)>>}
     IN
     \E triple \in choices :
       installState' = [
         phase              |-> "staged",
         manifestLSN        |-> snap.lsn,
         manifestPrefixHash |-> triple[2],
         snapLSN            |-> triple[1],
         snapPrefixHash     |-> triple[3],
         cutVerified        |-> FALSE,
         prefixHashVerified |-> FALSE
       ]
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, fenced, role, needsCatchup,
                 keyGate>>

\* VerifyInstallCut checks BOTH installed snapshot LSN against manifest snapLSN
\* (unless BugSkipInstallVerifyCut) AND non-zero matching PrefixHash (unless
\* BugSkipInstallPrefixHash) strictly before CompleteInstall.
VerifyInstallCut ==
  /\ needsCatchup
  /\ installState.phase = "staged"
  /\ (InstallCutMatches \/ BugSkipInstallVerifyCut)
  /\ (InstallPrefixHashMatches \/ BugSkipInstallPrefixHash)
  /\ installState' = [installState EXCEPT
                        !.phase              = "verified",
                        !.cutVerified        = InstallCutMatches,
                        !.prefixHashVerified = InstallPrefixHashMatches]
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, fenced, role, needsCatchup,
                 keyGate>>

\* AbortBadInstall rejects staged snapshot files that fail cut LSN or PrefixHash
\* verification, keeping needsCatchup and fenced latched for retry.
AbortBadInstall ==
  /\ needsCatchup
  /\ installState.phase = "staged"
  /\ ( (~InstallCutMatches /\ ~BugSkipInstallVerifyCut)
       \/ (~InstallPrefixHashMatches /\ ~BugSkipInstallPrefixHash) )
  /\ installState' = IdleInstall
  /\ UNCHANGED <<wal, staging, commitLSN, persistedCommit, appliedLSN, ckptLSN,
                 walCkpt, stripe, disk, snap, now, fenced, role, needsCatchup,
                 keyGate>>

\* CompleteInstall installs the entry of the installed files, which is the
\* entry at installState.snapLSN.  it resets the watermarks to the manifest
\* snap.lsn with walCkpt = snap.lsn + 1 (empty LSN 0 when ~snap.valid).  the
\* WAL becomes the history that the PrefixHash of the installed files names.
\* in Go the RecShardReset record carries that hash and the next records
\* chain onto it.
CompleteInstall ==
  /\ needsCatchup
  /\ installState.phase = "verified"
  /\ LET entry == Eval(snap.log, installState.snapLSN) IN
     /\ stripe' = entry
     /\ disk' = [lsn |-> snap.lsn, entry |-> entry]
  /\ wal' = installState.snapPrefixHash
  /\ staging' = EmptyStaging
  /\ commitLSN' = snap.lsn
  /\ persistedCommit' = snap.lsn
  /\ appliedLSN' = snap.lsn
  /\ ckptLSN' = snap.lsn
  /\ walCkpt' = snap.lsn + 1
  /\ fenced' = FALSE
  /\ role' = "follower"
  /\ needsCatchup' = FALSE
  /\ keyGate' = IdleGate
  /\ installState' = IdleInstall
  /\ UNCHANGED <<snap, now>>

Next ==
  \/ PrimaryStageClaim
  \/ PrimaryStageTombstone
  \/ CallerCancel
  \/ FollowerAppend
  \/ AdvanceCommit
  \/ PersistCommit
  \/ ApplyCommitted
  \/ Checkpoint
  \/ ReclaimWAL
  \/ ExportSnapshot
  \/ AdvanceClock
  \/ Fence
  \/ UnfencePrimary
  \/ UnfenceFollower
  \/ Truncate
  \/ CrashAndRecover
  \/ BeginInstall
  \/ StageInstallFiles
  \/ VerifyInstallCut
  \/ AbortBadInstall
  \/ CompleteInstall

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Invariants.

\* 1. Shared shard runtime LSN ordering from ShardLSN.tla.
LSNOrderInv ==
  ~needsCatchup =>
    ShardLSN!LSNOrder(
      ckptLSN,
      persistedCommit,
      commitLSN,
      Len(wal),
      Len(wal),
      appliedLSN,
      walCkpt,
      walCkpt)

\* 2. Stripes hold committed applied entries only and match the deterministic
\*    evaluation of the committed WAL prefix; durable checkpoint matches ckptLSN.
StripesContainCommittedOnly ==
  ~needsCatchup =>
    /\ appliedLSN <= commitLSN
    /\ appliedLSN <= Len(wal)
    /\ stripe = Eval(wal, appliedLSN)
    /\ disk.lsn = ckptLSN
    /\ disk.entry = Eval(wal, ckptLSN)

\* 3. No two concurrent claims race on an active key and no claim overwrites an
\*    unexpired claim or tombstone.
NoConflictingActiveClaims ==
  \A i \in 1..Len(wal) :
    wal[i].op = "Claim" =>
      LET prev == Eval(wal, i - 1) IN
      ~prev.present \/ wal[i].now >= prev.exp

\* 4. TombstoneWithRunID never extends an active entry's expiration timestamp.
TombstoneNeverExtendsExpiry ==
  \A i \in 1..Len(wal) :
    wal[i].op = "Tombstone" =>
      LET prev == Eval(wal, i - 1) IN
      (prev.present /\ wal[i].now < prev.exp) =>
        wal[i].exp <= prev.exp

\* 5. TombstoneWithRunID enforces strict runID owner matching on active entries.
TombstoneOwnerMatchesActiveClaim ==
  \A i \in 1..Len(wal) :
    wal[i].op = "Tombstone" =>
      LET prev == Eval(wal, i - 1) IN
      (prev.present /\ wal[i].now < prev.exp) =>
        wal[i].runID = prev.runID

\* 6. Truncation never discards committed, persisted, or applied WAL records.
TruncateNeverBelowCommitted ==
  ~needsCatchup =>
    /\ Len(wal) >= commitLSN
    /\ Len(wal) >= persistedCommit
    /\ Len(wal) >= appliedLSN

\* 7. Exported snapshot equals deterministic evaluation of WAL prefix 1..snap.lsn.
SnapshotEqualsCommittedPrefix ==
  (snap.valid /\ ~needsCatchup) =>
    /\ snap.lsn <= commitLSN
    /\ snap.lsn <= Len(wal)
    /\ snap.entry = Eval(wal, snap.lsn)

\* 8. While an open primary has a staged unapplied mutation, keyGate stays held.
KeyGateProtectsStagedPrimaryWrite ==
  (OpenPrimary /\ appliedLSN < Len(wal)) =>
    keyGate.held /\ keyGate.lsn = Len(wal)

\* 9. N13: Installed snapshot LSN must match manifest snapLSN strictly before CompleteInstall.
InstallCutVerifiedBeforeComplete ==
  installState.phase = "verified" =>
    (installState.cutVerified /\ InstallCutMatches)

\* 10. N13: Non-empty snapshot install must verify non-zero matching PrefixHash before CompleteInstall.
InstallPrefixHashVerifiedBeforeComplete ==
  installState.phase = "verified" =>
    (installState.prefixHashVerified /\ InstallPrefixHashMatches)

=============================================================================
