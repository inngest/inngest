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
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ReplicationHook is invoked after staging a primary queue mutation into the
// WAL to replicate it to followers. It mirrors engine.ReplicationHook without
// importing pkg/experimental/statestore/record/engine.
type ReplicationHook interface {
	OnMutation(ctx context.Context, rec wal.Record) error
}

// LocalSyncReplicationHook is an optional extension of ReplicationHook allowing
// a replicator to overlap follower replication with the primary's local WAL
// Fdatasync while guaranteeing committedLSN never advances before waitLocal
// succeeds.
type LocalSyncReplicationHook interface {
	ReplicationHook
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// ReadCommitWaiter blocks until lsn is committed on this shard (matching
// engine.ReadCommitWaiter without importing pkg/experimental/statestore/record/engine).
type ReadCommitWaiter func(ctx context.Context, lsn uint64) error

type flushPendingWait struct {
	done chan struct{}
	err  error
}

type coldQuarantiner interface {
	Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error
}

type coldBlockChecker interface {
	HasBlockFiles() (bool, error)
}

type coldQuarantineMarker interface {
	HasQuarantineMarker() bool
	WriteQuarantineMarker() error
	RemoveQuarantineMarker() error
}

type coldIndexQuarantiner interface {
	Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error
}

type snapshotIndexTagger interface {
	snapshotIndexTag() string
}

const (
	applierMinBackoff = 5 * time.Millisecond
	applierMaxBackoff = 100 * time.Millisecond
)

// ShardID returns this shard's identifier.
func (s *Shard) ShardID() uint32 {
	return s.shardID
}

// AppliedLSN returns the latest WAL LSN applied to the active Table's DRAM.
func (s *Shard) AppliedLSN() uint64 {
	if tbl := s.table.Load(); tbl != nil {
		return tbl.AppliedLSN()
	}
	return 0
}

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *Shard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = s.term.Load()
	if s.wal == nil {
		last := s.walLastLSN.Load()
		return term, last, last, 0
	}
	st, ok := s.wal.ShardState(s.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = s.wal.ShardStagedLSN(s.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

// SetTerm updates the shard's current replication term.
func (s *Shard) SetTerm(term uint64) {
	s.term.Store(term)
}

// SetCommittedLSN monotonically advances the shard's commit watermark, records
// it in memory on the WAL, promotes volatile DRAM via Table.AdvanceCommit, and
// wakes commit waiters and (when needed) the background applier.
func (s *Shard) SetCommittedLSN(lsn uint64) {
	if lsn == 0 || s.closed.Load() || s.closing.Load() {
		return
	}
	if lsn <= s.committedLSN.Load() {
		// Even when committedLSN already reached lsn, ensure the applier is
		// woken if DRAM apply is still lagging or stuck on a transient error.
		if tbl := s.table.Load(); tbl != nil && (tbl.LastApplyError() != nil || tbl.AppliedLSN() < lsn) {
			s.NotifyPersistedCommit()
		}
		return
	}
	s.AdvanceCommit(lsn)
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *Shard) EnableCommitTracking(enabled bool) {
	s.commitTracking.Store(enabled)
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary queue mutation into the WAL.
func (s *Shard) SetReplicationHook(hook ReplicationHook) {
	s.hookMu.Lock()
	s.repHook = hook
	s.hookMu.Unlock()
}

func (s *Shard) getReplicationHook() ReplicationHook {
	s.hookMu.RLock()
	h := s.repHook
	s.hookMu.RUnlock()
	return h
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// writer waits for an uncommitted overlay record to commit. Installing a
// non-nil waiter automatically enables commit tracking.
func (s *Shard) SetReadCommitWaiter(fn ReadCommitWaiter) {
	s.waiterMu.Lock()
	s.readWaiter = fn
	s.waiterMu.Unlock()
	if fn != nil {
		s.commitTracking.Store(true)
	}
}

func (s *Shard) getReadCommitWaiter() ReadCommitWaiter {
	s.waiterMu.RLock()
	fn := s.readWaiter
	s.waiterMu.RUnlock()
	return fn
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *Shard) FlushWAL() error {
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if s.wal == nil {
		return nil
	}
	return s.wal.Flush()
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream. Releases stageMu BEFORE updating Table.SetLastLSN so no
// stageMu critical section ever calls into Table. Waits for any in-flight
// EscalateStuckFenced and rejects if NeedsCatchup is latched so it never
// un-forgets an escalated shard.
func (s *Shard) AppendTermBarrier(term uint64) (uint64, error) {
	for {
		s.unfenceMu.Lock()
		s.waitEscalationLocked()
		if s.closed.Load() || s.closing.Load() {
			s.unfenceMu.Unlock()
			return 0, queue.ErrClosed
		}
		if s.needsCatchup.Load() {
			s.unfenceMu.Unlock()
			return 0, coldqueue.ErrNeedsCatchup
		}
		s.unfenceMu.Unlock()

		if s.wal != nil && s.walCoord != nil && s.walForgotten.Load() {
			s.reclaimMu.Lock()
			s.applyMu.Lock()
			if s.closed.Load() || s.closing.Load() {
				s.applyMu.Unlock()
				s.reclaimMu.Unlock()
				return 0, queue.ErrClosed
			}
			if s.needsCatchup.Load() {
				s.applyMu.Unlock()
				s.reclaimMu.Unlock()
				return 0, coldqueue.ErrNeedsCatchup
			}
			s.ensureWALRegistered()
			s.applyMu.Unlock()
			s.reclaimMu.Unlock()
			continue
		}

		s.stageMu.Lock()
		if s.closed.Load() || s.closing.Load() {
			s.stageMu.Unlock()
			return 0, queue.ErrClosed
		}
		s.unfenceMu.Lock()
		if s.escalating {
			done := s.escalateDone
			s.unfenceMu.Unlock()
			s.stageMu.Unlock()
			if done != nil {
				<-done
			}
			continue
		}
		if s.needsCatchup.Load() {
			s.unfenceMu.Unlock()
			s.stageMu.Unlock()
			return 0, coldqueue.ErrNeedsCatchup
		}
		s.unfenceMu.Unlock()

		if s.wal == nil {
			s.term.Store(term)
			s.stageGen.Add(1)
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return 0, nil
		}
		if s.walCoord != nil && s.walForgotten.Load() {
			s.stageMu.Unlock()
			continue
		}
		if err := s.wal.Flush(); err != nil {
			s.stageMu.Unlock()
			return 0, err
		}
		prev, _ := s.wal.ShardState(s.shardID)
		lsn, err := s.wal.AppendTermBarrier(s.shardID, term, prev.LastTerm, prev.DurableLSN)
		if err != nil {
			s.stageMu.Unlock()
			return 0, err
		}
		s.term.Store(term)
		s.stageGen.Add(1)
		s.stageMu.Unlock()
		s.broadcastCommitWaiters()

		if tbl := s.table.Load(); tbl != nil {
			tbl.SetLastLSN(lsn)
		}
		s.advanceWALLastLSN(lsn)
		return lsn, nil
	}
}

// clientWritesBlocked reads fenced before replicaOnly so UnfenceFollower
// (which sets replicaOnly before clearing fenced) never opens a window for
// primary writes on a follower.
func (s *Shard) clientWritesBlocked() bool {
	return s.fenced.Load() || s.replicaOnly.Load()
}

func (s *Shard) closeFenceCh() {
	s.unfenceMu.Lock()
	if !s.fenceChClosed {
		close(s.fenceCh)
		s.fenceChClosed = true
	}
	s.unfenceMu.Unlock()
}

// Fence blocks new primary WAL staging, closes FenceCh (leaving it closed while
// fenced), wakes commit waiters with ErrFenced, drains in-flight WAL staging
// calls, flushes the WAL, and returns the durable (term, lastLSN, prefixHash).
//
// Strictly respects lockrank: unfenceMu (32) is unlocked BEFORE acquiring
// commitWaitMu (31), stageMu (24), or flushing the WAL.
func (s *Shard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.closed.Load() {
		return 0, 0, 0, queue.ErrClosed
	}
	s.unfenceMu.Lock()
	s.fenced.Store(true)
	s.stageGen.Add(1)
	if !s.fenceChClosed {
		close(s.fenceCh)
		s.fenceChClosed = true
	}
	s.unfenceMu.Unlock()

	s.broadcastCommitWaiters()
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	if s.wal != nil {
		if flushErr := s.wal.Flush(); flushErr != nil {
			t, d, _, ph := s.WALState()
			return t, d, ph, flushErr
		}
	}
	t, d, _, ph := s.WALState()
	return t, d, ph, nil
}

// waitEscalationLocked waits for any in-flight EscalateStuckFenced marker write
// to finish by releasing unfenceMu across <-done and re-locking it. Caller must
// hold unfenceMu and no lower-ranked lock that EscalateStuckFenced could block
// on.
func (s *Shard) waitEscalationLocked() {
	for s.escalating {
		done := s.escalateDone
		s.unfenceMu.Unlock()
		if done != nil {
			<-done
		}
		s.unfenceMu.Lock()
	}
}

// Unfence clears the fence so primary writes may resume, updates the term when
// newTerm > 0, records the pre-unfence committed watermark as the required
// AppliedLSN floor for primary readiness, and reopens FenceCh. If an
// EscalateStuckFenced marker write is in flight, Unfence waits for it off
// unfenceMu so a failed escalation never drops an Unfence. A shard that is
// closed, closing, installing, or needs catchup remains fenced.
func (s *Shard) Unfence(newTerm uint64) {
	s.unfenceMu.Lock()
	for {
		s.waitEscalationLocked()
		if s.closed.Load() || s.closing.Load() || s.needsCatchup.Load() || s.installing.Load() {
			s.unfenceMu.Unlock()
			return
		}
		if s.walCoord != nil && s.walForgotten.Load() {
			s.unfenceMu.Unlock()
			// Re-register outside leaf unfenceMu so wal.ckpt fsync never runs
			// under QueueUnfence, serialized against EscalateStuckFenced via
			// reclaimMu -> applyMu.
			s.reclaimMu.Lock()
			s.applyMu.Lock()
			if !s.closed.Load() && !s.closing.Load() && !s.needsCatchup.Load() && !s.installing.Load() {
				s.ensureWALRegistered()
			}
			s.applyMu.Unlock()
			s.reclaimMu.Unlock()
			s.unfenceMu.Lock()
			continue
		}
		s.replicaOnly.Store(false)
		if newTerm > 0 {
			s.term.Store(newTerm)
		}
		s.unfenceAppliedFloor.Store(s.committedLSN.Load())
		if s.fenceChClosed {
			s.fenceCh = make(chan struct{})
			s.fenceChClosed = false
		}
		s.fenced.Store(false)
		s.unfenceMu.Unlock()
		return
	}
}

// UnfenceFollower clears the fenced flag for a follower while keeping client
// primary writes blocked (replicaOnly=true) until the next Unfence. If an
// EscalateStuckFenced marker write is in flight, UnfenceFollower waits for it
// off unfenceMu so a failed escalation never drops an UnfenceFollower.
func (s *Shard) UnfenceFollower(newTerm uint64) {
	s.unfenceMu.Lock()
	for {
		s.waitEscalationLocked()
		if !s.fenced.Load() || s.closed.Load() || s.closing.Load() || s.needsCatchup.Load() || s.installing.Load() {
			s.unfenceMu.Unlock()
			return
		}
		if s.walCoord != nil && s.walForgotten.Load() {
			s.unfenceMu.Unlock()
			s.reclaimMu.Lock()
			s.applyMu.Lock()
			if !s.closed.Load() && !s.closing.Load() && !s.needsCatchup.Load() && !s.installing.Load() {
				s.ensureWALRegistered()
			}
			s.applyMu.Unlock()
			s.reclaimMu.Unlock()
			s.unfenceMu.Lock()
			continue
		}
		s.replicaOnly.Store(true)
		if newTerm > 0 {
			s.term.Store(newTerm)
		}
		s.fenced.Store(false)
		s.unfenceMu.Unlock()
		return
	}
}

func (s *Shard) ensureWALRegistered() {
	if s.walCoord != nil && s.walForgotten.Swap(false) {
		s.walCoord.RegisterShard(s.shardID)
	}
}

// EscalateStuckFenced moves a fenced Shard that pins the shared WAL into
// NeedsCatchup, so the WAL segments that healthy shards no longer need can be
// deleted.  it syncs coldqueue.install.inprogress before it sets needsCatchup
// or calls ForgetShard, so a crash always reopens in NeedsCatchup.  it returns
// true only when this call sets needsCatchup.
//
// unfenceMu is not locked during WriteInstallMarker, which takes the lower
// QueueCold rank.  Unfence, UnfenceFollower and AppendTermBarrier wait on
// s.escalateDone, and then see needsCatchup set or go on when the write fails.
func (s *Shard) EscalateStuckFenced() (bool, error) {
	if s.closed.Load() || s.closing.Load() {
		return false, queue.ErrClosed
	}
	if !s.fenced.Load() || s.installing.Load() || s.needsCatchup.Load() {
		return false, nil
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	s.unfenceMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.unfenceMu.Unlock()
		return false, queue.ErrClosed
	}
	if !s.fenced.Load() || s.installing.Load() || s.needsCatchup.Load() || s.escalating {
		s.unfenceMu.Unlock()
		return false, nil
	}
	if s.cold == nil {
		s.unfenceMu.Unlock()
		return false, nil
	}
	done := make(chan struct{})
	s.escalating = true
	s.escalateDone = done
	s.unfenceMu.Unlock()

	cleared := false
	defer func() {
		if !cleared {
			s.unfenceMu.Lock()
			s.escalating = false
			if s.escalateDone == done {
				s.escalateDone = nil
			}
			s.unfenceMu.Unlock()
			close(done)
		}
	}()

	err := s.cold.WriteInstallMarker()

	s.unfenceMu.Lock()
	s.escalating = false
	if s.escalateDone == done {
		s.escalateDone = nil
	}
	cleared = true
	if err != nil {
		if errors.Is(err, coldqueue.ErrInstallMarkerIndeterminate) && !s.closed.Load() && !s.closing.Load() {
			// a failed list or cleanup leaves it unknown whether
			// coldqueue.install.inprogress is on disk.  needsCatchup makes
			// Unfence and UnfenceFollower refuse to serve, because the next
			// open wipes local state when the marker is on disk.  ForgetShard
			// is not called, so the shared WAL keeps the records of this shard.
			s.needsCatchup.Store(true)
		}
		s.unfenceMu.Unlock()
		close(done)
		return false, err
	}
	if s.closed.Load() || s.closing.Load() {
		s.unfenceMu.Unlock()
		close(done)
		return false, queue.ErrClosed
	}
	s.needsCatchup.Store(true)
	s.unfenceMu.Unlock()
	close(done)

	if s.walCoord != nil && s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
	return true, nil
}

// releaseWALForNeedsCatchup releases this shard's shared WAL retention floor
// once when needsCatchup is latched. Because local cold state is already
// invalid and must be wiped and replaced by a full snapshot before serving or
// promoting, keeping older sealed WAL segments pinned would starve healthy
// shards sharing the same node WAL.
func (s *Shard) releaseWALForNeedsCatchup() {
	if s.walCoord == nil || s.walForgotten.Load() {
		return
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.releaseWALForNeedsCatchupLocked()
}

// releaseWALForNeedsCatchupLocked calls ForgetShard only after
// WriteInstallMarker returns nil in this call. A power loss can delete a marker
// file that is not synced, and the shard then reopens without NeedsCatchup and
// without the released WAL records. The caller must lock reclaimMu and applyMu.
func (s *Shard) releaseWALForNeedsCatchupLocked() {
	if s.walCoord == nil || s.closed.Load() || s.closing.Load() || !s.needsCatchup.Load() || s.walForgotten.Load() {
		return
	}
	if s.cold == nil {
		return
	}
	if err := s.cold.WriteInstallMarker(); err != nil {
		slog.Warn("queue: keeping shared WAL pinned for queue shard because install marker could not be persisted",
			"shard_id", s.shardID, "write_err", err)
		return
	}
	if s.walForgotten.CompareAndSwap(false, true) {
		s.walCoord.ForgetShard(s.shardID)
	}
}

// FenceCh returns a channel that is closed when the shard is fenced (and stays
// closed while fenced) and is replaced with a fresh open channel on Unfence.
func (s *Shard) FenceCh() <-chan struct{} {
	s.unfenceMu.Lock()
	ch := s.fenceCh
	s.unfenceMu.Unlock()
	return ch
}

// WithTable runs fn against the shard's active Table while pinning the Table
// open so concurrent snapshot installs or Close wait for fn to return.
// When operating as an unfenced primary, WithTable rejects calls with ErrFenced
// if the Table has not yet applied up to the unfence commit floor or has an
// active apply error.
func (s *Shard) WithTable(fn func(*Table) error) error {
	s.applyStateMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.applyStateMu.Unlock()
		return queue.ErrClosed
	}
	tbl := s.table.Load()
	if s.needsCatchup.Load() || s.installing.Load() || s.opPauseCount > 0 || tbl == nil {
		s.applyStateMu.Unlock()
		return queue.ErrFenced
	}
	if !s.fenced.Load() && !s.replicaOnly.Load() {
		if tbl.AppliedLSN() < s.unfenceAppliedFloor.Load() || tbl.LastApplyError() != nil {
			s.applyStateMu.Unlock()
			return queue.ErrFenced
		}
	}
	s.opActive++
	s.applyStateMu.Unlock()

	defer func() {
		s.applyStateMu.Lock()
		s.opActive--
		if s.opActive == 0 {
			s.applyCond.Broadcast()
		}
		s.applyStateMu.Unlock()
	}()

	return fn(tbl)
}

// withTablePinned runs fn against the shard's active Table while pinning the
// Table open against concurrent snapshot installs and Close without rejecting
// fenced or follower shards. When wait is true, it waits out any active
// opPauseCount; when wait is false (for non-blocking callers such as
// NotifyPersistedCommit that may run while opPauseCount > 0 or under applyMu /
// WithTable), it returns ErrFenced immediately if ops are paused.
func (s *Shard) withTablePinned(wait bool, fn func(*Table) error) error {
	s.applyStateMu.Lock()
	if wait {
		for s.opPauseCount > 0 && !s.closed.Load() && !s.closing.Load() {
			s.applyCond.Wait()
		}
	} else if s.opPauseCount > 0 {
		s.applyStateMu.Unlock()
		return queue.ErrFenced
	}
	if s.closed.Load() || s.closing.Load() {
		s.applyStateMu.Unlock()
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		s.applyStateMu.Unlock()
		return coldqueue.ErrNeedsCatchup
	}
	tbl := s.table.Load()
	if tbl == nil {
		s.applyStateMu.Unlock()
		return queue.ErrClosed
	}
	s.opActive++
	s.applyStateMu.Unlock()

	defer func() {
		s.applyStateMu.Lock()
		s.opActive--
		if s.opActive == 0 {
			s.applyCond.Broadcast()
		}
		s.applyStateMu.Unlock()
	}()

	return fn(tbl)
}

// pauseAndDrainOps blocks new WithTable calls and waits for all in-flight
// WithTable calls to finish. Callers MUST call pauseAndDrainOps BEFORE locking
// reclaimMu (15) or applyMu (16) because an in-flight Table operation may
// acquire locks below applyStateMu (30).
func (s *Shard) pauseAndDrainOps() {
	s.applyStateMu.Lock()
	s.opPauseCount++
	for s.opActive > 0 {
		s.applyCond.Wait()
	}
	s.applyStateMu.Unlock()
}

func (s *Shard) resumeOps() {
	s.applyStateMu.Lock()
	if s.opPauseCount > 0 {
		s.opPauseCount--
	}
	if s.opPauseCount == 0 {
		s.applyCond.Broadcast()
	}
	s.applyStateMu.Unlock()
}

// pauseAndDrainApply blocks new background applier steps and waits until every
// in-flight applier step finishes. Safe to call while holding reclaimMu/applyMu
// because runApplierStep never acquires reclaimMu or applyMu.
func (s *Shard) pauseAndDrainApply() {
	s.applyPaused.Add(1)
	s.applyStateMu.Lock()
	s.applyPauseCount++
	for s.applyInFlight > 0 {
		s.applyCond.Wait()
	}
	s.applyStateMu.Unlock()
}

func (s *Shard) resumeApply() {
	s.applyStateMu.Lock()
	if s.applyPauseCount > 0 {
		s.applyPauseCount--
	}
	shouldWake := s.applyPauseCount == 0 && !s.closed.Load() && !s.closing.Load() && !s.installing.Load() && !s.needsCatchup.Load()
	s.applyStateMu.Unlock()
	s.applyPaused.Add(-1)
	if shouldWake && s.HasPendingApply() {
		s.NotifyPersistedCommit()
	}
}

// isFatalShardError filters out transient pressure, cancellation, and closed
// errors so UnhealthyError only surfaces fatal storage/WAL/flush failures.
func isFatalShardError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, queue.ErrArenaFull) ||
		errors.Is(err, queue.ErrOverlayFull) ||
		errors.Is(err, errTransientColdIdxRead) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, ErrColdIndexClosed) ||
		errors.Is(err, ErrColdIndexDraining) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, queue.ErrNeedCatchup) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) ||
		errors.Is(err, coldqueue.ErrSnapshotTooNew) ||
		errors.Is(err, queue.ErrFenced) {
		return false
	}
	return true
}

func (s *Shard) recordFatalErr(gen uint64, err error) {
	if !isFatalShardError(err) {
		return
	}
	s.applyStateMu.Lock()
	if s.resetGen.Load() == gen && !s.closed.Load() && !s.closing.Load() {
		s.fatalErr = err
	}
	s.applyStateMu.Unlock()
}

func (s *Shard) recordFlushErr(gen uint64, err error) {
	if !isFatalShardError(err) {
		return
	}
	s.applyStateMu.Lock()
	if s.resetGen.Load() == gen && !s.closed.Load() && !s.closing.Load() {
		s.flushErr = err
	}
	s.applyStateMu.Unlock()
}

func (s *Shard) clearFlushErr(gen uint64) {
	s.applyStateMu.Lock()
	if s.resetGen.Load() == gen && !s.closed.Load() {
		s.flushErr = nil
	}
	s.applyStateMu.Unlock()
}

func (s *Shard) clearHealthErrors() {
	s.applyStateMu.Lock()
	s.fatalErr = nil
	s.flushErr = nil
	s.applyStateMu.Unlock()
}

// UnhealthyError returns a non-nil error only for fatal WAL, cold store, cold
// index, or checkpoint flush errors. It never reports transient ErrArenaFull,
// ErrOverlayFull, context.Canceled, context.DeadlineExceeded, or ErrClosed.
func (s *Shard) UnhealthyError() error {
	s.applyStateMu.Lock()
	fatalErr := s.fatalErr
	flushErr := s.flushErr
	s.applyStateMu.Unlock()

	if isFatalShardError(fatalErr) {
		return fatalErr
	}
	if isFatalShardError(flushErr) {
		return flushErr
	}
	if s.wal != nil && s.wal.Halted() {
		return wal.ErrWALHalted
	}
	if s.coldIdx != nil {
		if err := s.coldIdx.BackgroundError(); isFatalShardError(err) {
			return err
		}
	}
	if tbl := s.table.Load(); tbl != nil {
		if err := tbl.LastColdFatalError(); isFatalShardError(err) {
			return err
		}
		if err := tbl.LastColdIdxFatalError(); isFatalShardError(err) {
			return err
		}
		if err := tbl.LastApplyError(); isFatalShardError(err) {
			return err
		}
	}
	return nil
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
// applied to DRAM or a recorded Table apply error awaiting retry.
func (s *Shard) HasPendingApply() bool {
	if s.closed.Load() || s.closing.Load() || s.installing.Load() || s.needsCatchup.Load() {
		return false
	}
	tbl := s.table.Load()
	if tbl == nil {
		return false
	}
	if tbl.LastApplyError() != nil {
		return true
	}
	return tbl.AppliedLSN() < s.committedLSN.Load()
}

// NotifyPersistedCommit pushes any WAL-persisted commit watermark into the
// Table and wakes the per-shard background applier goroutine (when DeferApply
// is enabled). Non-blocking and safe from any goroutine.
func (s *Shard) NotifyPersistedCommit() {
	if s.closed.Load() || s.closing.Load() {
		return
	}
	if s.wal != nil {
		if p := s.wal.PersistedCommittedLSN(s.shardID); p > 0 {
			_ = s.withTablePinned(false, func(tbl *Table) error {
				tbl.SetPersistedCommitLSN(p)
				return nil
			})
		}
	}
	if !s.deferApply || s.applyWakeCh == nil {
		return
	}
	select {
	case s.applyWakeCh <- struct{}{}:
	default:
	}
}

func (s *Shard) maybeNotifyOverlayPressure() {
	if !s.deferApply || s.onOverlayPressure == nil {
		return
	}
	tbl := s.table.Load()
	if tbl == nil {
		return
	}
	if tbl.OverlayBytes() >= s.overlayPressureBytes {
		s.onOverlayPressure()
	}
}

// maxApplierTransientColdIdxRetries is the number of transient cold index
// read failures in a row after which ApplyStalled reports true.  the applier
// goes on with retries after this number and never latches UnhealthyError.
const maxApplierTransientColdIdxRetries = 50

// ApplyStalled reports whether the background applier failed with a transient
// cold index read error maxApplierTransientColdIdxRetries times in a row and
// has not applied since.  a stalled shard is not unhealthy.  the applier goes
// on with retries and clears the stall when an apply succeeds.
func (s *Shard) ApplyStalled() bool {
	return s.applyStalled.Load()
}

func (s *Shard) setApplyStalled(stalled bool, retries int) {
	if !stalled {
		s.applyStalled.Store(false)
		return
	}
	if !s.applyStalled.Swap(true) {
		slog.Warn("statestore/queue: apply is stalled on transient cold index read errors",
			"shard_id", s.shardID,
			"retries", retries,
			"applied_lsn", s.AppliedLSN(),
			"committed_lsn", s.committedLSN.Load(),
		)
	}
}

func (s *Shard) runApplier() {
	defer close(s.applyDoneCh)
	defer s.setApplyStalled(false, 0)
	backoff := applierMinBackoff
	transientColdRetries := 0
	retryCh := make(chan struct{}, 1)
	var retryTimer sys.Timer
	stopTimer := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
	}
	defer stopTimer()

	for {
		select {
		case <-s.applyStopCh:
			return
		default:
		}

		select {
		case <-s.applyStopCh:
			return
		case <-s.applyWakeCh:
			stopTimer()
		case <-retryCh:
			retryTimer = nil
		}

		select {
		case <-s.applyStopCh:
			return
		default:
		}

		needRetry := s.runApplierStepWithCounter(&transientColdRetries)
		if !needRetry {
			backoff = applierMinBackoff
			transientColdRetries = 0
			s.setApplyStalled(false, 0)
			stopTimer()
			continue
		}
		s.setApplyStalled(transientColdRetries >= maxApplierTransientColdIdxRetries, transientColdRetries)

		stopTimer()
		delay := backoff
		backoff = min(backoff*2, applierMaxBackoff)
		retryTimer = s.clock.AfterFunc(delay, func() {
			select {
			case retryCh <- struct{}{}:
			default:
			}
		})
	}
}

func (s *Shard) runApplierStep() (needRetry bool) {
	return s.runApplierStepWithCounter(nil)
}

func (s *Shard) runApplierStepWithCounter(transientColdRetries *int) (needRetry bool) {
	if s.closed.Load() || s.closing.Load() {
		return false
	}
	gen := s.resetGen.Load()

	s.applyStateMu.Lock()
	if s.closed.Load() || s.closing.Load() || s.installing.Load() || s.needsCatchup.Load() || s.applyPauseCount > 0 || s.resetGen.Load() != gen {
		s.applyStateMu.Unlock()
		return false
	}
	tbl := s.table.Load()
	if tbl == nil {
		s.applyStateMu.Unlock()
		return false
	}
	s.applyInFlight++
	s.applyStateMu.Unlock()

	defer func() {
		s.applyStateMu.Lock()
		s.applyInFlight--
		if s.applyInFlight == 0 {
			s.applyCond.Broadcast()
		}
		s.applyStateMu.Unlock()
	}()

	handleApplyErr := func(err error, prevApplied uint64) (retryLater bool, stop bool) {
		if errors.Is(err, queue.ErrArenaFull) {
			if transientColdRetries != nil {
				*transientColdRetries = 0
			}
			return false, false // caller handles spill/headroom recovery
		}
		if errors.Is(err, errTransientColdIdxRead) {
			if tbl.AppliedLSN() > prevApplied && transientColdRetries != nil {
				*transientColdRetries = 0
			}
			// a transient error never latches UnhealthyError.  runApplier
			// retries with backoff and reports a stall through ApplyStalled.
			if transientColdRetries != nil {
				*transientColdRetries++
			}
			return true, false
		}
		if !isFatalShardError(err) {
			// Non-fatal lifecycle errors (ErrNeedsCatchup, ErrFenced, ErrClosed,
			// etc.) stop this applier pass cleanly without latching fatalErr.
			return false, true
		}
		s.recordFatalErr(gen, err)
		return false, true
	}

	for {
		if s.closed.Load() || s.closing.Load() || s.resetGen.Load() != gen || s.applyPaused.Load() > 0 {
			return false
		}
		committed := s.committedLSN.Load()
		if committed == 0 {
			return false
		}

		lastErr := tbl.LastApplyError()
		if lastErr == nil || errors.Is(lastErr, errTransientColdIdxRead) {
			prevApplied := tbl.AppliedLSN()
			err := tbl.Apply(committed)
			if err == nil {
				if transientColdRetries != nil {
					*transientColdRetries = 0
				}
				if tbl.AppliedLSN() >= s.committedLSN.Load() && tbl.LastApplyError() == nil {
					return false
				}
				continue
			}
			retryLater, stop := handleApplyErr(err, prevApplied)
			if retryLater {
				return true
			}
			if stop {
				return false
			}
		} else if !errors.Is(lastErr, queue.ErrArenaFull) {
			s.recordFatalErr(gen, lastErr)
			return false
		}

		// Transient ErrArenaFull recovery: persist min(committed, durable),
		// raise Table's persisted watermark, spill cold headroom, and retry.
		targetPersist := committed
		if s.wal != nil {
			if dur := s.wal.ShardDurableLSN(s.shardID); dur < targetPersist {
				targetPersist = dur
			}
			if targetPersist > 0 {
				if pErr := s.wal.PersistCommittedLSN(s.shardID, targetPersist); pErr != nil {
					if isFatalShardError(pErr) {
						s.recordFatalErr(gen, pErr)
						return false
					}
					if errors.Is(pErr, queue.ErrClosed) || errors.Is(pErr, queue.ErrFenced) ||
						errors.Is(pErr, coldqueue.ErrNeedsCatchup) || errors.Is(pErr, queue.ErrNeedCatchup) ||
						errors.Is(pErr, coldqueue.ErrStoreClosed) {
						return false
					}
					return true
				}
				targetPersist = s.wal.PersistedCommittedLSN(s.shardID)
			}
		}
		if targetPersist > 0 {
			tbl.SetPersistedCommitLSN(targetPersist)
		}

		if sErr := tbl.spillForArenaHeadroomForApply(); sErr != nil {
			if isFatalShardError(sErr) {
				s.recordFatalErr(gen, sErr)
				return false
			}
			if errors.Is(sErr, queue.ErrClosed) || errors.Is(sErr, queue.ErrFenced) ||
				errors.Is(sErr, coldqueue.ErrNeedsCatchup) || errors.Is(sErr, queue.ErrNeedCatchup) ||
				errors.Is(sErr, coldqueue.ErrStoreClosed) {
				return false
			}
		}

		prevApplied := tbl.AppliedLSN()
		err := tbl.Apply(committed)
		if err == nil {
			if transientColdRetries != nil {
				*transientColdRetries = 0
			}
			if tbl.AppliedLSN() >= s.committedLSN.Load() && tbl.LastApplyError() == nil {
				return false
			}
			continue
		}
		if errors.Is(err, queue.ErrArenaFull) {
			if tbl.AppliedLSN() > prevApplied {
				// Forward progress made; keep draining immediately.
				continue
			}
			return true
		}
		retryLater, _ := handleApplyErr(err, prevApplied)
		return retryLater
	}
}

// drainTableApplyToLocked drains DRAM apply up to targetLSN while caller holds
// applyMu, persisting the commit watermark and spilling cold headroom on
// transient ErrArenaFull until targetLSN is applied or no further headroom can
// be freed.
func (s *Shard) drainTableApplyToLocked(tbl *Table, targetLSN uint64) error {
	if tbl == nil || targetLSN == 0 {
		return nil
	}
	transientColdRetries := 0
	for {
		prevApplied := tbl.AppliedLSN()
		err := tbl.Commit(targetLSN)
		if err == nil {
			return nil
		}
		if errors.Is(err, errTransientColdIdxRead) {
			if tbl.AppliedLSN() > prevApplied {
				transientColdRetries = 0
			}
			transientColdRetries++
			if transientColdRetries < 5 {
				continue
			}
			return err
		}
		if !errors.Is(err, queue.ErrArenaFull) {
			return err
		}
		persistTarget := targetLSN
		if s.wal != nil {
			if dur := s.wal.ShardDurableLSN(s.shardID); dur < persistTarget {
				persistTarget = dur
			}
			if persistTarget > 0 {
				if pErr := s.wal.PersistCommittedLSN(s.shardID, persistTarget); pErr != nil {
					return pErr
				}
				persistTarget = s.wal.PersistedCommittedLSN(s.shardID)
			}
		}
		if persistTarget > 0 {
			tbl.SetPersistedCommitLSN(persistTarget)
		}
		if s.cold != nil {
			if sErr := tbl.spillForArenaHeadroomForApply(); sErr != nil && isFatalShardError(sErr) {
				return sErr
			}
		}
		err = tbl.Apply(targetLSN)
		if err == nil {
			return nil
		}
		if !errors.Is(err, queue.ErrArenaFull) {
			return err
		}
		if tbl.AppliedLSN() <= prevApplied {
			return queue.ErrArenaFull
		}
	}
}

// ============================================================================
// Replicated Follower Apply & Flush Pending
// ============================================================================

func (s *Shard) hasResetOrTruncate(recs []wal.Record) bool {
	for i := range recs {
		if recs[i].ShardID == s.shardID && (recs[i].Type == wal.RecShardReset || recs[i].Type == wal.RecShardTruncate) {
			return true
		}
	}
	return false
}

func (s *Shard) appendReplicatedToWALLocked(recs []wal.Record) error {
	if s.wal == nil {
		return nil
	}
	if !s.needsCatchup.Load() {
		s.ensureWALRegistered()
	}

	flushChunk := func(chunk []wal.Record) error {
		if len(chunk) == 0 {
			return nil
		}
		s.stageMu.RLock()
		if s.closed.Load() || s.closing.Load() {
			s.stageMu.RUnlock()
			return queue.ErrClosed
		}
		sa, err := s.wal.AppendBatchStaged(chunk, true)
		// Release stageMu BEFORE WaitDurable so Fence/Close/AppendTermBarrier
		// are not blocked on WAL fsync.
		s.stageMu.RUnlock()
		if err != nil {
			return err
		}
		return s.wal.WaitDurable(sa)
	}

	fast := true
	for i := range recs {
		if recs[i].ShardID != s.shardID || recs[i].Type == wal.RecShardReset {
			fast = false
			break
		}
	}
	if fast {
		return flushChunk(recs)
	}

	var batch []wal.Record
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			if err := flushChunk(batch); err != nil {
				return err
			}
			batch = batch[:0]

			s.stageMu.Lock()
			if s.closed.Load() || s.closing.Load() {
				s.stageMu.Unlock()
				return queue.ErrClosed
			}
			s.stageGen.Add(1)
			err := s.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash)
			if err == nil && s.walCoord != nil {
				var resetCkpt uint64
				if rec.LSN > 0 {
					resetCkpt = clampQueueCheckpointLSN(rec.LSN)
				}
				s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
			}
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			if err != nil {
				return err
			}
			continue
		}
		batch = append(batch, rec)
	}
	return flushChunk(batch)
}

func (s *Shard) applyWALRecordsLocked(recs []wal.Record, bounded bool) error {
	tbl := s.table.Load()
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if rec.Term > s.term.Load() {
			s.term.Store(rec.Term)
		}
		switch rec.Type {
		case wal.RecShardReset:
			s.resetGen.Add(1)
			s.stageGen.Add(1)
			s.broadcastCommitWaiters()
			s.clearHealthErrors()
			s.term.Store(rec.Term)
			if tbl != nil {
				tbl.Truncate(rec.LSN)
				tbl.SetLastLSN(rec.LSN)
				if rec.LSN > 0 {
					tbl.AdvanceCommit(rec.LSN)
				}
			}
			s.committedLSN.Store(rec.LSN)
			s.walLastLSN.Store(rec.LSN)
			s.unfenceAppliedFloor.Store(rec.LSN)
		case wal.RecShardTruncate:
			s.stageGen.Add(1)
			s.broadcastCommitWaiters()
			if tbl != nil {
				tbl.Truncate(rec.LSN)
			}
			if s.committedLSN.Load() > rec.LSN {
				s.committedLSN.Store(rec.LSN)
			}
			if s.walLastLSN.Load() > rec.LSN {
				s.walLastLSN.Store(rec.LSN)
			}
			if s.unfenceAppliedFloor.Load() > rec.LSN {
				s.unfenceAppliedFloor.Store(rec.LSN)
			}
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, err := wal.DecodeTermBarrier(rec.Payload)
				if err != nil {
					return err
				}
				if tb.Term > s.term.Load() {
					s.term.Store(tb.Term)
				}
			}
			if tbl != nil {
				tbl.SetLastLSN(rec.LSN)
			}
			s.advanceWALLastLSN(rec.LSN)
		case s.recordType:
			if tbl == nil {
				return queue.ErrClosed
			}
			var err error
			if bounded {
				err = tbl.AddReplicatedBounded(rec.LSN, rec.Payload)
			} else {
				err = tbl.AddReplicated(rec.LSN, rec.Payload)
			}
			if err != nil {
				return err
			}
			s.advanceWALLastLSN(rec.LSN)
		default:
			if tbl != nil {
				tbl.SetLastLSN(rec.LSN)
			}
			s.advanceWALLastLSN(rec.LSN)
		}
	}
	return nil
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// commits them.
func (s *Shard) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL, adds queue
// records to the Table overlay, and advances the commit watermark up to
// min(leaderCommittedLSN, max(walLastLSN, durableLSN)) off the disk-spill path.
//
// When DeferApply is true, overlay admission is checked via
// CanAdmitReplicatedBatch BEFORE WAL append; on ErrOverlayFull, the overlay
// pressure callback and applier are woken and ErrOverlayFull is returned without
// advancing the WAL. Transient DRAM apply errors (such as ErrArenaFull) never
// fail ApplyReplicatedWithCommit: the applier is woken and nil is returned so
// the follower keeps acking.
func (s *Shard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if err := s.UnhealthyError(); err != nil {
		return err
	}

	if len(recs) > 0 {
		// Validate RecTermBarrier payloads strictly BEFORE durably appending to
		// the WAL so malformed barriers never advance WAL state.
		for i := range recs {
			if recs[i].ShardID != s.shardID {
				continue
			}
			if recs[i].Type == wal.RecTermBarrier && len(recs[i].Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(recs[i].Payload); err != nil {
					return err
				}
			}
		}

		hasResetOrTrunc := s.hasResetOrTruncate(recs)
		if hasResetOrTrunc {
			s.pauseAndDrainApply()
			defer s.resumeApply()
		} else if s.deferApply {
			var payloadBuf [64][]byte
			payloads := payloadBuf[:0]
			for i := range recs {
				if recs[i].ShardID == s.shardID && recs[i].Type == s.recordType {
					payloads = append(payloads, recs[i].Payload)
				}
			}
			if len(payloads) > 0 {
				if tbl := s.table.Load(); tbl != nil {
					ok, err := tbl.CanAdmitReplicatedBatch(payloads)
					if err != nil {
						return err
					}
					if !ok {
						// Do not advance commit here: prefix verification belongs
						// to Follower, which advances commit only up to the
						// verified prefix for the batch's term after receiving
						// ErrOverlayFull.
						if s.onOverlayPressure != nil {
							s.onOverlayPressure()
						}
						s.NotifyPersistedCommit()
						return queue.ErrOverlayFull
					}
				}
			}
		}

		if err := s.appendReplicatedToWALLocked(recs); err != nil {
			return err
		}

		// Once records are durably in the WAL, admit them into the overlay
		// unboundedly so a racing overlay consumer or reset/truncate batch can
		// never fail post-WAL with ErrOverlayFull and falsely diverge the
		// follower.
		if err := s.applyWALRecordsLocked(recs, false); err != nil {
			return err
		}
	}

	maxLSN := s.walLastLSN.Load()
	if s.wal != nil {
		if dur := s.DurableLSN(); dur > maxLSN {
			maxLSN = dur
		}
	}
	commitTarget := min(leaderCommittedLSN, maxLSN)
	tbl := s.table.Load()
	var commitFatalErr error
	if commitTarget > 0 {
		gen := s.resetGen.Load()
		if tbl != nil {
			tbl.AdvanceCommit(commitTarget)
			if applyErr := tbl.LastApplyError(); applyErr == nil {
				if applyErr = tbl.Apply(commitTarget); isFatalShardError(applyErr) {
					s.recordFatalErr(gen, applyErr)
					commitFatalErr = applyErr
				}
			} else if isFatalShardError(applyErr) {
				s.recordFatalErr(gen, applyErr)
				commitFatalErr = applyErr
			}
		}
		if s.wal != nil {
			s.wal.RecordCommittedLSN(s.shardID, commitTarget)
		}
		raised := s.advanceCommittedLSN(commitTarget)
		if raised {
			s.broadcastCommitWaiters()
		}
		if commitFatalErr == nil {
			if err := s.UnhealthyError(); err != nil {
				s.recordFatalErr(gen, err)
				commitFatalErr = err
			}
		}
	}
	if commitFatalErr != nil {
		return commitFatalErr
	}
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if tbl != nil && (tbl.LastApplyError() != nil || tbl.AppliedLSN() < s.committedLSN.Load()) {
		s.NotifyPersistedCommit()
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

// FlushPendingReplicated drains all committed overlay records up to
// CommittedLSN into DRAM, persisting the commit watermark and spilling cold
// headroom on ErrArenaFull until AppliedLSN >= CommittedLSN and
// LastApplyError == nil.
func (s *Shard) FlushPendingReplicated() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		return coldqueue.ErrNeedsCatchup
	}
	if err := s.UnhealthyError(); err != nil {
		return err
	}
	c := s.committedLSN.Load()
	tbl := s.table.Load()
	if c == 0 || tbl == nil {
		return nil
	}
	return s.drainTableApplyToLocked(tbl, c)
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// FlushPendingReplicatedContext drains committed overlay records into DRAM
// while respecting ctx cancellation. Concurrent callers share a single
// in-flight drain via single-flight deduplication so retries join an active
// drain without spawning duplicate goroutines.
func (s *Shard) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		return coldqueue.ErrNeedsCatchup
	}
	if err := s.UnhealthyError(); err != nil {
		return err
	}

	target := s.committedLSN.Load()
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if s.closed.Load() || s.closing.Load() {
			return queue.ErrClosed
		}
		if s.needsCatchup.Load() || s.installing.Load() {
			return coldqueue.ErrNeedsCatchup
		}
		if err := s.UnhealthyError(); err != nil {
			return err
		}

		s.applyStateMu.Lock()
		if s.closed.Load() || s.closing.Load() {
			s.applyStateMu.Unlock()
			return queue.ErrClosed
		}
		wait := s.flushPending
		joined := wait != nil
		if !joined {
			gen := s.resetGen.Load()
			wait = &flushPendingWait{done: make(chan struct{})}
			s.flushPending = wait
			s.flushWG.Add(1)
			go func(w *flushPendingWait, gen uint64) {
				defer s.flushWG.Done()
				err := s.FlushPendingReplicated()
				if err != nil {
					s.recordFlushErr(gen, err)
				} else {
					s.clearFlushErr(gen)
				}
				s.applyStateMu.Lock()
				w.err = err
				if s.flushPending == w {
					s.flushPending = nil
				}
				s.applyStateMu.Unlock()
				close(w.done)
			}(wait, gen)
		}
		s.applyStateMu.Unlock()

		select {
		case <-wait.done:
			if wait.err != nil {
				return wait.err
			}
			if s.installing.Load() || s.needsCatchup.Load() {
				return coldqueue.ErrNeedsCatchup
			}
			curCommitted := s.committedLSN.Load()
			needTarget := min(target, curCommitted)
			tbl := s.table.Load()
			applied := uint64(0)
			var lastErr error
			if tbl != nil {
				applied = tbl.AppliedLSN()
				lastErr = tbl.LastApplyError()
			}
			if !joined || needTarget == 0 || (applied >= needTarget && lastErr == nil) {
				return nil
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

// ============================================================================
// Truncation & Anchors
// ============================================================================

func (s *Shard) minNonTruncatableLSNLocked() uint64 {
	minAllowed := max(s.committedLSN.Load(), s.lastCheckpointLSN.Load())
	if tbl := s.table.Load(); tbl != nil {
		minAllowed = max(minAllowed, tbl.appliedLSN.Load(), tbl.persistedCommitLSN.Load(), tbl.checkpointLSN.Load(), tbl.PartialApplyLSN())
	}
	if s.wal != nil {
		minAllowed = max(minAllowed, s.wal.PersistedCommittedLSN(s.shardID), s.wal.CommittedLSN(s.shardID))
	}
	if s.cold != nil {
		minAllowed = max(minAllowed, s.cold.MaxPersistedLSN())
	}
	return minAllowed
}

// TruncateUnappliedSuffix clamps the WAL checkpoint, appends a durable
// RecShardTruncate at (anchorTerm, anchorLSN, anchorHash), sets term =
// anchorTerm unconditionally, and drops overlay records above anchorLSN.
// Primary writes must be blocked (fenced or follower-only); returns
// ErrNotFenced on an unfenced primary and ErrSuffixAlreadyApplied if anchorLSN
// is below the committed/applied/persisted/checkpoint/cold floor.
func (s *Shard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.stageMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.Unlock()
		return queue.ErrClosed
	}
	if !s.clientWritesBlocked() {
		s.stageMu.Unlock()
		return queue.ErrNotFenced
	}
	if minAllowed := s.minNonTruncatableLSNLocked(); anchorLSN < minAllowed {
		s.stageMu.Unlock()
		return fmt.Errorf("%w: shard %d anchor lsn %d < applied/committed floor %d", queue.ErrSuffixAlreadyApplied, s.shardID, anchorLSN, minAllowed)
	}

	s.stageGen.Add(1)
	s.resetGen.Add(1)
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampQueueCheckpointLSN(anchorLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
	}
	s.term.Store(anchorTerm)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(anchorLSN)
	}
	if s.committedLSN.Load() > anchorLSN {
		s.committedLSN.Store(anchorLSN)
	}
	if s.walLastLSN.Load() > anchorLSN {
		s.walLastLSN.Store(anchorLSN)
	}
	if s.unfenceAppliedFloor.Load() > anchorLSN {
		s.unfenceAppliedFloor.Store(anchorLSN)
	}
	return nil
}

// TruncateWALAnchor durably appends a RecShardTruncate at the explicit anchor
// (targetTerm, targetLSN, targetHash), sets term = targetTerm unconditionally
// (even when 0), and drops uncommitted overlay records above targetLSN.
// Requires the shard to be fenced and refuses targetLSN below the
// committed/applied/persisted/checkpoint/cold floor with
// wal.ErrTruncateBelowCommitted.
func (s *Shard) TruncateWALAnchor(targetTerm, targetLSN, targetHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.stageMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.Unlock()
		return queue.ErrClosed
	}
	if !s.fenced.Load() {
		s.stageMu.Unlock()
		return queue.ErrNotFenced
	}
	if minAllowed := s.minNonTruncatableLSNLocked(); targetLSN < minAllowed {
		s.stageMu.Unlock()
		return fmt.Errorf("%w: shard %d truncate lsn %d < committed %d", wal.ErrTruncateBelowCommitted, s.shardID, targetLSN, minAllowed)
	}

	s.stageGen.Add(1)
	s.resetGen.Add(1)
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampQueueCheckpointLSN(targetLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, targetTerm, targetLSN, targetHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
	}
	s.term.Store(targetTerm)
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(targetLSN)
	}
	if s.committedLSN.Load() > targetLSN {
		s.committedLSN.Store(targetLSN)
	}
	if s.walLastLSN.Load() > targetLSN {
		s.walLastLSN.Store(targetLSN)
	}
	if s.unfenceAppliedFloor.Load() > targetLSN {
		s.unfenceAppliedFloor.Store(targetLSN)
	}
	return nil
}

// ============================================================================
// Snapshot Flush & Checkpoint Cut Fallback
// ============================================================================

func (s *Shard) persistForCheckpointCut(applied uint64) (uint64, error) {
	if s.closed.Load() || s.closing.Load() {
		return 0, queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		return 0, coldqueue.ErrNeedsCatchup
	}
	target := min(applied, s.committedLSN.Load())
	if s.wal == nil {
		return target, nil
	}
	if dur := s.wal.ShardDurableLSN(s.shardID); dur < target {
		target = dur
	}
	if target == 0 {
		return s.wal.PersistedCommittedLSN(s.shardID), nil
	}
	if err := s.wal.PersistCommittedLSN(s.shardID, target); err != nil {
		return 0, err
	}
	return s.wal.PersistedCommittedLSN(s.shardID), nil
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted in
// wal.ckpt, applied to DRAM, and durably captured in a 0x13 checkpoint.
// It runs the non-blocking yield loop (flushAndCheckpointLocked) first; if
// continuous writes keep the checkpoint below snapLSN (or leave coldMax above
// the checkpoint), it runs ONE locked fallback via
// Table.checkpointCutUnderColdGateLocked.
func (s *Shard) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.applyMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.applyMu.Unlock()
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		s.applyMu.Unlock()
		return coldqueue.ErrNeedsCatchup
	}
	tbl := s.table.Load()
	if tbl == nil {
		s.applyMu.Unlock()
		return queue.ErrClosed
	}
	gen := s.resetGen.Load()
	var walResetGen uint64
	if s.wal != nil {
		walResetGen = s.wal.ShardResetGen(s.shardID)
	}

	if snapLSN > 0 {
		committed := s.committedLSN.Load()
		if snapLSN > committed {
			s.applyMu.Unlock()
			return fmt.Errorf("%w: flush snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, snapLSN, committed)
		}
		if s.wal != nil {
			durable := s.wal.ShardDurableLSN(s.shardID)
			if snapLSN > durable {
				s.applyMu.Unlock()
				return fmt.Errorf("%w: flush snap lsn %d > durable lsn %d", coldqueue.ErrSnapshotTooNew, snapLSN, durable)
			}
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				s.applyMu.Unlock()
				s.recordFlushErr(gen, err)
				return err
			}
			tbl.SetPersistedCommitLSN(s.wal.PersistedCommittedLSN(s.shardID))
		} else {
			tbl.SetPersistedCommitLSN(snapLSN)
		}

		if err := s.drainTableApplyToLocked(tbl, snapLSN); err != nil {
			s.applyMu.Unlock()
			s.recordFlushErr(gen, err)
			return err
		}
	}
	s.applyMu.Unlock()

	if s.cold == nil {
		return nil
	}

	// 1. Try the normal non-blocking yield loop first.
	ckptLSN, err := s.flushAndCheckpointLocked(ctx)
	if err != nil {
		s.recordFlushErr(gen, err)
		return err
	}
	if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > ckptLSN {
		ckptLSN = ck.CheckpointLSN
	}
	if ckptLSN >= snapLSN && s.cold.MaxPersistedLSN() <= ckptLSN {
		s.clearFlushErr(gen)
		return nil
	}

	// 2. Fallback under continuous writers: ONE locked cut under coldGateMu +
	//    cmu across a single wal.PersistCommittedLSN(applied).
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() || s.resetGen.Load() != gen {
		return coldqueue.ErrNeedsCatchup
	}
	if s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen {
		return coldqueue.ErrNeedsCatchup
	}

	tbl.coldGateMu.Lock()
	ckpt, wrote, err := tbl.checkpointCutUnderColdGateLocked(ctx, s.persistForCheckpointCut)
	tbl.coldGateMu.Unlock()
	if err != nil {
		s.recordFlushErr(gen, err)
		return err
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() || s.resetGen.Load() != gen {
		return coldqueue.ErrNeedsCatchup
	}
	if s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen {
		return coldqueue.ErrNeedsCatchup
	}
	if wrote && ckpt.CheckpointLSN > 0 {
		s.advanceLastCheckpointLSN(ckpt.CheckpointLSN)
		ckptLSN = max(ckptLSN, ckpt.CheckpointLSN)
	}
	if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > ckptLSN {
		ckptLSN = ck.CheckpointLSN
	}
	s.clearFlushErr(gen)
	if ckptLSN < snapLSN {
		return fmt.Errorf("%w: flush checkpoint lsn %d < requested snap lsn %d", coldqueue.ErrSnapshotTooNew, ckptLSN, snapLSN)
	}
	return nil
}

// ============================================================================
// Startup Quarantine Helpers
// ============================================================================

// handleMarkedStartupLocked finishes quarantining any remaining cold blocks
// and/or ColdIndex data when a dedicated quarantine marker is present (even if
// walSt.DurableLSN > 0 after a crash between cold.Quarantine and
// coldIdx.Quarantine), then removes the quarantine marker and enters catchup
// empty. When ONLY coldqueue.install.inprogress is present (crash mid-snapshot
// install), it wipes local data cleanly without false-quarantining partial
// snapshot blocks.
func (s *Shard) handleMarkedStartupLocked(ctx context.Context, hasQuarMarker bool) error {
	if hasQuarMarker {
		hasBlocks := false
		if bc, ok := s.cold.(coldBlockChecker); ok {
			var err error
			hasBlocks, err = bc.HasBlockFiles()
			if err != nil {
				return err
			}
		}
		idxEpoch := uint64(0)
		if s.coldIdx != nil {
			idxEpoch = s.coldIdx.MaxWrittenEpoch()
		}
		if hasBlocks || idxEpoch > 0 {
			var walDurableLSN uint64
			if s.wal != nil {
				if err := s.wal.Flush(); err != nil {
					return err
				}
				walSt, _ := s.wal.ShardState(s.shardID)
				walDurableLSN = walSt.DurableLSN
			}
			var coldHighLSN uint64
			if hasBlocks {
				if phased, ok := s.cold.(coldqueue.InstallPhasedColdStore); ok {
					if recErr := phased.ReloadSnapshotFiles(ctx); recErr == nil {
						coldMax := s.cold.MaxPersistedLSN()
						var ckptLSN uint64
						if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok {
							ckptLSN = ck.CheckpointLSN
						}
						coldHighLSN = max(coldMax, ckptLSN)
					}
				}
			}
			if err := s.quarantineLocalLocked(coldHighLSN, walDurableLSN); err != nil {
				return err
			}
		}
		if qm, ok := s.cold.(coldQuarantineMarker); ok {
			if err := qm.RemoveQuarantineMarker(); err != nil {
				return err
			}
		}
	}
	return s.enterCatchupEmptyLocked()
}

func (s *Shard) quarantineLocalLocked(markerLSN, walLSN uint64) error {
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	now := s.clock.Now()
	attrs := []any{
		"cause", cause,
		"shard_id", s.shardID,
		"snapshot_lsn", markerLSN,
		"wal_durable_lsn", walLSN,
	}
	if q, ok := s.cold.(coldQuarantiner); ok {
		if err := q.Quarantine(markerLSN, now, level, attrs...); err != nil {
			return err
		}
	}
	if q, ok := s.coldIdx.(coldIndexQuarantiner); ok {
		if err := q.Quarantine(markerLSN, now, level, attrs...); err != nil {
			return err
		}
	}
	return nil
}

// advanceCommittedLSN atomically raises s.committedLSN to at least lsn and
// reports whether the watermark actually advanced.
func (s *Shard) advanceCommittedLSN(lsn uint64) bool {
	for {
		cur := s.committedLSN.Load()
		if lsn <= cur {
			return false
		}
		if s.committedLSN.CompareAndSwap(cur, lsn) {
			return true
		}
	}
}
