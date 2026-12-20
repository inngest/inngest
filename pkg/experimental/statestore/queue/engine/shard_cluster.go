package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type coldQuarantiner interface {
	Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error
}

type coldBlockChecker interface {
	HasBlockFiles() (bool, error)
}

type coldQuarantineMarker interface {
	HasQuarantineMarker() bool
	HasQuarantineMarkerErr() (bool, error)
	WriteQuarantineMarker() error
	RemoveQuarantineMarker() error
}

type coldIndexQuarantiner interface {
	Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error
}

type coldIndexBgErrClearer interface {
	ClearInstallBackgroundErrors()
}

type snapshotIndexTagger interface {
	snapshotIndexTag() string
}

// maxApplierTransientColdIdxRetries sets when ApplyStalled reports repeated
// index failures.  the worker keeps retrying while the index recovers.
const maxApplierTransientColdIdxRetries = 50

func mapShardErr(err error) error {
	if err == nil {
		return nil
	}
	if oe, ok := shard.IsOverload(err); ok && oe.Reason == shard.OverloadOverlayBudget && !errors.Is(err, queue.ErrOverlayFull) {
		return fmt.Errorf("%w: %w", queue.ErrOverlayFull, err)
	}
	return mapShardLogErr(err, false)
}

// ShardID returns this shard's identifier.
func (s *Shard) ShardID() uint32 { return s.shardID }

// AppliedLSN returns the latest WAL LSN applied to the active Table's DRAM.
func (s *Shard) AppliedLSN() uint64 { return s.rt.AppliedLSN() }

// WALState returns the shard's current (term, durableLSN, stagedLSN, prefixHash).
func (s *Shard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return s.rt.WALState()
}

// SetTerm updates the shard's current replication term.
func (s *Shard) SetTerm(term uint64) { s.rt.SetTerm(term) }

// SetCommittedLSN publishes the commit point without applying records.  the
// replicator owns its lock until the call returns.
func (s *Shard) SetCommittedLSN(lsn uint64) { s.rt.SetCommittedLSN(lsn) }

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *Shard) EnableCommitTracking(enabled bool) { s.rt.SetCommitTracking(enabled) }

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary queue mutation into the WAL.
func (s *Shard) SetReplicationHook(hook shard.ReplicationHook) {
	s.rt.SetReplicationHook(hook)
}

// SetReadCommitWaiter enables commit tracking when a waiter is
// installed.  removing the waiter leaves tracking enabled.
func (s *Shard) SetReadCommitWaiter(w shard.ReadCommitWaiter) {
	s.rt.SetReadCommitWaiter(w)
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *Shard) FlushWAL() error { return mapShardErr(s.rt.FlushWAL()) }

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream via shard.Runtime.
func (s *Shard) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := s.rt.AppendTermBarrier(term)
	return lsn, mapShardErr(err)
}

// Fence blocks new primary WAL staging, closes FenceCh, wakes commit waiters,
// drains in-flight WAL staging calls, flushes the WAL, and returns the durable
// (term, lastLSN, prefixHash).
func (s *Shard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	t, d, ph, fErr := s.rt.Fence()
	return t, d, ph, mapShardErr(fErr)
}

// Unfence clears the fence so primary writes may resume via shard.Runtime.
func (s *Shard) Unfence(newTerm uint64) { _ = s.rt.Unfence(newTerm) }

// UnfenceFollower clears the fenced flag for a follower while keeping primary
// writes blocked via shard.Runtime.
func (s *Shard) UnfenceFollower(newTerm uint64) { _ = s.rt.UnfenceFollower(newTerm) }

// EscalateStuckFenced requires a snapshot before the shard can reopen.  this
// lets healthy shards reclaim the shared WAL segments.
func (s *Shard) EscalateStuckFenced() (bool, error) {
	ok, err := s.rt.EscalateStuckFenced()
	return ok, mapShardErr(err)
}

// FenceCh returns a channel that is closed while the shard is fenced and
// replaced with a fresh open channel on Unfence.
func (s *Shard) FenceCh() <-chan struct{} { return s.rt.FenceCh() }

func mapShardTableErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrClosed) && !errors.Is(err, queue.ErrClosed) {
		return fmt.Errorf("%w: %w", queue.ErrClosed, err)
	}
	if (errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary) || errors.Is(err, shard.ErrNeedsCatchup)) &&
		!errors.Is(err, queue.ErrFenced) {
		return fmt.Errorf("%w: %w", queue.ErrFenced, err)
	}
	return err
}

// AcquireTable pins the shard's active Table open against concurrent snapshot
// installs and Close via shard.Runtime without allocating a callback closure.
// On nil error, callers MUST call ReleaseTable(opErr) when done.
func (s *Shard) AcquireTable() (*Table, error) {
	if s.rt.Wiping() {
		return nil, fmt.Errorf("%w: %w", queue.ErrFenced, shard.ErrFenced)
	}
	if err := s.rt.BeginEngineOp(); err != nil {
		return nil, mapShardTableErr(err)
	}
	tbl := s.adapter.Table()
	if tbl == nil {
		s.rt.EndEngineOp()
		return nil, mapShardTableErr(shard.ErrFenced)
	}
	if !s.rt.Fenced() && !s.rt.ReplicaOnly() {
		if applyErr := tbl.LastApplyError(); applyErr != nil && !isCallerValidationColdIdxErr(applyErr) {
			s.rt.EndEngineOp()
			return nil, mapShardTableErr(shard.ErrFenced)
		}
	}
	return tbl, nil
}

// ReleaseTable records any read error on shard.Runtime, unpins the Table
// acquired by AcquireTable, and maps shard lifecycle errors to queue sentinels.
func (s *Shard) ReleaseTable(opErr error) error {
	defer s.rt.EndEngineOp()
	if opErr != nil {
		s.rt.RecordReadError(opErr)
		return mapShardTableErr(opErr)
	}
	return nil
}

// WithTable runs fn against the shard's active Table while pinning the Table
// open against concurrent snapshot installs and Close via shard.Runtime.  While
// WipeForInstall is active, reads fail immediately with a transient error
// without waiting for the wipe.
func (s *Shard) WithTable(fn func(*Table) error) error {
	tbl, err := s.AcquireTable()
	if err != nil {
		return err
	}
	defer s.rt.EndEngineOp()
	fnErr := fn(tbl)
	if fnErr != nil {
		s.rt.RecordReadError(fnErr)
		return mapShardTableErr(fnErr)
	}
	return nil
}

func (s *Shard) withTablePinned(wait bool, fn func(*Table) error) error {
	if s.rt.Wiping() {
		return fmt.Errorf("%w: %w", queue.ErrFenced, shard.ErrFenced)
	}
	err := s.rt.WithEnginePinned(wait, func(shard.Engine) error {
		tbl := s.adapter.Table()
		if tbl == nil {
			return shard.ErrClosed
		}
		return fn(tbl)
	})
	return mapShardErr(err)
}

// withTablePinnedForBudget pins the active Table without fast-failing on
// Wiping() so dynamic budget updates racing with a WipeForInstall that aborts
// in WriteInstallMarker still apply to the surviving Table.
func (s *Shard) withTablePinnedForBudget(fn func(*Table) error) error {
	err := s.rt.WithEnginePinned(true, func(shard.Engine) error {
		tbl := s.adapter.Table()
		if tbl == nil {
			return shard.ErrClosed
		}
		return fn(tbl)
	})
	return mapShardErr(err)
}

// UnhealthyError returns the latched fatal storage error or WAL halt, or nil.
func (s *Shard) UnhealthyError() error { return s.rt.UnhealthyError() }

// ApplyStalled reports whether the background applier hit its consecutive
// transient retry bound without latching UnhealthyError.
func (s *Shard) ApplyStalled() bool { return s.rt.ApplyStalled() }

// HasLeaderWork reports whether this shard still has pending apply work or
// table work (queued, delayed, leased, parked, pending-finalize, overlay, or
// tracked runs) that requires periodic leader passes.  A paused table returns
// true so the pass retries; a closed or needs-catchup shard returns false.
func (s *Shard) HasLeaderWork() bool {
	if s == nil || s.rt == nil || s.rt.Closed() || s.rt.NeedsCatchup() || s.rt.Installing() {
		return false
	}
	if s.HasPendingApply() {
		return true
	}
	var has bool
	err := s.withTablePinned(false, func(tbl *Table) error {
		has = tbl.HasLeaderWork()
		return nil
	})
	if err != nil {
		if errors.Is(err, shard.ErrClosed) || errors.Is(err, queue.ErrClosed) ||
			errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, queue.ErrNeedCatchup) {
			return false
		}
		return true
	}
	return has
}

// HasMaintenanceWork reports whether this shard has active snapshot pins, cold
// items, tombstones, bulk cancel rules, deferred cold operations, pending index
// deletes, aborted epochs, or cold blocks/staging slabs requiring maintenance
// passes.  It never calls Table.Stats() or cold.Stats().
func (s *Shard) HasMaintenanceWork() bool {
	if s == nil || s.rt == nil || s.rt.Closed() || s.rt.NeedsCatchup() || s.rt.Installing() {
		return false
	}
	if s.MinActiveSnapLSN() > 0 {
		return true
	}
	var has bool
	err := s.withTablePinned(false, func(tbl *Table) error {
		has = tbl.HasMaintenanceWork()
		return nil
	})
	if err != nil {
		if errors.Is(err, shard.ErrClosed) || errors.Is(err, queue.ErrClosed) ||
			errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, queue.ErrNeedCatchup) {
			return false
		}
		return true
	}
	return has
}

// NeedsPersistedNotify reports whether the table's persistedCommitLSN lags the
// WAL's persisted commit watermark available to this shard (without calling
// Table.Stats()).
func (s *Shard) NeedsPersistedNotify(walPersisted uint64) bool {
	if s == nil || s.rt == nil || s.rt.Closed() || s.rt.Installing() || s.rt.NeedsCatchup() || s.rt.UnhealthyError() != nil {
		return false
	}
	if walPersisted == 0 {
		return false
	}
	avail := min(walPersisted, s.rt.CommittedLSN(), s.rt.DurableLSN())
	if avail == 0 {
		return false
	}
	var needs bool
	err := s.withTablePinned(false, func(tbl *Table) error {
		needs = tbl.PersistedCommitLSN() < avail
		return nil
	})
	if err != nil {
		if errors.Is(err, shard.ErrClosed) || errors.Is(err, queue.ErrClosed) ||
			errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, queue.ErrNeedCatchup) {
			return false
		}
		return true
	}
	return needs
}

// MinActiveSnapLSN returns the lowest non-zero snapshot LSN currently pinned on
// this shard, or 0 if no snapshots are pinned.
func (s *Shard) MinActiveSnapLSN() uint64 {
	s.snapPinsMu.Lock()
	defer s.snapPinsMu.Unlock()
	var minLSN uint64
	for _, pin := range s.snapPins {
		if pin.snapLSN == 0 {
			continue
		}
		if minLSN == 0 || pin.snapLSN < minLSN {
			minLSN = pin.snapLSN
		}
	}
	return minLSN
}

// HasPendingApply reports whether this shard has committed records not yet
// applied to DRAM or a retryable Table apply error awaiting retry.
func (s *Shard) HasPendingApply() bool {
	if s.rt.Closed() || s.rt.Installing() || s.rt.NeedsCatchup() || s.rt.UnhealthyError() != nil {
		return false
	}
	tbl := s.adapter.Table()
	if tbl == nil {
		return false
	}
	if applyErr := tbl.LastApplyError(); applyErr != nil && !isCallerValidationColdIdxErr(applyErr) {
		return true
	}
	return s.rt.AppliedLSN() < s.rt.CommittedLSN()
}

// NotifyPersistedCommit pushes any WAL-persisted commit watermark into Staging
// and wakes the background applier goroutine.
func (s *Shard) NotifyPersistedCommit() { s.rt.NotifyPersistedCommit() }

// HasUnpersistedCommit reports whether committed work on this shard is still
// ahead of its durably persisted WAL commit watermark (including buffered
// quorum commits waiting for local WAL durability).
func (s *Shard) HasUnpersistedCommit() bool { return s.rt.HasUnpersistedCommit() }

// SyncDurableCommitToWAL advances the WAL's in-memory commit watermark up to
// min(C, D) without performing disk I/O.
func (s *Shard) SyncDurableCommitToWAL() { s.rt.SyncDurableCommitToWAL() }

// ApplyReplicated durably appends replicated WAL records for this shard and
// advances the commit watermark.
func (s *Shard) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL via
// shard.Runtime.AppendReplicated (checking pre-WAL overlay budget) and advances
// the commit watermark up to min(leaderCommittedLSN, DurableLSN) with ZERO
// synchronous Apply work.
func (s *Shard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := s.rt.AppendReplicated(recs); err != nil {
			return mapShardErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		if err := s.advanceCommitAfterAppend(leaderCommittedLSN); err != nil {
			return err
		}
	}
	return nil
}

// StageReplicated validates recs against overlay budget, appends them to the
// WAL without waiting for fsync, and stages them into the uncommitted overlay.
func (s *Shard) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if s.rt.Closed() {
		return shard.ReplicatedStage{}, queue.ErrClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := s.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapShardErr(err)
	}
	return st, nil
}

// WaitReplicatedDurable awaits WAL fsync durability for stage without holding
// Runtime.applyMu.
func (s *Shard) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapShardErr(s.rt.WaitReplicatedDurable(stage))
}

// CompleteReplicatedWithCommit finalizes runtime watermarks after
// WaitReplicatedDurable succeeds and advances the commit watermark up to
// min(leaderCommittedLSN, DurableLSN) under stage's generation/role guard.
func (s *Shard) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := s.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapShardErr(err)
	}
	if leaderCommittedLSN > 0 && !s.deferApply {
		target := s.rt.CommittedLSN()
		for target > 0 && s.rt.AppliedLSN() < target {
			progressed, needRetry, applyErr := s.rt.StepApplyUpTo(context.Background(), target)
			if applyErr != nil {
				if shard.ClassifyEngineOp(s.adapter, applyErr) == shard.ClassFatalStorage {
					return mapShardErr(applyErr)
				}
				break
			}
			if needRetry || !progressed {
				break
			}
		}
	}
	return nil
}

func (s *Shard) advanceCommitAfterAppend(leaderCommittedLSN uint64) error {
	s.rt.AdvanceCommit(leaderCommittedLSN)
	if !s.deferApply {
		target := s.rt.CommittedLSN()
		for target > 0 && s.rt.AppliedLSN() < target {
			progressed, needRetry, applyErr := s.rt.StepApplyUpTo(context.Background(), target)
			if applyErr != nil {
				if shard.ClassifyEngineOp(s.adapter, applyErr) == shard.ClassFatalStorage {
					return mapShardErr(applyErr)
				}
				break
			}
			if needRetry || !progressed {
				break
			}
		}
	}
	return nil
}

// FlushPendingReplicated drains all committed overlay records up to
// CommittedLSN into DRAM via shard.Runtime.StepApplyUpTo.
func (s *Shard) FlushPendingReplicated() error {
	return s.flushPendingOnce(context.Background())
}

func (s *Shard) flushPendingOnce(ctx context.Context) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return coldqueue.ErrNeedsCatchup
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	target := s.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	var retriedLSN uint64
	var retriedIndex, retriedBytes int64
	for s.rt.AppliedLSN() < target {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.rt.Closed() {
			return queue.ErrClosed
		}
		if s.rt.NeedsCatchup() || s.rt.Installing() {
			return coldqueue.ErrNeedsCatchup
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return err
		}
		progressed, needRetry, err := s.rt.StepApplyUpTo(ctx, target)
		if needRetry {
			// a spill can move another claimed item to cold storage.
			// retry only for a new record, a later mutation or a larger batch.
			if tbl := s.Table(); tbl != nil && s.adapter.cold != nil && errors.Is(err, queue.ErrArenaFull) {
				next := s.rt.AppliedLSN() + 1
				index, needed := tbl.applyArenaIndex.Load(), tbl.applyArenaNeeded.Load()
				advanced := index > retriedIndex || (index == retriedIndex && needed > retriedBytes)
				if next > retriedLSN || (next == retriedLSN && advanced) {
					retriedLSN, retriedIndex, retriedBytes = next, index, needed
					continue
				}
			}
			s.rt.WakeApplier()
		}
		if err != nil || needRetry || !progressed {
			return mapShardErr(err)
		}
	}
	return nil
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// FlushPendingReplicatedContext shares one flush across callers.  canceling
// one wait must leave the flush available to the others.
func (s *Shard) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return coldqueue.ErrNeedsCatchup
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}

	target := s.rt.CommittedLSN()
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.rt.Closed() {
			return queue.ErrClosed
		}
		if s.rt.NeedsCatchup() || s.rt.Installing() {
			return coldqueue.ErrNeedsCatchup
		}
		if err := s.rt.UnhealthyError(); err != nil {
			return err
		}

		done, getErr, joined, ok := s.rt.StartOrJoinSharedFlush(func() error {
			return s.flushPendingOnce(context.Background())
		})
		if !ok {
			return queue.ErrClosed
		}

		select {
		case <-done:
			if err := getErr(); err != nil {
				return err
			}
			if s.rt.Installing() || s.rt.NeedsCatchup() {
				return coldqueue.ErrNeedsCatchup
			}
			curCommitted := s.rt.CommittedLSN()
			needTarget := min(target, curCommitted)
			if !joined || needTarget == 0 || s.rt.AppliedLSN() >= needTarget {
				return nil
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (s *Shard) resolveWALAnchor(targetLSN uint64) (term uint64, hash uint64, err error) {
	if targetLSN == 0 || s.wal == nil {
		return 0, 0, nil
	}
	if st, ok := s.wal.ShardState(s.shardID); ok && st.DurableLSN == targetLSN {
		return st.LastTerm, st.PrefixHash, nil
	}
	if anc, ok := s.wal.ShardResetAnchor(s.shardID); ok && anc.LSN == targetLSN {
		return anc.Term, anc.PrefixHash, nil
	}
	found := false
	err = s.wal.ReplayShardRange(s.shardID, targetLSN, targetLSN, func(rec wal.Record) error {
		if rec.LSN == targetLSN {
			term = rec.Term
			hash = rec.PrefixHash
			found = true
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if !found {
		term = s.rt.Term()
	}
	return term, hash, nil
}

// TruncateWAL resolves the anchor at targetLSN and truncates uncommitted WAL
// and overlay records via shard.Runtime.Truncate. Requires the shard to be
// fenced.
func (s *Shard) TruncateWAL(targetLSN uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if !s.rt.Fenced() {
		return queue.ErrNotFenced
	}
	targetTerm, targetHash, err := s.resolveWALAnchor(targetLSN)
	if err != nil {
		return err
	}
	return s.TruncateWALAnchor(targetTerm, targetLSN, targetHash)
}

// TruncateWALAnchor durably appends a RecShardTruncate at (targetTerm,
// targetLSN, targetHash) and truncates uncommitted overlay records via
// shard.Runtime.Truncate. Requires the shard to be fenced.
func (s *Shard) TruncateWALAnchor(targetTerm, targetLSN, targetHash uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if !s.rt.Fenced() {
		return queue.ErrNotFenced
	}
	err := s.rt.Truncate(targetTerm, targetLSN, targetHash)
	if err != nil {
		if errors.Is(err, shard.ErrFenced) {
			return fmt.Errorf("%w: %w", queue.ErrNotFenced, err)
		}
		return mapShardErr(err)
	}
	return nil
}

// TruncateUnappliedSuffix durably appends a RecShardTruncate at (anchorTerm,
// anchorLSN, anchorHash) and drops uncommitted overlay records via
// shard.Runtime.Truncate. Primary writes must be blocked (fenced or follower).
func (s *Shard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if !s.rt.Fenced() && !s.rt.ReplicaOnly() {
		return queue.ErrNotFenced
	}
	err := s.rt.Truncate(anchorTerm, anchorLSN, anchorHash)
	if err != nil {
		if errors.Is(err, wal.ErrTruncateBelowCommitted) {
			return fmt.Errorf("%w: %w", queue.ErrSuffixAlreadyApplied, err)
		}
		if errors.Is(err, shard.ErrFenced) {
			return fmt.Errorf("%w: %w", queue.ErrNotFenced, err)
		}
		return mapShardErr(err)
	}
	return nil
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN without
// touching committed DRAM or cold storage. Refuses maxLSN below the
// committed/applied/persisted/checkpoint/cold floor wrapping both
// queue.ErrNeedCatchup and wal.ErrTruncateBelowCommitted.
func (s *Shard) RebuildFromWAL(maxLSN uint64) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	s.rt.PauseAndDrainApply()
	defer s.rt.ResumeApply()

	minAllowed := max(
		s.rt.CommittedLSN(),
		s.rt.AppliedLSN(),
		s.rt.PersistedCommittedLSN(),
		s.rt.CheckpointLSN(),
		s.adapter.Staging().MinNonTruncatableLSN(),
		s.adapter.MaxPersistedLSN(),
	)
	if s.wal != nil {
		minAllowed = max(minAllowed, s.wal.CommittedLSN(s.shardID), s.wal.PersistedCommittedLSN(s.shardID))
	}
	if maxLSN < minAllowed {
		return fmt.Errorf("%w: %w: shard %d rebuild maxLSN %d < committed/cold %d",
			queue.ErrNeedCatchup, wal.ErrTruncateBelowCommitted, s.shardID, maxLSN, minAllowed)
	}
	return mapShardErr(s.rt.RollbackOverlayOrCatchup(maxLSN))
}

func (s *Shard) persistForCheckpointCut(applied uint64) (uint64, error) {
	if s.rt.Closed() {
		return 0, queue.ErrClosed
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return 0, coldqueue.ErrNeedsCatchup
	}
	if err := s.rt.PersistCommit(applied); err != nil {
		return 0, mapShardErr(err)
	}
	return s.rt.PersistedCommittedLSN(), nil
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted in
// wal.ckpt, applied to DRAM, and durably captured in a 0x13 checkpoint.
func (s *Shard) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if s.rt.NeedsCatchup() || s.rt.Installing() {
		return coldqueue.ErrNeedsCatchup
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}

	if snapLSN > 0 {
		committed := s.rt.CommittedLSN()
		if snapLSN > committed {
			return fmt.Errorf("%w: flush snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, snapLSN, committed)
		}
		if s.wal != nil && snapLSN > s.rt.DurableLSN() {
			// Under WALDelay > 0 at RF>=2, a record can quorum-commit via peers
			// while still buffered in the primary's local WAL. Sync it before
			// failing on DurableLSN.
			if err := s.rt.FlushWAL(); err != nil {
				return mapShardErr(err)
			}
			if durable := s.rt.DurableLSN(); snapLSN > durable {
				return fmt.Errorf("%w: flush snap lsn %d > durable lsn %d", coldqueue.ErrSnapshotTooNew, snapLSN, durable)
			}
		}
		if err := s.rt.PersistCommitAndApply(ctx, snapLSN); err != nil {
			return mapShardErr(err)
		}
	}

	if s.cold == nil {
		return nil
	}

	ckptLSN, err := s.rt.Checkpoint(ctx, true)
	if err != nil {
		return mapShardErr(err)
	}
	if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > ckptLSN {
		ckptLSN = ck.CheckpointLSN
	}
	if ckptLSN >= snapLSN && s.cold.MaxPersistedLSN() <= ckptLSN {
		return nil
	}

	// Second cut attempt under continuous writers so any concurrent spill is captured.
	ckptLSN2, err := s.rt.Checkpoint(ctx, true)
	if err != nil {
		return mapShardErr(err)
	}
	ckptLSN = max(ckptLSN, ckptLSN2)
	if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > ckptLSN {
		ckptLSN = ck.CheckpointLSN
	}
	if ckptLSN < snapLSN {
		return fmt.Errorf("%w: flush checkpoint lsn %d < requested snap lsn %d", coldqueue.ErrSnapshotTooNew, ckptLSN, snapLSN)
	}
	return nil
}
