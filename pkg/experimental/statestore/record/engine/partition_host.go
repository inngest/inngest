package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// PartitionHost abstracts the replication log, fencing, and partition sequence
// host when Engine runs as a logical partition inside a multi-partition group
// (e.g., Phase 6.1c RunGroup) instead of owning a private shard.Runtime.
type PartitionHost interface {
	// StageOp assigns a physical GroupLSN and logical PartitionSeq and invokes
	// onStaged(lsn, seq) while holding the host's staging ordering lock so
	// overlay enqueue order matches WAL order.
	//
	// Borrowed-slice contract: payload is borrowed ONLY for the synchronous
	// duration of StageOp (it may back a pooled runOBuf); implementations MUST
	// copy payload before returning if they retain it for async WAL flush,
	// replication hooks, or tail publication.
	StageOp(
		ctx context.Context,
		payload []byte,
		bypassAdmission bool,
		onStaged func(lsn uint64, seq partition.PartitionSeq) error,
	) (lsn uint64, seq partition.PartitionSeq, resetGen uint64, finish func(context.Context) error, err error)
	// WaitCommitted blocks until lsn is committed (or resetGen changes).
	WaitCommitted(ctx context.Context, lsn, resetGen uint64) error
	// CommittedLSN returns the current committed GroupLSN.
	CommittedLSN() uint64
	// ResetGen returns the current truncation/reset generation.
	ResetGen() uint64
	// IsFenced reports whether the partition is currently fenced.
	IsFenced() bool
	// UnhealthyError returns any latched fatal storage error.
	UnhealthyError() error
	// CheckWriteAdmission checks node/group write admission limits.
	CheckWriteAdmission() error
}

// WithPartitionHost attaches an external PartitionHost to Engine so primary
// writes stage through host into runOverlay (with PartitionSeq driving
// RecordSections.RunLSN and hotRunHeader.LastMutSeq) without requiring a
// private WAL.
func WithPartitionHost(host PartitionHost) Option {
	return func(c *engineConfig) {
		c.partHost = host
	}
}

// useOverlay reports whether Engine routes primary mutations through runOverlay
// (true whenever a WAL or PartitionHost is configured; false in WAL-less
// standalone mode which preserves the zero-overhead direct slab path).
func (e *Engine) useOverlay() bool {
	return e.hasWAL() || e.partHost != nil
}

// StagePartitionOp stages an already-WAL-appended Run mutation payload at
// (lsn, seq) into Engine's runOverlay (used by multi-partition follower
// replication and group replay).
func (e *Engine) StagePartitionOp(lsn uint64, seq partition.PartitionSeq, payload []byte) error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if !seq.Valid() {
		return partition.ErrInvalidPartitionSeq
	}
	return e.addReplicatedOverlay(lsn, seq, payload)
}

// ApplyPartitionOp decodes and directly materializes a single committed Run
// mutation payload at (lsn, seq) into RunIndex + off-heap slabs (advancing
// PartitionSeq floors atomically). If the operation is already queued in
// runOverlay, it is unlinked atomically with materialization.
func (e *Engine) ApplyPartitionOp(ctx context.Context, lsn uint64, seq partition.PartitionSeq, payload []byte) error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if !seq.Valid() {
		return partition.ErrInvalidPartitionSeq
	}
	if ctx == nil {
		ctx = context.Background()
	}
	term := uint64(0)
	if e.rt != nil {
		term = e.rt.Term()
	}
	d, err := decodeWALRecord(wal.Record{
		Type:    wal.RecRunOp,
		ShardID: e.shardID,
		Term:    term,
		LSN:     lsn,
		Payload: payload,
	})
	if err != nil {
		return err
	}
	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)

	var fakeRec *runOverlayRec
	// If this exact LSN is at the head of applyQ, reuse and unlink it atomically.
	e.applyQ.mu.Lock()
	if e.applyQ.head != nil && e.applyQ.head.lsn == lsn {
		fakeRec = e.applyQ.head
	}
	e.applyQ.mu.Unlock()

	if fakeRec != nil {
		if err := e.applyOverlayRec(ctx, fakeRec, false); err != nil {
			if !fakeRec.inSprig.Load() {
				// RunIndex mutation + sp.overlay unlink already succeeded (e.g.,
				// post-mutation cold.DeleteRunWithLSN failed after pinning
				// unpersistedColdDeletes). Keep applyQ in bijection with sp.overlay.
				e.applyQ.mu.Lock()
				e.applyQ.dequeueLocked(fakeRec)
				if lsn > e.applyQ.appliedLSN.Load() {
					e.applyQ.appliedLSN.Store(lsn)
				}
				e.partSeq.AdvanceFloor(seq)
				e.applyQ.mu.Unlock()
				advanceAtomicMax(&e.appliedPartSeq, uint64(seq))
				advanceAtomicMax(&e.committedPartSeq, uint64(seq))
				e.releaseOverlayRec(fakeRec)
			}
			return err
		}
		e.applyQ.mu.Lock()
		e.applyQ.dequeueLocked(fakeRec)
		if lsn > e.applyQ.appliedLSN.Load() {
			e.applyQ.appliedLSN.Store(lsn)
		}
		e.partSeq.AdvanceFloor(seq)
		e.applyQ.mu.Unlock()
		advanceAtomicMax(&e.appliedPartSeq, uint64(seq))
		advanceAtomicMax(&e.committedPartSeq, uint64(seq))
		e.releaseOverlayRec(fakeRec)
		return nil
	}

	tmp := &runOverlayRec{
		lsn:     lsn,
		partSeq: seq,
		runID:   d.runID,
		subOp:   d.subOp,
		decoded: d,
	}
	if err := e.applyDecodedWALRecordWithOverlay(ctx, &d, e.catchupColdFlushedLSN, false, false, tmp); err != nil {
		return err
	}
	e.applyQ.mu.Lock()
	if lsn > e.applyQ.appliedLSN.Load() {
		e.applyQ.appliedLSN.Store(lsn)
	}
	e.partSeq.AdvanceFloor(seq)
	e.applyQ.mu.Unlock()
	advanceAtomicMax(&e.appliedPartSeq, uint64(seq))
	advanceAtomicMax(&e.committedPartSeq, uint64(seq))
	return nil
}

// ApplyOverlayUpTo drains a bounded prefix of committed overlay records
// (lsn <= min(upToLSN, committedLSN)) into RunIndex + off-heap slabs with
// atomic per-record visibility handoff under sp.mu.Lock().
func (e *Engine) ApplyOverlayUpTo(upToLSN uint64) shard.ApplyResult {
	if e.closed.Load() {
		return shard.ApplyResult{Err: ErrEngineClosed}
	}
	if e.rt != nil && e.rt.Installing() {
		return shard.ApplyResult{Err: ErrFenced}
	}

	q := e.applyQ
	q.mu.Lock()
	limit := min(upToLSN, q.committedLSN.Load())
	curApplied := q.appliedLSN.Load()
	snapGen := q.gen
	if limit == 0 {
		q.mu.Unlock()
		return shard.ApplyResult{AppliedThrough: curApplied}
	}

	var batchBuf [64]*runOverlayRec
	batch := batchBuf[:0]
	for cur := q.head; cur != nil && cur.lsn <= limit && len(batch) < maxRunOverlayApplyBatch; cur = cur.qNext {
		batch = append(batch, cur)
	}
	markerTarget := min(limit, q.lastLSN.Load())
	q.mu.Unlock()

	if len(batch) == 0 {
		if markerTarget > curApplied {
			q.mu.Lock()
			if q.gen == snapGen && markerTarget > q.appliedLSN.Load() {
				q.appliedLSN.Store(markerTarget)
			}
			applied := q.appliedLSN.Load()
			q.mu.Unlock()
			return shard.ApplyResult{AppliedThrough: applied}
		}
		return shard.ApplyResult{AppliedThrough: curApplied}
	}

	e.beginApplyingOverlayBatch(batch, batch[len(batch)-1].lsn)
	defer e.finishApplyingBatch()

	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)

	inRecovery := e.inWALRecovery.Load()
	ctx := context.Background()
	appliedThrough := curApplied

	for _, rec := range batch {
		if e.closed.Load() {
			return shard.ApplyResult{
				AppliedThrough: appliedThrough,
				Err:            ErrEngineClosed,
			}
		}
		if e.rt != nil && e.rt.Installing() {
			return shard.ApplyResult{
				AppliedThrough: appliedThrough,
				Err:            ErrFenced,
			}
		}
		if hook := e.getApplyHook(); hook != nil {
			hookRec := rec.decoded.rec
			hookRec.Payload = rec.payload
			err := func() error {
				e.inApplyCallback.Add(1)
				defer e.inApplyCallback.Add(-1)
				return hook(hookRec)
			}()
			if err != nil {
				return shard.ApplyResult{
					AppliedThrough: appliedThrough,
					Err:            err,
				}
			}
		}
		if inRecovery {
			e.recovery.walRecords++
			e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
		}
		recLSN := rec.lsn
		if err := e.applyOverlayRec(ctx, rec, inRecovery); err != nil {
			if !rec.inSprig.Load() {
				// RunIndex mutation + sp.overlay unlink already succeeded (e.g.,
				// post-mutation cold.DeleteRunWithLSN failed after pinning
				// unpersistedColdDeletes). Keep applyQ in bijection with sp.overlay.
				q.mu.Lock()
				q.dequeueLocked(rec)
				if q.gen == snapGen && recLSN > q.appliedLSN.Load() {
					q.appliedLSN.Store(recLSN)
				}
				q.mu.Unlock()
				if rec.partSeq.Valid() {
					advanceAtomicMax(&e.appliedPartSeq, uint64(rec.partSeq))
					advanceAtomicMax(&e.committedPartSeq, uint64(rec.partSeq))
				}
				e.releaseOverlayRec(rec)
				appliedThrough = recLSN
			}
			res := shard.ApplyResult{
				AppliedThrough: appliedThrough,
				Err:            err,
			}
			// Leave rec in sp.overlay[runID] and applyQ so shard.Runtime can
			// persist commit + call SpillForHeadroom and retry cleanly.
			if rec.inSprig.Load() && e.cold != nil && (errors.Is(err, ErrOutOfMemory) || errors.Is(err, ErrIndexFull)) {
				res.NeedPersistedCommit = batch[len(batch)-1].lsn
			}
			return res
		}

		// Record is now materialized into RunIndex + unlinked from sp.overlay;
		// dequeue from applyQ, advance watermarks, and drop overlay ref.
		q.mu.Lock()
		q.dequeueLocked(rec)
		if q.gen == snapGen && recLSN > q.appliedLSN.Load() {
			q.appliedLSN.Store(recLSN)
		}
		q.mu.Unlock()
		if rec.partSeq.Valid() {
			advanceAtomicMax(&e.appliedPartSeq, uint64(rec.partSeq))
			advanceAtomicMax(&e.committedPartSeq, uint64(rec.partSeq))
		}
		e.releaseOverlayRec(rec)

		if e.catchupColdFlushedLSN != nil && recLSN > e.catchupColdMaxFlushedLSN {
			e.setCatchupColdFlushed(nil, 0)
		}
		appliedThrough = recLSN
		if sim.PointHookActive() {
			func() {
				e.inApplyCallback.Add(1)
				defer e.inApplyCallback.Add(-1)
				sim.BuggifyYield("engine.apply.after_record")
			}()
		} else {
			sim.BuggifyYield("engine.apply.after_record")
		}
	}

	if inRecovery {
		e.recovery.peakHotBytes = max(e.recovery.peakHotBytes, e.alloc.AllocatedBytes())
	}

	// If no further queued records remain <= limit, advance past any trailing
	// committed control records (e.g., RecTermBarrier).
	q.mu.Lock()
	if q.gen == snapGen && (q.head == nil || q.head.lsn > limit) {
		mt := min(limit, q.lastLSN.Load())
		if mt > q.appliedLSN.Load() {
			q.appliedLSN.Store(mt)
		}
		appliedThrough = q.appliedLSN.Load()
	}
	q.mu.Unlock()

	if appliedThrough > 0 && !inRecovery {
		e.maybeKickPressureMaint()
	}

	return shard.ApplyResult{AppliedThrough: appliedThrough}
}

// AdvanceOverlayCommit advances the overlay's committed LSN watermark
// monotonically and, when running in PartitionHost mode, refreshes
// committedPartSeq across committed queued records.
func (e *Engine) AdvanceOverlayCommit(lsn uint64) {
	if e.applyQ == nil {
		return
	}
	advanceAtomicMax(&e.applyQ.committedLSN, lsn)
	if e.partHost != nil {
		e.applyQ.mu.Lock()
		var maxSeq partition.PartitionSeq
		for cur := e.applyQ.head; cur != nil && cur.lsn <= lsn; cur = cur.qNext {
			if cur.partSeq > maxSeq {
				maxSeq = cur.partSeq
			}
		}
		e.applyQ.mu.Unlock()
		if maxSeq.Valid() {
			advanceAtomicMax(&e.committedPartSeq, uint64(maxSeq))
		}
	}
}

// TruncateOverlay drops every uncommitted overlay record with lsn > afterLSN
// from applyQ, rewinds partSeq to the last surviving record's seq (or
// AppliedPartSeq when empty), unlinks each dropped record from sp.overlay,
// and releases its overlay reference.
func (e *Engine) TruncateOverlay(afterLSN uint64) {
	if e.applyQ == nil {
		return
	}
	q := e.applyQ
	var dropped []*runOverlayRec

	q.mu.Lock()
	q.gen++
	for cur := q.tail; cur != nil && cur.lsn > afterLSN; {
		prev := cur.qPrev
		q.dequeueLocked(cur)
		dropped = append(dropped, cur)
		cur = prev
	}
	if q.lastLSN.Load() > afterLSN {
		q.lastLSN.Store(afterLSN)
	}
	// Rewind partSeq to the highest surviving queued or applied PartitionSeq.
	rewindSeq := partition.PartitionSeq(e.appliedPartSeq.Load())
	if q.tail != nil && q.tail.partSeq > rewindSeq {
		rewindSeq = q.tail.partSeq
	}
	e.partSeq.Reset(rewindSeq)
	q.mu.Unlock()

	for _, rec := range dropped {
		if e.index != nil && !e.closed.Load() {
			hint := uint32(e.index.SprigFor(rec.runID))
			e.lifecycleMu.RLock(hint)
			if !e.closed.Load() {
				if sp, _, ok := e.index.tryLockSprig(rec.runID); ok {
					sp.unlinkOverlayLocked(rec)
					sp.mu.Unlock()
				}
			}
			e.lifecycleMu.RUnlock(hint)
		}
		e.releaseOverlayRec(rec)
	}
}

// ResetOverlay discards all staged overlay records and resets watermarks to
// (baseLSN, baseSeq).
func (e *Engine) ResetOverlay(baseLSN uint64, baseSeq partition.PartitionSeq) {
	e.resetOverlayWithSeq(baseLSN, baseSeq, true)
}

func (e *Engine) resetOverlayWithSeq(baseLSN uint64, baseSeq partition.PartitionSeq, resetSeq bool) {
	if e.applyQ == nil {
		return
	}
	q := e.applyQ
	var dropped []*runOverlayRec

	q.mu.Lock()
	q.gen++
	for cur := q.head; cur != nil; {
		next := cur.qNext
		q.dequeueLocked(cur)
		dropped = append(dropped, cur)
		cur = next
	}
	q.appliedLSN.Store(baseLSN)
	q.committedLSN.Store(baseLSN)
	q.persistedLSN.Store(baseLSN)
	q.lastLSN.Store(baseLSN)
	if resetSeq {
		e.partSeq.Reset(baseSeq)
		e.appliedPartSeq.Store(uint64(baseSeq))
		e.committedPartSeq.Store(uint64(baseSeq))
	} else {
		e.partSeq.Reset(partition.PartitionSeq(e.appliedPartSeq.Load()))
	}
	q.mu.Unlock()

	for _, rec := range dropped {
		if e.index != nil && !e.closed.Load() {
			hint := uint32(e.index.SprigFor(rec.runID))
			e.lifecycleMu.RLock(hint)
			if !e.closed.Load() {
				if sp, _, ok := e.index.tryLockSprig(rec.runID); ok {
					sp.unlinkOverlayLocked(rec)
					sp.mu.Unlock()
				}
			}
			e.lifecycleMu.RUnlock(hint)
		}
		e.releaseOverlayRec(rec)
	}
}

// drainOverlayAllLocked detaches and releases all overlay recs from applyQ
// while caller holds e.lifecycleMu.LockAll() (before RunIndex.Reset() wipes
// sp.overlay).
func (e *Engine) drainOverlayAllLocked() {
	if e.applyQ == nil {
		return
	}
	q := e.applyQ
	var dropped []*runOverlayRec
	q.mu.Lock()
	q.gen++
	for cur := q.head; cur != nil; {
		next := cur.qNext
		q.dequeueLocked(cur)
		dropped = append(dropped, cur)
		cur = next
	}
	q.mu.Unlock()
	for _, rec := range dropped {
		rec.inSprig.Store(false)
		rec.runPrev = nil
		rec.runNext = nil
		e.releaseOverlayRec(rec)
	}
}

// AdvancePartitionSeqFloor raises the engine's PartitionSeq watermark to at
// least seq (used on checkpoint recovery, snapshot install, and live migration).
func (e *Engine) AdvancePartitionSeqFloor(seq partition.PartitionSeq) {
	if !seq.Valid() {
		return
	}
	if e.applyQ != nil {
		e.applyQ.mu.Lock()
		e.partSeq.AdvanceFloor(seq)
		e.applyQ.mu.Unlock()
	}
	advanceAtomicMax(&e.appliedPartSeq, uint64(seq))
	advanceAtomicMax(&e.committedPartSeq, uint64(seq))
}

// PartSeq returns the highest PartitionSeq assigned or observed on this Engine.
func (e *Engine) PartSeq() partition.PartitionSeq {
	if e.applyQ == nil {
		return 0
	}
	e.applyQ.mu.Lock()
	seq := e.partSeq.Last()
	e.applyQ.mu.Unlock()
	return seq
}

// AppliedPartSeq returns the highest PartitionSeq materialized into RunIndex +
// off-heap slabs.
func (e *Engine) AppliedPartSeq() partition.PartitionSeq {
	return partition.PartitionSeq(e.appliedPartSeq.Load())
}

// OverlayBytes returns the total byte footprint of staged/unapplied Run
// overlay records currently held in applyQ.
func (e *Engine) OverlayBytes() int64 {
	if e.applyQ == nil {
		return 0
	}
	return e.applyQ.qBytes.Load()
}

// HasPendingOverlay reports whether any staged Run overlay records remain
// unapplied in applyQ.
func (e *Engine) HasPendingOverlay() bool {
	if e.applyQ == nil {
		return false
	}
	return e.applyQ.qCount.Load() > 0
}

// committedPartSeqForRead returns the committed PartitionSeq visible to reads
// in PartitionHost mode.
func (e *Engine) committedPartSeqForRead(c uint64, chain *runOverlayChain) partition.PartitionSeq {
	seq := max(e.appliedPartSeq.Load(), e.committedPartSeq.Load())
	if chain != nil {
		for cur := chain.head; cur != nil && cur.lsn <= c; cur = cur.runNext {
			if uint64(cur.partSeq) > seq {
				seq = uint64(cur.partSeq)
			}
		}
	}
	return partition.PartitionSeq(seq)
}

func (e *Engine) readRunLSNLocked(c uint64, chain *runOverlayChain) uint64 {
	if e.partHost != nil {
		return uint64(e.committedPartSeqForRead(c, chain))
	}
	return c
}

// checkPrimaryOverlayEntry validates primary write eligibility, health, and
// write admission without acquiring sprig locks.
func (e *Engine) checkPrimaryOverlayEntry(bypassAdmission bool) error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.partHost != nil {
		if e.partHost.IsFenced() {
			return ErrFenced
		}
		if err := e.partHost.UnhealthyError(); err != nil {
			return err
		}
		if !bypassAdmission {
			if err := e.partHost.CheckWriteAdmission(); err != nil {
				return err
			}
		}
		return nil
	}
	if e.rt != nil {
		if e.rt.Fenced() || e.rt.ReplicaOnly() {
			return ErrFenced
		}
		if err := e.rt.UnhealthyError(); err != nil {
			return err
		}
		if !bypassAdmission {
			if err := e.rt.CheckWriteAdmission(); err != nil {
				return err
			}
		}
	}
	return nil
}

// beginApplyingOverlayBatch registers the runs touched by an ApplyOverlayUpTo
// batch so concurrent cold flushes skip those runs while Apply mutates them.
func (e *Engine) beginApplyingOverlayBatch(recs []*runOverlayRec, upToLSN uint64) {
	if len(recs) == 0 {
		return
	}
	baseLSN := recs[0].lsn
	if baseLSN > 0 {
		baseLSN--
	}
	e.applyingRunsMu.Lock()
	if e.applyingRuns == nil {
		e.applyingRuns = make(map[ulid.ULID]struct{}, len(recs))
	}
	for _, r := range recs {
		e.applyingRuns[r.runID] = struct{}{}
	}
	if e.applyingBatch.Load() == 0 {
		e.applyBatchBaseLSN.Store(baseLSN)
	}
	e.applyingBatch.Add(1)
	e.applyingRunsMu.Unlock()
	_ = upToLSN
}

// checkOverlayReadEntry verifies that reads can proceed cleanly in overlay mode
// (including commit-tracked fencing checks).
func (e *Engine) checkOverlayReadEntry() error {
	if err := e.checkReadEntry(); err != nil {
		return err
	}
	if e.partHost != nil {
		if e.partHost.IsFenced() {
			return ErrFenced
		}
		if err := e.partHost.UnhealthyError(); err != nil {
			return err
		}
		return nil
	}
	if e.isCommitTracking() && e.isFenced() {
		return ErrFenced
	}
	return nil
}

// drainCommittedOverlayForRun attempts to drain committed overlay records for
// runID via shard.Runtime.StepApplyUpTo when apply is not paused. Used by
// explicit FlushRun(runID) so committed writes immediately followed by FlushRun
// materialize (and finish clearing applyingRuns) before flushing without
// spinning if apply is paused.
func (e *Engine) drainCommittedOverlayForRun(runID ulid.ULID) {
	if e.rt == nil || e.applyQ == nil || e.persistencePaused() || e.inApplyCallback.Load() > 0 {
		return
	}
	committed := e.rt.CommittedLSN()
	if committed == 0 || e.rt.AppliedLSN() >= committed {
		return
	}
	hint := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(hint)
	if e.closed.Load() {
		e.lifecycleMu.RUnlock(hint)
		return
	}
	var targetLSN uint64
	if sp, _, ok := e.index.tryRLockSprig(runID); ok {
		if sp.overlay != nil {
			if chain := sp.overlay[runID]; chain != nil {
				for cur := chain.head; cur != nil && cur.lsn <= committed; cur = cur.runNext {
					targetLSN = cur.lsn
				}
			}
		}
		sp.mu.RUnlock()
	}
	e.lifecycleMu.RUnlock(hint)
	if targetLSN == 0 {
		// Even if sp.overlay[runID] was just unlinked by an active ApplyOverlayUpTo
		// batch, runID may still be in e.applyingRuns until StepApplyUpTo returns
		// and advances rt.AppliedLSN(). Wait for the active apply batch if so.
		if !e.isRunInApplyingBatch(runID) {
			return
		}
		targetLSN = committed
	}
	ctx := e.closeCtx
	if ctx == nil {
		ctx = context.Background()
	}
	for e.rt.AppliedLSN() < targetLSN && !e.isClosing() && !e.persistencePaused() {
		progressed, _, err := e.rt.StepApplyUpTo(ctx, targetLSN)
		if err != nil {
			return
		}
		if e.rt.AppliedLSN() >= targetLSN {
			return
		}
		if !progressed {
			return
		}
	}
}

// drainCommittedOverlayBestEffort drains committed overlay records via
// shard.Runtime.StepApplyUpTo while apply makes progress (stopping immediately
// if apply is paused or stalled). Used by explicit FlushTombstones(),
// FlushAgedRuns(), ReclaimWALContext(), and FlushForPressure() so committed
// overlay deletes/writes finish materializing (and clearing applyingRuns) first.
func (e *Engine) drainCommittedOverlayBestEffort(ctx context.Context) {
	if e.rt == nil || e.applyQ == nil || e.persistencePaused() || e.inApplyCallback.Load() > 0 {
		return
	}
	if ctx == nil {
		ctx = e.closeCtx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	target := e.rt.CommittedLSN()
	for target > 0 && e.rt.AppliedLSN() < target && !e.isClosing() && !e.persistencePaused() {
		if ctx.Err() != nil {
			return
		}
		progressed, _, err := e.rt.StepApplyUpTo(ctx, target)
		if err != nil {
			return
		}
		if e.rt.AppliedLSN() >= target {
			return
		}
		if !progressed {
			return
		}
		target = e.rt.CommittedLSN()
	}
}

var _ = fmt.Errorf
