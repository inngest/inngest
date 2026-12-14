// Package shard defines the target shared shard runtime contract for replicated
// storage engines (runs, idempotency, KV, and queue).
//
// An engine owns its data structures and the meaning of its mutations. The
// shard runtime owns replication, WAL lifecycle, commit management, snapshot
// lifecycle, and recovery.
//
// This package doc states the target contract for all four engines.  the
// current code differs from it in these ways.
//
//   - run and idempotency primaries change hot state before commit.  their
//     Applied watermark (A) can be above Committed (C).
//   - runs keep a checkpoint watermark (K) for each run, not one for the shard.
//   - KVShard.TruncateUnappliedSuffix and KVShard.TruncateWAL increment
//     stageGen but not resetGen.  code that compares resetGen to find a
//     truncate does not see a KV truncate.
//   - stageGen and resetGen are in memory only.  they start at 0 each time a
//     shard opens.
//
// # Lifecycle Contract
//
// Every mutation on every engine follows one order:
//
//	Validate -> Prepare -> Stage WAL -> Replicate -> Commit -> Apply -> Persist / checkpoint
//
// Responsibilities split cleanly between engine and runtime:
//
//   - Validate and Prepare are engine code. They do not change state that a
//     reader or a snapshot can observe.
//   - Stage, Replicate, and Commit are runtime code.
//   - Apply is engine code. The runtime notifies the engine of the commit
//     point, and the engine applies a bounded prefix of committed records in
//     LSN order. Apply is deterministic and publishes each waiting caller's
//     result.
//   - Persist and checkpoint are engine code. The runtime decides when they
//     run and supplies the upper LSN bound.
//
// # LSN Definitions
//
// Every engine and replica role uses the same LSN watermarks:
//
//   - S (Staged): highest LSN that the WAL assigned to the shard.  a crash
//     loses the staged records above D.  a truncation drops an uncommitted
//     suffix.  a snapshot install sets S to the snapshot LSN with
//     RecShardReset.
//   - D (Durable): Highest LSN in a local fsync.
//   - Q (Quorum commit): Highest LSN that the primary's replicator has
//     committed (see Commit Rule). In implementation, distinguish Q_decided
//     (the new quorum commit computed under Replicator.mu before calling
//     OnCommitted) from Q_published (Replicator.committedLSN, stored after
//     OnCommitted publishes C and before commit waiters wake). Unless noted,
//     Q in watermark orderings refers to Q_decided.
//   - C (Committed): The commit point that the store keeps. On a primary it
//     follows Q. On a follower it is min(leader commit, verified local
//     durable).
//   - A (Applied): Highest LSN for which engine application is complete. For
//     KV it is not the point where reads observe committed writes.
//   - P (Persisted): Highest committed LSN held by a synced WAL batch or
//     wal.ckpt.
//   - K (Checkpoint): Engine state outside the WAL is complete up to this LSN.
//   - R (Replay start): Durable. The WAL checkpoint of the shard in wal.ckpt.
//     Records below R can be gone.
//   - F (Reclaim floor): In memory. Lowest LSN the shard still needs in the
//     WAL. A live pin can lower F.
//
// R and F are distinct values. F decides which WAL segments a reclaim pass can
// delete now; R is what a restart can read from disk. Recovery uses R and
// never F.
//
// # Commit Rule and Persisted Commit
//
// Quorum commit Q obeys all of the following:
//
//   - Q is the lowest of the replication head, the local durable LSN (D), and
//     the acked durable LSN of every peer that is in sync or marked as
//     expanding in the cluster table.
//   - Q does not move below the term barrier LSN.
//   - Q does not move when the primary lease check fails.
//   - During promotion, Q_decided is not forwarded to the store until the term
//     is confirmed and pending records are drained (commitForwardEnabled), so
//     C <= Q_decided.
//   - Publication order: Replicator computes Q_decided under Replicator.mu,
//     publishes the store commit point C (via OnCommitted, where C <= Q_decided
//     <= D), then stores Q_published = Q_decided into Replicator.committedLSN
//     and wakes commit waiters. Waiters therefore never wake before C covers
//     Q_published, without violating C <= Q_decided <= D.
//
// A synced WAL batch can carry persisted commit P. PersistCommittedLSN
// does no I/O when a synced batch or wal.ckpt already covers the target LSN;
// the runtime never adds a wal.ckpt write where a synced batch already carries
// the commit point.
//
// # Permitted Relationships
//
// these relationships apply to every engine and every replica role, except
// for the differences listed at the top of this file.
//
//	K <= P <= C <= D <= S        (followers and non-buffered primaries; on primary: C <= Q <= D)
//	K <= P <= D <= S, P <= C <= S (buffered group-commit primary: T_wal > 0, RF >= 2, !IsAutoSync; C <= Q <= S)
//	K <= A <= C
//	R <= K + 1 and F <= K + 1    (with F at or below every live pin; F == 0 when !WALRegistered)
//
// Engine-specific and role-specific constraints:
//
//   - Buffered primary WAL (T_wal > 0, RF >= 2, !IsAutoSync): follower fsyncs
//     provide quorum durability while the primary's local WAL flushes on its
//     timer, so C and Q may lead D up to S. Nothing written outside the WAL may
//     exceed D (P <= D and K <= P <= D), and leaving buffered mode (deposition,
//     hook detach, fence) flushes local WAL so C <= D holds immediately.
//   - ForgetShard (Decision 2): forgetting a shard from the shared WAL
//     coordinator clears ONLY F = 0 and WALRegistered = false so sealed WAL
//     segments can be reclaimed, while preserving on-disk P and R in wal.ckpt.
//   - KV: A <= P, because apply writes to Pebble, which lives outside the WAL.
//   - Runs and queue: no cold block, spill, or checkpoint contains an LSN above P.
//   - Follower: C is never above the leader's Q, and never above the verified
//     local durable LSN.
//   - Fenced and truncation: a fence removes no staged record.  S decreases
//     only by a crash, a snapshot install, or a truncation.  a crash loses the
//     staged records above D.  a snapshot install sets the watermarks to the
//     snapshot LSN with RecShardReset and increments stageGen and resetGen.
//     the truncation anchor is at or above max(C, P, A, K).  the WAL refuses a
//     truncate below the persisted commit with wal.ErrTruncateBelowCommitted.
//     a truncation does not lower C, P, A, or K.  it drops only the staged
//     records above the anchor, lowers S and D to the anchor, and clamps only
//     uncommitted in-memory watermarks above the anchor.  it increments
//     stageGen and resetGen, so a truncated StagedRecordID is never used
//     again.  only a snapshot install resets committed watermarks.
//
// # Mutation Success Contract
//
// For every engine, a successful mutation has committed, its result is
// definitive, and its effects are visible to later reads:
//
//   - Committed: C covers the staged record of the mutation.
//   - Definitive: the result cannot change. An outcome belongs to its staged
//     record by record identity (term, LSN, stage generation). The LSN alone
//     is not sufficient, because truncation lets a new term reuse the same
//     LSN.
//   - Visible: later reads observe the committed write.
//
// Where a read observes a committed write, and whether A must cover the record
// at ack time, differs by engine:
//
//	Engine             Reads observe committed write from  A at ack time
//	------------------ ----------------------------------- -----------------------------------------
//	KV                 Committed overlay                   Can lag behind C (e.g. C=2, P=0, A=0)
//	Queue, idempotency Completed apply                     A covers the record
//	Runs               Completed apply                     A covers the record, unless stage 5
//	                                                       explicitly adopts out-of-order per-sprig
//	                                                       acknowledgement (per-run visibility,
//	                                                       snapshot cut at contiguous A, K <= A,
//	                                                       idempotent replay from K through C)
//
// # Recovery Contract
//
// Recovery executes three steps in strict order:
//
//  1. Coverage. Uses durable evidence only: K from engine files, R and the
//     reset anchor from the WAL, and D from the WAL. The remaining WAL must
//     contain every record above K up to D.
//  2. Commit point. Initial C is computed by one formula:
//     C = min(max(WAL commit, P, K, R - 1 when R > 0), D).
//  3. Replay. Records above K up to C are replayed and applied. Records above
//     C up to D are durable but uncommitted; they enter the staged records
//     without being applied and stay there until a primary commits or
//     truncates them. Therefore A <= C after recovery.
//
// Coverage edge cases in step 1:
//
//   - K > D: the engine is ahead of the WAL -> quarantine.
//   - R > K + 1, or a reset anchor > K, or the first replayed record is not
//     K + 1: a prefix is missing -> wipe, reset, and latch needs-catch-up.
//   - R == 0: no checkpoint was written. It is no evidence and is never
//     interpreted as R - 1.
//   - D == 0 and the engine has data: the WAL is lost -> quarantine.
//   - K == 0 and the engine is empty: replay from the start, legal only when
//     R <= 1.
//
// # Follower and Runtime Boundary
//
// Follower is the sole owner of prefix verification (verifiedTerm,
// verifiedLSN). The follower store contract separates AppendReplicated(recs)
// from AdvanceCommit(verifiedCommitLSN) so an unverified leaderCommittedLSN is
// never passed to the store:
//
//   - AppendReplicated checks budget before WAL append. On a budget rejection
//     it touches neither WAL nor commit, wakes pressure/applier, and returns a
//     typed overload error. Otherwise it appends durably (verifying a non-zero
//     prefix hash chain) and enqueues records into Staging without advancing
//     C.
//   - AdvanceCommit caps the commit point at DurableLSN (D, or StagedLSN S on a
//     buffered group-commit primary), publishes C, records min(C, D) in WAL
//     memory so P <= D always holds, and wakes the applier and commit waiters.
//   - On a budget reject (with the WAL unchanged), Follower calls
//     AdvanceCommit(commitLimitLocked(batch)) so only the prefix already
//     verified in batch.Term can drain. On a successful append, Follower marks
//     the batch verified (requiring a non-zero PrefixHash) and calls
//     AdvanceCommit(commitLimitLocked(batch)).
//
// # Staging and Engine Rules
//
// On a primary, an engine stages through the runtime Log (Stage, Finish,
// WaitCommitted). An engine can hook stage and truncate events (for
// example KV's uncommitted per-key version chains or run pre-stage intent
// tracking).
//
// The runtime drives the engine's staged records through Staging (Admit, Add,
// SetLastLSN, SetPersistedCommitLSN, AdvanceCommit, Apply, Truncate, Bytes)
// and Engine (Staging, SpillForHeadroom, Checkpoint, Recover, WipeLocal,
// Close). Admit handles batches that interleave control
// records (reset, truncate) with engine records by splitting at control
// boundaries or inspecting structured items so records dropped by an in-batch
// truncate do not consume budget.
//
// Every Staging implementation maintains these invariants:
//
//   - No record leaves before it is completely applied. The head stays in the
//     staged queue through every retry (off-lock cold resolution, stale cold
//     cache retries, arena headroom spills, or partial-apply resume).
//   - Apply takes a bounded prefix of committed records in LSN order; the
//     engine chooses the bound (preserving multi-LSN batching and per-key
//     write merging). appliedThrough satisfies old A <= appliedThrough <= C.
//     A advances to appliedThrough and no further; when the last record of a
//     batch is partly applied, A stops before it.
//   - The mutations of one LSN reach durable engine storage in one write, or
//     the engine maintains a resume position for that record. Truncate and
//     reset clear any resume position.
//   - ApplyResult is Applied, Retry, NeedPersistedCommit, or Fatal. Retry with
//     progress (appliedThrough advanced) is normal. On NeedPersistedCommit
//     (e.g. queue ErrArenaFull), the runtime calls wal.PersistCommittedLSN,
//     pushes SetPersistedCommitLSN, calls Engine.SpillForHeadroom, and retries
//     Apply. The runtime backs off only when Apply made no progress.
//   - An outcome is published for each record that a caller waits on before
//     the record leaves Staging, matched by staged record identity (term, LSN,
//     stage generation). Records with no waiting caller need no outcome.
//
// The runtime maintains these complementary rules:
//
//   - K never passes a record that is partly applied. Engine.Checkpoint
//     returns Deferred (receiving a persistCommit callback so it can persist
//     commit inside its checkpoint cut without calling the WAL directly), and
//     the reclaim pass ends without an error and without latching health.
//   - The runtime keeps none of its locks while Apply runs. While it waits for
//     apply to stop (close, snapshot install, truncate, reset), it owns no
//     lock that Apply or a retry can acquire.
//
// # Error Classes
//
// Every error returned from engine code (apply, read, checkpoint, recover)
// falls into one of three classes decided by a single runtime function,
// Classify(err). Engines mark their errors and do not latch health themselves:
//
//   - Fatal storage (e.g. ErrColdIndexCorrupt, syscall.EIO, Pebble corruption
//     or background error): latch UnhealthyError immediately; stop apply,
//     checkpoint, and reclaim; never retry; never wrap as transient.
//   - Transient (e.g. ErrColdIndexDraining, ErrArenaFull,
//     errApplyColdCacheStale): bounded retry; never latch health. When the
//     retry bound expires, report the shard as stalled (which is distinct from
//     unhealthy).  CheckpointResult.Deferred is not in this class.  it is a
//     normal control result, listed below.
//   - Caller validation (e.g. ErrInvalidArg, ErrColdIndexInvalidArg): return
//     to the caller; never latch health; never retry.
//
// Three categories are outside this table:
//
//   - CheckpointResult.Deferred is a normal control result from
//     Engine.Checkpoint (not an error); the reclaim pass ends cleanly without
//     error and without latching health.
//   - Deterministic apply rejections (a reject that Apply produces identically
//     on every replica) are part of Outcome, not errors.
//   - ErrFenced and ErrMutationOutcomeUnknown originate in the runtime, not
//     the engine.
//
// Defaults for any error not explicitly assigned to a class:
//
//   - From Apply, Checkpoint, or Recover: fatal. The record is committed, so a
//     silent skip causes replicas to diverge.
//   - From a read: caller validation. A read never latches health unless the
//     error is explicitly in the fatal storage class by name.
package shard
