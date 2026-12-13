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

\* Permitted watermark ordering for every engine and every replica role:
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

\* Additional primary ordering constraint: C <= Q <= D.
PrimaryQuorumOrder(C, Q, D) ==
    /\ C <= Q
    /\ Q <= D

\* Recovery step 2 initial commit point formula:
\*   C = min(max(WAL commit, P, K, R - 1 when R > 0), D)
InitialRecoveryCommit(walCommit, P, K, R, D) ==
    LET rBound == IF R > 0 THEN R - 1 ELSE 0
        m1     == MaxLSN(walCommit, P)
        m2     == MaxLSN(K, rBound)
    IN  MinLSN(MaxLSN(m1, m2), D)

=============================================================================
