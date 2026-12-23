package partgroup

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

// ApplyEntryPtr constrains pointer-to-entry types stored inside ApplyQueue so
// KVGroup, QueueGroup, and future RunGroup share one lock-ranked staging queue
// with exact byte accounting, O(1) per-partition pending counts, slot-zeroing,
// and backing-array compaction.
type ApplyEntryPtr[E any] interface {
	*E
	EntryLSN() uint64
	EntryPartID() partition.PartitionID
	EntryPayloadBytes() int32
	EntrySkip() bool
	SetEntrySkip(bool)
	EntryControlOp() (byte, bool)
	EntryMemCommitted() bool
	SetEntryMemCommitted(bool)
}

const ApplyQueueCompactMinCap = 256

// ApplyQueue is the shared in-memory FIFO of staged-but-unapplied GroupLSN
// entries across all partitions hosted by a partition group.
//
// Invariants (all guarded by mu [lockrank.PartGroupApplyQ]):
//   - bytes equals the exact sum of max(EntryPayloadBytes(), 0) across entries.
//   - pendingByPart[pid] equals the exact count of non-skip entries with
//     EntryPartID() == pid (for valid pid); zero-count keys are always deleted,
//     and pendingByPart is nil when no non-skip entries remain.
//   - cap(entries) + headDrops equals the capacity of the current backing array
//     (headDrops resets to 0 whenever append reallocates or compaction/reset
//     replaces the backing array).
//   - Popped and truncated slots are zeroed so references (payload slices,
//     ready channels) are eligible for GC immediately; oversized backing arrays
//     are compacted in O(1) amortized time and nil'd on empty.
type ApplyQueue[E any, P ApplyEntryPtr[E]] struct {
	mu            lockrank.Mutex[lockrank.PartGroupApplyQ]
	entries       []E
	bytes         int64
	pendingByPart map[partition.PartitionID]int
	lastStagedLSN uint64
	headDrops     int
}

func (q *ApplyQueue[E, P]) Enqueue(ent E) {
	q.mu.Lock()
	prevCap := cap(q.entries)
	q.entries = append(q.entries, ent)
	if cap(q.entries) != prevCap {
		q.headDrops = 0
	}
	p := P(&q.entries[len(q.entries)-1])
	if b := p.EntryPayloadBytes(); b > 0 {
		q.bytes += int64(b)
	}
	if !p.EntrySkip() {
		if pid := p.EntryPartID(); pid.Valid() {
			if q.pendingByPart == nil {
				q.pendingByPart = make(map[partition.PartitionID]int)
			}
			q.pendingByPart[pid]++
		}
	}
	if lsn := p.EntryLSN(); lsn > q.lastStagedLSN {
		q.lastStagedLSN = lsn
	}
	q.mu.Unlock()
}

func (q *ApplyQueue[E, P]) PeekHead() (E, bool) {
	return q.EntryAt(0)
}

func (q *ApplyQueue[E, P]) EntryAt(i int) (E, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if i < 0 || i >= len(q.entries) {
		var zero E
		return zero, false
	}
	return q.entries[i], true
}

func (q *ApplyQueue[E, P]) Len() int {
	q.mu.Lock()
	n := len(q.entries)
	q.mu.Unlock()
	return n
}

func (q *ApplyQueue[E, P]) Bytes() int64 {
	q.mu.Lock()
	b := q.bytes
	q.mu.Unlock()
	return b
}

func (q *ApplyQueue[E, P]) LastStagedLSN() uint64 {
	q.mu.Lock()
	lsn := q.lastStagedLSN
	q.mu.Unlock()
	return lsn
}

func (q *ApplyQueue[E, P]) SetLastLSN(lsn uint64) {
	q.mu.Lock()
	if lsn > q.lastStagedLSN {
		q.lastStagedLSN = lsn
	}
	q.mu.Unlock()
}

// PendingForPartition returns the O(1) count of non-skip queued entries for
// partID.
func (q *ApplyQueue[E, P]) PendingForPartition(partID partition.PartitionID) int {
	if !partID.Valid() {
		return 0
	}
	q.mu.Lock()
	n := q.pendingByPart[partID]
	q.mu.Unlock()
	return n
}

// PendingOrBeyond reports whether partID has any non-skip queued entry or
// whether committed exceeds lastStagedLSN.
func (q *ApplyQueue[E, P]) PendingOrBeyond(partID partition.PartitionID, committed uint64) bool {
	q.mu.Lock()
	pending := (partID.Valid() && q.pendingByPart[partID] > 0) || committed > q.lastStagedLSN
	q.mu.Unlock()
	return pending
}

// HasCommittedBeyondLastStaged reports whether committed exceeds lastStagedLSN.
func (q *ApplyQueue[E, P]) HasCommittedBeyondLastStaged(committed uint64) bool {
	q.mu.Lock()
	beyond := committed > q.lastStagedLSN
	q.mu.Unlock()
	return beyond
}

// PopHeads removes up to n head entries, zeroing dropped slots, maintaining
// bytes and pendingByPart, and compacting or releasing the backing array.
func (q *ApplyQueue[E, P]) PopHeads(n int) {
	if n <= 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.entries) == 0 {
		return
	}
	if n > len(q.entries) {
		n = len(q.entries)
	}
	for i := 0; i < n; i++ {
		p := P(&q.entries[i])
		if b := p.EntryPayloadBytes(); b > 0 {
			q.bytes -= int64(b)
		}
		if !p.EntrySkip() {
			if pid := p.EntryPartID(); pid.Valid() && q.pendingByPart != nil {
				if rem := q.pendingByPart[pid] - 1; rem <= 0 {
					delete(q.pendingByPart, pid)
				} else {
					q.pendingByPart[pid] = rem
				}
			}
		}
	}
	if q.bytes < 0 {
		q.bytes = 0
	}
	clear(q.entries[:n])
	q.entries = q.entries[n:]
	q.headDrops += n
	if len(q.pendingByPart) == 0 {
		q.pendingByPart = nil
	}
	q.maybeCompactLocked()
}

// Truncate filters out all entries with LSN > lsn in place, recomputing bytes,
// pendingByPart, and pendingFreeze/pendingReclaim sets, zeroing dropped tail
// slots, compacting or releasing oversized backing arrays, and clamping
// lastStagedLSN to max(lsn, appliedLSN).
func (q *ApplyQueue[E, P]) Truncate(lsn, appliedLSN uint64) (pendingFreeze, pendingReclaim map[partition.PartitionID]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	kept := q.entries[:0]
	var keptBytes int64
	var nextPending map[partition.PartitionID]int
	for i := range q.entries {
		ent := q.entries[i]
		p := P(&ent)
		if p.EntryLSN() <= lsn {
			kept = append(kept, ent)
			if b := p.EntryPayloadBytes(); b > 0 {
				keptBytes += int64(b)
			}
			if !p.EntrySkip() {
				if pid := p.EntryPartID(); pid.Valid() {
					if nextPending == nil {
						nextPending = make(map[partition.PartitionID]int)
					}
					nextPending[pid]++
				}
				if op, isCtrl := p.EntryControlOp(); isCtrl {
					switch op {
					case OpFreeze:
						if pendingFreeze == nil {
							pendingFreeze = make(map[partition.PartitionID]bool)
						}
						pendingFreeze[p.EntryPartID()] = true
					case OpReclaim:
						if pendingReclaim == nil {
							pendingReclaim = make(map[partition.PartitionID]bool)
						}
						pendingReclaim[p.EntryPartID()] = true
					}
				}
			}
		}
	}
	if len(kept) < len(q.entries) {
		clear(q.entries[len(kept):])
	}
	q.entries = kept
	q.bytes = keptBytes
	q.pendingByPart = nextPending
	if q.lastStagedLSN > lsn {
		q.lastStagedLSN = max(lsn, appliedLSN)
	}
	q.maybeCompactLocked()
	return pendingFreeze, pendingReclaim
}

// Reset discards all queued entries, releases backing slice and map storage,
// and resets lastStagedLSN to baseLSN.
func (q *ApplyQueue[E, P]) Reset(baseLSN uint64) {
	q.mu.Lock()
	clear(q.entries)
	q.entries = nil
	q.bytes = 0
	q.pendingByPart = nil
	q.headDrops = 0
	q.lastStagedLSN = baseLSN
	q.mu.Unlock()
}

// HasPendingControlOpLocked reports whether any non-skip queued control entry
// matches (partID, op). Caller must hold q.Lock().
func (q *ApplyQueue[E, P]) HasPendingControlOpLocked(partID partition.PartitionID, op byte) bool {
	for i := range q.entries {
		p := P(&q.entries[i])
		if !p.EntrySkip() && p.EntryPartID() == partID {
			if ctrlOp, isCtrl := p.EntryControlOp(); isCtrl && ctrlOp == op {
				return true
			}
		}
	}
	return false
}

// TakeUncommittedEntries marks every queued entry (data and control) with
// LSN <= upTo and !memCommitted as memCommitted = true and appends it to dst.
func (q *ApplyQueue[E, P]) TakeUncommittedEntries(upTo uint64, dst []E) []E {
	q.mu.Lock()
	for i := range q.entries {
		p := P(&q.entries[i])
		if p.EntryLSN() > upTo {
			break
		}
		if !p.EntryMemCommitted() {
			p.SetEntryMemCommitted(true)
			dst = append(dst, q.entries[i])
		}
	}
	q.mu.Unlock()
	return dst
}

// MarkSkipMatching scans up to min(limit, len(entries)) head entries and marks
// matching entries as skip = true, atomically decrementing pendingByPart when
// skip transitions from false to true.
func (q *ApplyQueue[E, P]) MarkSkipMatching(limit int, match func(i int, e *E) bool) {
	if limit <= 0 || match == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	n := min(limit, len(q.entries))
	for i := 0; i < n; i++ {
		p := P(&q.entries[i])
		if match(i, &q.entries[i]) && !p.EntrySkip() {
			p.SetEntrySkip(true)
			if pid := p.EntryPartID(); pid.Valid() && q.pendingByPart != nil {
				if rem := q.pendingByPart[pid] - 1; rem <= 0 {
					delete(q.pendingByPart, pid)
				} else {
					q.pendingByPart[pid] = rem
				}
			}
		}
	}
	if len(q.pendingByPart) == 0 {
		q.pendingByPart = nil
	}
}

func (q *ApplyQueue[E, P]) Lock()   { q.mu.Lock() }
func (q *ApplyQueue[E, P]) Unlock() { q.mu.Unlock() }

// EntriesLocked returns the live backing slice while q.Lock() is held.
// Callers must NOT mutate slice length or entry skip/partID/payloadBytes fields
// without maintaining queue accounting (use MarkSkipMatching / PopHeads / Truncate).
func (q *ApplyQueue[E, P]) EntriesLocked() []E { return q.entries }

// ApplyQueueDebugStats captures an atomic snapshot of internal ApplyQueue
// backing-slice and map state for white-box post-drain resource-return tests.
type ApplyQueueDebugStats struct {
	Len           int
	Cap           int
	HeadDrops     int
	Bytes         int64
	EntriesNil    bool
	PendingMapNil bool
}

func (q *ApplyQueue[E, P]) DebugStats() ApplyQueueDebugStats {
	q.mu.Lock()
	st := ApplyQueueDebugStats{
		Len:           len(q.entries),
		Cap:           cap(q.entries),
		HeadDrops:     q.headDrops,
		Bytes:         q.bytes,
		EntriesNil:    q.entries == nil,
		PendingMapNil: q.pendingByPart == nil,
	}
	q.mu.Unlock()
	return st
}

func (q *ApplyQueue[E, P]) maybeCompactLocked() {
	if len(q.entries) == 0 {
		q.entries = nil
		q.bytes = 0
		q.pendingByPart = nil
		q.headDrops = 0
		return
	}
	backingCap := cap(q.entries) + q.headDrops
	if backingCap >= ApplyQueueCompactMinCap && (len(q.entries)*4 <= backingCap || q.headDrops >= cap(q.entries)) {
		compacted := make([]E, len(q.entries))
		copy(compacted, q.entries)
		q.entries = compacted
		q.headDrops = 0
	}
}

// -----------------------------------------------------------------------------
// In-flight stage coordination (closes WAL append -> applyQ.Enqueue window)
// -----------------------------------------------------------------------------

// StageCoord coordinates primary WAL staging with concurrent appliers so
// applyUpTo never observes an empty ApplyQueue and advances AppliedGroupLSN
// past a GroupLSN whose WAL append completed but whose ApplyQueue entry is not
// yet registered.
type StageCoord struct {
	StagingInFlightLSN atomic.Uint64
}

// StageWithApplyHook stages payload into rt while keeping StagingInFlightLSN
// pinned from under the WAL lock until onStaged has registered the entry in
// ApplyQueue under RuntimeStage.
//
// Panic-safe: if rt.StageWithLSNHook or onStaged returns an error or panics
// after onLSN pinned StagingInFlightLSN, the defer unconditionally clears
// StagingInFlightLSN and wakes the applier when committed records are waiting
// so runApplier can never stay parked in applyWaitingOnStage.
//
// Caller must hold StageOrderMu.
func (c *StageCoord) StageWithApplyHook(
	rt *shard.Runtime,
	payload []byte,
	bypassAdmission bool,
	onStaged func(id shard.RecordID, resetGen uint64) error,
) (shard.Staged, error) {
	var (
		pinnedLSN uint64
		pinned    bool
	)
	defer func() {
		if pinned {
			c.StagingInFlightLSN.Store(0)
			pinned = false
			if rt != nil && (rt.CommittedLSN() >= pinnedLSN || rt.AppliedLSN() < rt.CommittedLSN()) {
				rt.WakeApplier()
			}
		}
	}()
	st, err := rt.StageWithLSNHook(
		payload,
		bypassAdmission,
		func(lsn uint64) {
			if lsn > 0 {
				c.StagingInFlightLSN.Store(lsn)
				pinnedLSN = lsn
				pinned = true
			}
		},
		func(id shard.RecordID) error {
			hookErr := onStaged(id, rt.ResetGen())
			if hookErr == nil {
				c.StagingInFlightLSN.Store(0)
				pinned = false
			}
			return hookErr
		},
	)
	if err == nil && pinnedLSN != 0 && rt != nil && rt.CommittedLSN() >= pinnedLSN {
		rt.WakeApplier()
	}
	return st, err
}

// ClampUpToByInFlight clamps upTo below any currently in-flight staged LSN and
// reports whether clamping occurred.
func (c *StageCoord) ClampUpToByInFlight(upTo uint64) (uint64, bool) {
	if inflight := c.StagingInFlightLSN.Load(); inflight > 0 && inflight <= upTo {
		return inflight - 1, true
	}
	return upTo, false
}

func (c *StageCoord) ResetStageCoord() {
	c.StagingInFlightLSN.Store(0)
}

// -----------------------------------------------------------------------------
// Shared watermarks, apply notifications, and coalesced commit persistence
// -----------------------------------------------------------------------------

type persistFlight struct {
	done chan struct{}
	err  error
}

// ApplyNotify holds group-level GroupLSN watermarks, broadcast wakeup
// notifications for AppliedGroupLSN advancement, and single-flight coalesced
// FlushWAL + PersistCommit coordination.
type ApplyNotify struct {
	AppliedGroupLSN    atomic.Uint64
	committedLSN       atomic.Uint64
	persistedCommitLSN atomic.Uint64

	// applyNotifyMu is a strict leaf lock guarding applyNotifyCh.
	applyNotifyMu sync.Mutex
	applyNotifyCh chan struct{}

	// persistCommitMu is always unlocked before waiting on <-flight.done or
	// calling rt.FlushWAL / rt.PersistCommit.
	persistCommitMu     sync.Mutex
	persistCommitFlight *persistFlight
}

func (n *ApplyNotify) AdvanceAppliedGroupLSN(lsn uint64) {
	for {
		cur := n.AppliedGroupLSN.Load()
		if lsn <= cur {
			return
		}
		if n.AppliedGroupLSN.CompareAndSwap(cur, lsn) {
			n.NotifyApplied()
			return
		}
	}
}

func (n *ApplyNotify) AdvanceCommittedLSN(lsn uint64) {
	for {
		cur := n.committedLSN.Load()
		if lsn <= cur || n.committedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (n *ApplyNotify) TruncateCommittedLSN(lsn uint64) {
	for {
		cur := n.committedLSN.Load()
		if cur <= lsn || n.committedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (n *ApplyNotify) TrackedCommittedLSN() uint64 {
	return n.committedLSN.Load()
}

func (n *ApplyNotify) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := n.persistedCommitLSN.Load()
		if lsn <= cur || n.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (n *ApplyNotify) MinNonTruncatableLSN() uint64 {
	return max(n.AppliedGroupLSN.Load(), n.persistedCommitLSN.Load())
}

// ResetAppliedAndWatermarks resets committedLSN and persistedCommitLSN to
// baseLSN, clamps AppliedGroupLSN down if > baseLSN, and wakes waiters.
func (n *ApplyNotify) ResetAppliedAndWatermarks(baseLSN uint64) {
	n.committedLSN.Store(baseLSN)
	n.persistedCommitLSN.Store(baseLSN)
	for {
		cur := n.AppliedGroupLSN.Load()
		if cur <= baseLSN || n.AppliedGroupLSN.CompareAndSwap(cur, baseLSN) {
			break
		}
	}
	n.NotifyApplied()
}

// ResetAllWatermarks zeros AppliedGroupLSN, committedLSN, and
// persistedCommitLSN (e.g. during WipeForInstall / hideAndResetGroupInDB) and
// wakes any waiters.
func (n *ApplyNotify) ResetAllWatermarks() {
	n.AppliedGroupLSN.Store(0)
	n.committedLSN.Store(0)
	n.persistedCommitLSN.Store(0)
	n.NotifyApplied()
}

func (n *ApplyNotify) NotifyApplied() {
	n.applyNotifyMu.Lock()
	if n.applyNotifyCh != nil {
		close(n.applyNotifyCh)
		n.applyNotifyCh = nil
	}
	n.applyNotifyMu.Unlock()
}

func (n *ApplyNotify) AppliedWaitChan() <-chan struct{} {
	n.applyNotifyMu.Lock()
	ch := n.applyNotifyCh
	if ch == nil {
		ch = make(chan struct{})
		n.applyNotifyCh = ch
	}
	n.applyNotifyMu.Unlock()
	return ch
}

// BlockPersistFlightForTest installs a synthetic in-flight persist commit
// barrier so tests can deterministically exercise waiter cancellation while a
// leader flight is active. Call the returned release function to unblock.
func (n *ApplyNotify) BlockPersistFlightForTest() func() {
	n.persistCommitMu.Lock()
	blocker := &persistFlight{done: make(chan struct{})}
	n.persistCommitFlight = blocker
	n.persistCommitMu.Unlock()
	return func() {
		n.persistCommitMu.Lock()
		if n.persistCommitFlight == blocker {
			n.persistCommitFlight = nil
		}
		n.persistCommitMu.Unlock()
		close(blocker.done)
	}
}

// PersistCommitCoalesced runs FlushWAL (when needed) and PersistCommit for at
// least minLSN (advancing through the latest CommittedLSN) under a single-flight
// leader per partition group so concurrent WaitApplied and FlushUpTo callers
// share one wal.ckpt fsync.
func (n *ApplyNotify) PersistCommitCoalesced(
	ctx context.Context,
	rt *shard.Runtime,
	hasWAL bool,
	minLSN uint64,
) error {
	for {
		if rt.PersistedCommittedLSN() >= minLSN {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}

		n.persistCommitMu.Lock()
		if rt.PersistedCommittedLSN() >= minLSN {
			n.persistCommitMu.Unlock()
			return nil
		}
		flight := n.persistCommitFlight
		if flight != nil {
			n.persistCommitMu.Unlock()
			select {
			case <-flight.done:
				if flight.err != nil && rt.PersistedCommittedLSN() < minLSN {
					return flight.err
				}
				continue
			case <-ctx.Done():
				return contextCauseOrErr(ctx)
			}
		}
		flight = &persistFlight{done: make(chan struct{})}
		n.persistCommitFlight = flight
		n.persistCommitMu.Unlock()

		var err error
		panicked := true
		func() {
			defer func() {
				if panicked && err == nil {
					err = errors.New("cluster: persistCommitCoalesced panicked")
				}
				n.persistCommitMu.Lock()
				if n.persistCommitFlight == flight {
					n.persistCommitFlight = nil
				}
				n.persistCommitMu.Unlock()
				flight.err = err
				close(flight.done)
			}()

			target := max(minLSN, rt.CommittedLSN())
			if hasWAL && rt.DurableLSN() < target {
				if ferr := rt.FlushWAL(); ferr != nil {
					err = ferr
					return
				}
			}
			// Re-read CommittedLSN after FlushWAL so commits that arrived during
			// WAL flush are persisted in the same wal.ckpt sync.
			target = max(target, rt.CommittedLSN())
			err = rt.PersistCommit(target)
			panicked = false
		}()

		return err
	}
}

func (n *ApplyNotify) WaitApplied(
	ctx context.Context,
	rt *shard.Runtime,
	hasWAL, deferEngineApply bool,
	st shard.Staged,
	nonTransientErr func() error,
	mapErr func(error) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if mapErr == nil {
		mapErr = func(err error) error { return err }
	}
	for n.AppliedGroupLSN.Load() < st.ID.LSN {
		if rt.ResetGen() != st.ResetGen || rt.Fenced() || rt.Wiping() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
		}
		if rt.Closed() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
		}
		if err := rt.UnhealthyError(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
		if rt.Installing() || rt.NeedsCatchup() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, wire.ErrNeedCatchup)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
		}

		if rt.PersistedCommittedLSN() < st.ID.LSN {
			if err := n.PersistCommitCoalesced(ctx, rt, hasWAL, st.ID.LSN); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapErr(err))
			}
		}

		if !deferEngineApply {
			// ApplyModeManual has no background runApplier goroutine; step apply directly.
			if rt.PersistedCommittedLSN() >= st.ID.LSN {
				if _, _, err := rt.StepApplyUpToWithGen(ctx, st.ID.LSN, st.ResetGen); err != nil {
					return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapErr(err))
				}
			}
			if n.AppliedGroupLSN.Load() >= st.ID.LSN {
				break
			}
			if rt.ResetGen() != st.ResetGen || rt.Fenced() || rt.Wiping() {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
			}
			if rt.Closed() {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
			}
			if err := rt.UnhealthyError(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
			}
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
			}
			tm := time.NewTimer(time.Millisecond)
			select {
			case <-tm.C:
			case <-ctx.Done():
				tm.Stop()
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
			}
			continue
		}

		waitCh := n.AppliedWaitChan()
		if n.AppliedGroupLSN.Load() >= st.ID.LSN {
			break
		}
		if rt.ResetGen() != st.ResetGen || rt.Fenced() || rt.Wiping() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
		}
		if rt.Closed() {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
		}
		if err := rt.UnhealthyError(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
		if nonTransientErr != nil {
			if err := nonTransientErr(); err != nil && n.AppliedGroupLSN.Load() < st.ID.LSN {
				return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapErr(err))
			}
		}
		rt.WakeApplier()

		tm := time.NewTimer(5 * time.Millisecond)
		select {
		case <-waitCh:
			tm.Stop()
		case <-tm.C:
		case <-ctx.Done():
			tm.Stop()
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, contextCauseOrErr(ctx))
		}
	}
	return nil
}

// FlushUpTo persists and applies committed records strictly up to
// min(targetLSN, CommittedLSN()) rather than chasing a moving CommittedLSN.
func (n *ApplyNotify) FlushUpTo(
	ctx context.Context,
	rt *shard.Runtime,
	hasWAL, deferEngineApply bool,
	targetLSN uint64,
	nonTransientErr func() error,
	mapErr func(error) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if mapErr == nil {
		mapErr = func(err error) error { return err }
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if rt.Closed() {
		return engine.ErrEngineClosed
	}
	if rt.Wiping() {
		return engine.ErrFenced
	}
	if err := rt.UnhealthyError(); err != nil {
		return err
	}
	if rt.Installing() || rt.NeedsCatchup() {
		return wire.ErrNeedCatchup
	}
	if targetLSN == 0 {
		return nil
	}
	startResetGen := rt.ResetGen()
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if rt.Closed() {
			return engine.ErrEngineClosed
		}
		if rt.Wiping() || rt.ResetGen() != startResetGen {
			return engine.ErrFenced
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if rt.Installing() || rt.NeedsCatchup() {
			return wire.ErrNeedCatchup
		}
		needTarget := min(targetLSN, rt.CommittedLSN())
		if needTarget == 0 || n.AppliedGroupLSN.Load() >= needTarget {
			return nil
		}

		if rt.PersistedCommittedLSN() < needTarget {
			if err := n.PersistCommitCoalesced(ctx, rt, hasWAL, needTarget); err != nil {
				return mapErr(err)
			}
		}

		if !deferEngineApply {
			// ApplyModeManual has no background runApplier goroutine; step apply directly.
			if rt.PersistedCommittedLSN() >= needTarget {
				progressed, needRetry, err := rt.StepApplyUpTo(ctx, needTarget)
				if err != nil {
					return mapErr(err)
				}
				if n.AppliedGroupLSN.Load() >= needTarget {
					return nil
				}
				if progressed && !needRetry {
					continue
				}
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
			continue
		}

		waitCh := n.AppliedWaitChan()
		if n.AppliedGroupLSN.Load() >= needTarget {
			return nil
		}
		if rt.Closed() {
			return engine.ErrEngineClosed
		}
		if rt.Wiping() || rt.ResetGen() != startResetGen {
			return engine.ErrFenced
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if nonTransientErr != nil {
			if err := nonTransientErr(); err != nil && n.AppliedGroupLSN.Load() < needTarget {
				return mapErr(err)
			}
		}
		rt.WakeApplier()

		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-waitCh:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return contextCauseOrErr(ctx)
		}
	}
}

func (n *ApplyNotify) FlushReplicated(
	ctx context.Context,
	rt *shard.Runtime,
	flushFn func() error,
	hasLastApplyErr func() bool,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := rt.UnhealthyError(); err != nil {
		return err
	}
	if rt.Installing() || rt.NeedsCatchup() {
		return wire.ErrNeedCatchup
	}

	target := rt.CommittedLSN()
	if target == 0 && (hasLastApplyErr == nil || !hasLastApplyErr()) {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if rt.Closed() {
			return engine.ErrEngineClosed
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if rt.Installing() || rt.NeedsCatchup() {
			return wire.ErrNeedCatchup
		}
		needTarget := min(target, rt.CommittedLSN())
		if (needTarget == 0 || rt.AppliedLSN() >= needTarget) && (hasLastApplyErr == nil || !hasLastApplyErr()) {
			return nil
		}

		done, getErr, _, ok := rt.StartOrJoinSharedFlush(flushFn)
		if !ok {
			return engine.ErrEngineClosed
		}

		select {
		case <-done:
			if err := getErr(); err != nil {
				return err
			}
			if rt.Closed() {
				return engine.ErrEngineClosed
			}
			if err := rt.UnhealthyError(); err != nil {
				return err
			}
			if rt.Installing() || rt.NeedsCatchup() {
				return wire.ErrNeedCatchup
			}
			needTarget = min(target, rt.CommittedLSN())
			if (needTarget == 0 || rt.AppliedLSN() >= needTarget) && (hasLastApplyErr == nil || !hasLastApplyErr()) {
				return nil
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}
