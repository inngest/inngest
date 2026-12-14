------------------------------ MODULE ShardLSN ------------------------------
(*
 * Shared LSN definitions for the statestore shard runtime TLA+ models
 * (ShardCommit, ShardApply, ShardInstall) and engine pipeline specs
 * (KVPipeline, QueuePipeline, IdemPipeline, RunPipeline).
 *
 * Pure definitions only: no VARIABLES, no CONSTANTS, no Next.
 *
 * Watermark vocabulary (see pkg/experimental/statestore/shard/doc.go):
 *   S - Staged:        highest LSN assigned by the WAL to the shard
 *   D - Durable:       highest LSN in a local fsync
 *   Q - Quorum commit: highest LSN decided as committed by the primary's
 *                      replicator (Q_decided; C is published before Q_published
 *                      wakes waiters, while preserving C <= Q_decided <= D)
 *   C - Committed:     store commit point
 *   A - Applied:       highest LSN with complete engine application
 *   P - Persisted:     highest committed LSN held by a synced WAL batch or wal.ckpt
 *   K - Checkpoint:    engine state outside the WAL is complete up to K
 *   R - Replay start:  durable WAL checkpoint in wal.ckpt (used by recovery)
 *   F - Reclaim floor: in-memory lowest LSN still needed in WAL (lowered by live pins)
 *
 * Cross-directory sharing: cluster/spec/ and queue/spec/ reference this module
 * via relative symlinks to ../../shard/spec/ShardLSN.tla (no generated copies).
 *)
EXTENDS Naturals

MinLSN(a, b) == IF a <= b THEN a ELSE b
MaxLSN(a, b) == IF a >= b THEN a ELSE b

\* Identity of a staged record.  LSN alone is insufficient because truncation
\* allows a new term to reuse the same LSN.
StagedRecordID(term, lsn, stageGen) ==
    [term |-> term, lsn |-> lsn, stageGen |-> stageGen]

\* Permitted watermark ordering for non-buffered primaries and all followers:
\*   K <= P <= C <= D <= S
\*   K <= A <= C
\*   R <= K + 1 and F <= K + 1
LSNOrder(K, P, C, D, S, A, R, F) ==
    /\ K <= P
    /\ P <= C
    /\ C <= D
    /\ D <= S
    /\ K <= A
    /\ A <= C
    /\ R <= K + 1
    /\ F <= K + 1

\* Permitted watermark ordering for RF>=2 buffered primaries (WALDelay > 0,
\* !IsAutoSync), matching Watermarks.CheckLSNOrder() in shard/watermarks.go:
\*   K <= P <= C <= S, P <= D <= S (nothing outside WAL exceeds local D),
\*   K <= A <= C, R <= K + 1, F <= K + 1.
BufferedPrimaryLSNOrder(K, P, C, D, S, A, R, F) ==
    /\ K <= P
    /\ P <= C
    /\ P <= D
    /\ C <= S
    /\ D <= S
    /\ K <= A
    /\ A <= C
    /\ R <= K + 1
    /\ F <= K + 1

\* Unified watermark ordering parameterized by bufferedPrimary (FALSE on all
\* followers and non-buffered primaries; TRUE only on RF>=2 buffered primaries).
LSNOrderWithBuffered(K, P, C, D, S, A, R, F, bufferedPrimary) ==
    IF bufferedPrimary
    THEN BufferedPrimaryLSNOrder(K, P, C, D, S, A, R, F)
    ELSE LSNOrder(K, P, C, D, S, A, R, F)

\* Additional primary ordering constraint (non-buffered): C <= Q <= D.
PrimaryQuorumOrder(C, Q, D) ==
    /\ C <= Q
    /\ Q <= D

\* Additional primary ordering constraint with buffered primary WAL support:
\*   bufferedPrimary = FALSE: C <= Q <= D
\*   bufferedPrimary = TRUE:  C <= Q <= S and C <= MaxLSN(D, peerDurable)
\*     (every committed record above local D is held durably on the quorum peer,
\*      so primary crash before local fsync cannot lose an acknowledged write).
PrimaryQuorumOrderWithBuffered(C, Q, D, S, peerDurable, bufferedPrimary) ==
    /\ C <= Q
    /\ IF bufferedPrimary
       THEN /\ Q <= S
            /\ C <= MaxLSN(D, peerDurable)
       ELSE Q <= D

\* Recovery step 2 initial commit point formula:
\*   C = min(max(WAL commit, P, K, R - 1 when R > 0), D)
InitialRecoveryCommit(walCommit, P, K, R, D) ==
    LET rBound == IF R > 0 THEN R - 1 ELSE 0
        m1     == MaxLSN(walCommit, P)
        m2     == MaxLSN(K, rBound)
    IN  MinLSN(MaxLSN(m1, m2), D)

\* Recovery initial reclaim floor formula (Decision 2, matches InitialFloor in
\* shard/watermarks.go):
\*   R > 0 -> R
\*   R = 0 -> K + 1
ExpectedRecoveryFloor(K, R) ==
    IF R > 0 THEN R ELSE K + 1

=============================================================================
