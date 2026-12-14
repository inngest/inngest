package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func init() {
	shard.RegisterErrorClassifier(ClassifyQueueError)
}

// ClassifyQueueError maps every exported and internal error sentinel from
// queue, queue/engine, and queue/engine/cold to its canonical shard.ErrorClass
// matching cluster/shardconform/error_classes_complete_test.go.
//
// Fatal storage sentinels are checked first so a fatal error can never be
// downgraded by an outer transient or validation wrapper.
func ClassifyQueueError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}

	// 1. Fatal storage errors (latch health immediately, never retry).
	if errors.Is(err, ErrRunTrackerCorrupt) ||
		errors.Is(err, ErrBadPayload) ||
		errors.Is(err, ErrColdIndexCorrupt) ||
		errors.Is(err, coldqueue.ErrCorruptData) ||
		errors.Is(err, coldqueue.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, coldqueue.ErrOutOfBlocks) {
		return shard.ClassFatalStorage, true
	}

	// 2. Runtime control-flow sentinels (lifecycle / role transitions; never latch health).
	if errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, queue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, queue.ErrNeedCatchup) ||
		errors.Is(err, ErrColdIndexClosed) ||
		errors.Is(err, ErrWaitAborted) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) {
		return shard.ClassRuntimeControl, true
	}

	// 3. Transient pressure / retryable errors (backoff retry; never latch health).
	if errors.Is(err, queue.ErrOverlayFull) ||
		errors.Is(err, queue.ErrArenaFull) ||
		errors.Is(err, ErrRunTrackerUndercount) ||
		errors.Is(err, ErrColdIndexDraining) ||
		errors.Is(err, ErrColdIndexStaleEpoch) ||
		errors.Is(err, ErrWaitTimeout) ||
		errors.Is(err, coldqueue.ErrSnapshotTooNew) ||
		errors.Is(err, errTransientColdIdxRead) ||
		errors.Is(err, errApplyQuiesced) {
		return shard.ClassTransient, true
	}

	// 4. Deterministic caller validation / logical rejection errors.
	if errors.Is(err, queue.ErrNotFound) ||
		errors.Is(err, queue.ErrDuplicateItem) ||
		errors.Is(err, queue.ErrIdempotentDuplicate) ||
		errors.Is(err, queue.ErrInvalidLease) ||
		errors.Is(err, queue.ErrItemLeased) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, queue.ErrCanceled) ||
		errors.Is(err, queue.ErrNotFenced) ||
		errors.Is(err, queue.ErrTruncateBelowCommitted) ||
		errors.Is(err, queue.ErrSuffixAlreadyApplied) ||
		errors.Is(err, queue.ErrSingletonExists) ||
		errors.Is(err, queue.ErrRunNotTracked) ||
		errors.Is(err, ErrColdIndexInvalidArg) ||
		errors.Is(err, ErrColdIndexInstallNotActive) ||
		errors.Is(err, coldqueue.ErrInvalidArg) ||
		errors.Is(err, coldqueue.ErrItemTooLarge) ||
		errors.Is(err, coldqueue.ErrSnapshotNotFound) ||
		errors.Is(err, errMutateStaleSnapshot) {
		return shard.ClassCallerValidation, true
	}

	return shard.ClassNone, false
}

// isTransientColdIndexReadErr reports whether err is a retryable cold-index
// read error that should stall Apply with backoff instead of latching health.
func isTransientColdIndexReadErr(err error) bool {
	if err == nil {
		return false
	}
	if class, ok := ClassifyQueueError(err); ok && (class == shard.ClassFatalStorage || class == shard.ClassCallerValidation) {
		return false
	}
	return errors.Is(err, errTransientColdIdxRead) ||
		errors.Is(err, ErrColdIndexDraining) ||
		errors.Is(err, ErrColdIndexStaleEpoch)
}

// isCallerValidationColdIdxErr reports whether err is a deterministic caller
// validation error from ColdIndex that must NOT be wrapped as transient or
// latched as fatal storage.
func isCallerValidationColdIdxErr(err error) bool {
	if err == nil {
		return false
	}
	class, ok := ClassifyQueueError(err)
	return ok && class == shard.ClassCallerValidation
}

// runtimeWriteGate is optionally implemented by Log adapters backed by
// *shard.Runtime so fast-fail primary write paths (such as duplicate Enqueue)
// respect paused ops, fencing, catchup, close, and fatal health state.
type runtimeWriteGate interface {
	checkPrimaryWrite() error
}

// runtimeApplyDriver is optionally implemented by Log adapters backed by
// *shard.Runtime so Table callers (waitPendingEnqueue, Table.Commit,
// Table.AdvanceCommit, waitOverlayOutcome) route commit/apply strictly through
// shard.Runtime rather than bypassing PauseAndDrainApply and the fatal health latch.
type runtimeApplyDriver interface {
	hasRuntime() bool
	advanceRuntimeCommit(lsn uint64)
	driveRuntimeApply(ctx context.Context, lsn uint64) error
	driveRuntimeApplyOnce(ctx context.Context, lsn uint64) error
	driveRuntimeCommit(ctx context.Context, lsn uint64) error
}

// ShardLogAdapter adapts a shard.Log (such as *shard.Runtime) to the queue
// engine's Log interface, allowing primary Table mutations to stage and finish
// through shard.Runtime while preserving queue sentinel error matching.
type ShardLogAdapter struct {
	log      atomic.Pointer[shard.Log]
	tablePtr *atomic.Pointer[Table]
}

var (
	_ Log                = (*ShardLogAdapter)(nil)
	_ runtimeWriteGate   = (*ShardLogAdapter)(nil)
	_ runtimeApplyDriver = (*ShardLogAdapter)(nil)
)

// NewShardLogAdapter constructs a ShardLogAdapter optionally pre-bound to log.
func NewShardLogAdapter(log shard.Log) *ShardLogAdapter {
	a := &ShardLogAdapter{}
	if log != nil {
		a.SetLog(log)
	}
	return a
}

// SetLog binds or replaces the underlying shard.Log.
func (a *ShardLogAdapter) SetLog(log shard.Log) {
	if log == nil {
		a.log.Store(nil)
		return
	}
	a.log.Store(&log)
}

func mapShardLogErr(err error, postStage bool) error {
	if err == nil {
		return nil
	}
	mapped := err
	switch {
	case errors.Is(err, shard.ErrClosed) && !errors.Is(mapped, queue.ErrClosed):
		mapped = fmt.Errorf("%w: %w", queue.ErrClosed, mapped)
	case (errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary)) && !errors.Is(mapped, queue.ErrFenced):
		mapped = fmt.Errorf("%w: %w", queue.ErrFenced, mapped)
	case errors.Is(err, shard.ErrNeedsCatchup) && !errors.Is(mapped, coldqueue.ErrNeedsCatchup):
		mapped = fmt.Errorf("%w: %w", coldqueue.ErrNeedsCatchup, mapped)
	}
	if postStage && errors.Is(err, shard.ErrMutationOutcomeUnknown) && !errors.Is(mapped, queue.ErrMutationOutcomeUnknown) {
		mapped = fmt.Errorf("%w: %w", queue.ErrMutationOutcomeUnknown, mapped)
	}
	return mapped
}

// Stage implements Log by delegating to the bound shard.Log.
func (a *ShardLogAdapter) Stage(payload []byte) (Staged, error) {
	lp := a.log.Load()
	if lp == nil || *lp == nil {
		return Staged{}, queue.ErrFenced
	}
	if rt, ok := (*lp).(*shard.Runtime); ok {
		if rt.Closed() {
			return Staged{}, queue.ErrClosed
		}
		if err := rt.UnhealthyError(); err != nil {
			return Staged{}, err
		}
		if rt.Fenced() || rt.ReplicaOnly() {
			return Staged{}, queue.ErrFenced
		}
		var st shard.Staged
		err := rt.WithEngine(func(shard.Engine) error {
			if rt.Fenced() || rt.ReplicaOnly() {
				return shard.ErrFenced
			}
			if a.tablePtr != nil {
				tbl := a.tablePtr.Load()
				if tbl == nil {
					return shard.ErrFenced
				}
				if applyErr := tbl.LastApplyError(); applyErr != nil && !isCallerValidationColdIdxErr(applyErr) {
					return shard.ErrFenced
				}
			}
			var stageErr error
			st, stageErr = rt.Stage(payload)
			return stageErr
		})
		if err != nil {
			return Staged{}, mapShardLogErr(err, false)
		}
		return Staged{
			LSN:      st.ID.LSN,
			Seq:      st.ID.StageGen,
			ResetGen: st.ResetGen,
			Append:   st.Append,
			Record:   st.Record,
		}, nil
	}
	st, err := (*lp).Stage(payload)
	if err != nil {
		return Staged{}, mapShardLogErr(err, false)
	}
	return Staged{
		LSN:      st.ID.LSN,
		Seq:      st.ID.StageGen,
		ResetGen: st.ResetGen,
		Append:   st.Append,
		Record:   st.Record,
	}, nil
}

func (a *ShardLogAdapter) runtime() *shard.Runtime {
	lp := a.log.Load()
	if lp == nil || *lp == nil {
		return nil
	}
	rt, _ := (*lp).(*shard.Runtime)
	return rt
}

func (a *ShardLogAdapter) hasRuntime() bool {
	return a.runtime() != nil
}

func (a *ShardLogAdapter) checkPrimaryWrite() error {
	lp := a.log.Load()
	if lp == nil || *lp == nil {
		return queue.ErrFenced
	}
	rt, ok := (*lp).(*shard.Runtime)
	if !ok {
		return nil
	}
	if rt.Closed() {
		return queue.ErrClosed
	}
	if err := rt.UnhealthyError(); err != nil {
		return err
	}
	if rt.Fenced() || rt.ReplicaOnly() {
		return queue.ErrFenced
	}
	if rt.NeedsCatchup() || rt.Installing() {
		return mapShardLogErr(shard.ErrNeedsCatchup, false)
	}
	err := rt.WithEngine(func(shard.Engine) error {
		if rt.Fenced() || rt.ReplicaOnly() {
			return shard.ErrFenced
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if a.tablePtr != nil {
			tbl := a.tablePtr.Load()
			if tbl == nil {
				return shard.ErrFenced
			}
			if applyErr := tbl.LastApplyError(); applyErr != nil && !isCallerValidationColdIdxErr(applyErr) {
				return shard.ErrFenced
			}
		}
		return nil
	})
	return mapShardLogErr(err, false)
}

func (a *ShardLogAdapter) advanceRuntimeCommit(lsn uint64) {
	if rt := a.runtime(); rt != nil {
		rt.AdvanceCommit(lsn)
	}
}

func (a *ShardLogAdapter) driveRuntimeApply(ctx context.Context, lsn uint64) error {
	rt := a.runtime()
	if rt == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for rt.AppliedLSN() < lsn {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rt.Closed() {
			return queue.ErrClosed
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if rt.NeedsCatchup() || rt.Installing() {
			return mapShardLogErr(shard.ErrNeedsCatchup, false)
		}
		if rt.CommittedLSN() < lsn {
			return queue.ErrFenced
		}
		progressed, needRetry, err := rt.StepApplyUpTo(ctx, lsn)
		if err != nil {
			if needRetry {
				rt.WakeApplier()
			}
			return mapShardLogErr(err, false)
		}
		if rt.AppliedLSN() >= lsn {
			return nil
		}
		if needRetry || !progressed {
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
		}
	}
	return nil
}

func (a *ShardLogAdapter) driveRuntimeApplyOnce(ctx context.Context, lsn uint64) error {
	rt := a.runtime()
	if rt == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for rt.AppliedLSN() < lsn {
		if err := ctx.Err(); err != nil {
			return err
		}
		if rt.Closed() {
			return queue.ErrClosed
		}
		if err := rt.UnhealthyError(); err != nil {
			return err
		}
		if rt.NeedsCatchup() || rt.Installing() {
			return mapShardLogErr(shard.ErrNeedsCatchup, false)
		}
		if rt.CommittedLSN() < lsn {
			return queue.ErrFenced
		}
		progressed, needRetry, err := rt.StepApplyUpTo(ctx, lsn)
		if err != nil {
			if needRetry {
				rt.WakeApplier()
			}
			return mapShardLogErr(err, false)
		}
		if rt.AppliedLSN() >= lsn {
			return nil
		}
		if needRetry || !progressed {
			return errApplyQuiesced
		}
	}
	return nil
}

func (a *ShardLogAdapter) driveRuntimeCommit(ctx context.Context, lsn uint64) error {
	rt := a.runtime()
	if rt == nil {
		return nil
	}
	if rt.Closed() {
		return queue.ErrClosed
	}
	if err := rt.UnhealthyError(); err != nil {
		return err
	}
	if rt.NeedsCatchup() || rt.Installing() {
		return mapShardLogErr(shard.ErrNeedsCatchup, false)
	}
	rt.AdvanceCommit(lsn)
	target := min(lsn, rt.CommittedLSN())
	if target == 0 {
		return nil
	}
	return a.driveRuntimeApplyOnce(ctx, target)
}

// Finish implements Log by delegating to the bound shard.Log.
func (a *ShardLogAdapter) Finish(ctx context.Context, s Staged) error {
	lp := a.log.Load()
	if lp == nil || *lp == nil {
		return fmt.Errorf("%w: %w", queue.ErrMutationOutcomeUnknown, queue.ErrFenced)
	}
	st := shard.Staged{
		ID: shard.RecordID{
			Term:     s.Record.Term,
			LSN:      s.LSN,
			StageGen: s.Seq,
		},
		ResetGen: s.ResetGen,
		Append:   s.Append,
		Record:   s.Record,
	}
	if err := (*lp).Finish(ctx, st); err != nil {
		return mapShardLogErr(err, true)
	}
	return nil
}

// WaitCommitted implements Log by delegating to the bound shard.Log.
func (a *ShardLogAdapter) WaitCommitted(ctx context.Context, lsn uint64) error {
	lp := a.log.Load()
	if lp == nil || *lp == nil {
		return queue.ErrFenced
	}
	if err := (*lp).WaitCommitted(ctx, lsn); err != nil {
		return mapShardLogErr(err, false)
	}
	return nil
}

// ShardStaging adapts a queue *Table to shard.Staging while enforcing Queue's
// exact overlay byte accounting, non-blocking commit watermark promotion,
// partial-apply tracking, arena-headroom signaling, and transient cold-index
// stall reporting.
type ShardStaging struct {
	staticTbl       *Table
	dynamicTbl      *atomic.Pointer[Table]
	cold            coldqueue.ColdQueueStore
	maxOverlayBytes int64
	onBeforeReplay  func()
}

var _ shard.Staging = (*ShardStaging)(nil)

// NewShardStaging constructs a ShardStaging wrapping a fixed *Table.
//
// maxOverlayBytes controls pre-WAL budget admission in Admit:
//   - > 0: enforce maxOverlayBytes as the overlay byte ceiling.
//   - == 0: default to tbl.OverlayBudget().
//   - < 0: unbounded budget (Admit validates payloads without rejecting on size).
func NewShardStaging(tbl *Table, cold coldqueue.ColdQueueStore, maxOverlayBytes int64) *ShardStaging {
	if cold == nil && tbl != nil {
		cold = tbl.cold
	}
	if maxOverlayBytes == 0 && tbl != nil {
		maxOverlayBytes = tbl.OverlayBudget()
	}
	return &ShardStaging{
		staticTbl:       tbl,
		cold:            cold,
		maxOverlayBytes: maxOverlayBytes,
	}
}

func newDynamicShardStaging(
	tablePtr *atomic.Pointer[Table],
	cold coldqueue.ColdQueueStore,
	maxOverlayBytes int64,
	onBeforeReplay func(),
) *ShardStaging {
	return &ShardStaging{
		dynamicTbl:      tablePtr,
		cold:            cold,
		maxOverlayBytes: maxOverlayBytes,
		onBeforeReplay:  onBeforeReplay,
	}
}

func (s *ShardStaging) table() *Table {
	if s.dynamicTbl != nil {
		return s.dynamicTbl.Load()
	}
	return s.staticTbl
}

func (s *ShardStaging) effectiveBudget(tbl *Table) int64 {
	if s.maxOverlayBytes != 0 {
		return s.maxOverlayBytes
	}
	if tbl != nil {
		return tbl.OverlayBudget()
	}
	return DefaultOverlayBytes
}

func (s *ShardStaging) activeCold(tbl *Table) coldqueue.ColdQueueStore {
	if s.cold != nil {
		return s.cold
	}
	if tbl != nil {
		return tbl.cold
	}
	return nil
}

func queueOverlayRecordCost(payloadLen int) int64 {
	bufSize, _ := overlayBufSizeAndClass(payloadLen)
	return int64(overlayRecCost) + int64(bufSize)
}

// Admit validates every payload in items and verifies that admitting the batch
// stays within the configured overlay budget BEFORE WAL append.
//
// Mixed batches containing AdmitShardReset or AdmitShardTruncate account for
// earlier in-batch and pre-existing overlay records dropped above AnchorLSN so
// dropped records do not falsely exhaust the budget.
//
// Returns (true, nil) when admitted, (false, nil) when over budget (so
// shard.Runtime emits FollowerBudgetReject and returns *shard.OverloadError),
// or (false, err) when a payload is malformed.
func (s *ShardStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}
	tbl := s.table()
	if tbl == nil {
		return false, queue.ErrClosed
	}

	hasResetOrTrunc := false
	for i := range items {
		if items[i].Kind == shard.AdmitShardReset || items[i].Kind == shard.AdmitShardTruncate {
			hasResetOrTrunc = true
			break
		}
	}

	budget := s.effectiveBudget(tbl)

	tbl.cmu.Lock()
	defer tbl.cmu.Unlock()

	if !hasResetOrTrunc {
		var total int64
		for i := range items {
			it := &items[i]
			switch it.Kind {
			case shard.AdmitTermBarrier:
				if len(it.Payload) > 0 {
					if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
						return false, err
					}
				}
			case shard.AdmitEngineRecord:
				muts, err := DecodeMutations(tbl.replDecode[:0], it.Payload)
				tbl.replDecode = muts
				clear(muts)
				if err != nil {
					return false, err
				}
				cost := queueOverlayRecordCost(len(it.Payload))
				if total > math.MaxInt64-cost {
					total = math.MaxInt64
					continue
				}
				total += cost
			}
		}
		if budget < 0 {
			return true, nil
		}
		used := tbl.OverlayBytes()
		return total <= budget && used <= budget-total, nil
	}

	type batchOverlayItem struct {
		lsn  uint64
		cost int64
	}

	// Snapshot pre-existing overlay records under QueueOrder (rank 25, strictly
	// below QueueCommit rank 20) so mid-batch reset/truncate drops their cost
	// accurately while honoring Queue's non-truncatable floor.
	var (
		preBuf  [32]batchOverlayItem
		preList = preBuf[:0]
		preCost int64
	)
	tbl.qmu.Lock()
	for r := tbl.overlayHead; r != nil; r = r.next {
		preList = append(preList, batchOverlayItem{lsn: r.lsn, cost: r.cost})
		preCost += r.cost
	}
	tbl.qmu.Unlock()

	totalUsed := tbl.OverlayBytes()
	untrackedBase := max(totalUsed-preCost, 0)
	truncFloor := max(
		tbl.persistedCommitLSN.Load(),
		tbl.appliedLSN.Load(),
		tbl.checkpointLSN.Load(),
		tbl.PartialApplyLSN(),
	)

	var (
		inBatchBuf  [32]batchOverlayItem
		inBatch     = inBatchBuf[:0]
		inBatchCost int64
	)

	dropTracked := func(anchorLSN uint64, isReset bool) {
		if isReset {
			// RecShardReset resets overlay state to AnchorLSN; drop prior
			// overlay accounting so subsequent records in this batch are
			// budget-checked against a clean post-reset baseline.
			inBatch = inBatch[:0]
			inBatchCost = 0
			preList = preList[:0]
			preCost = 0
			untrackedBase = 0
			return
		}
		keptIn := inBatch[:0]
		var nextInCost int64
		for _, item := range inBatch {
			if item.lsn <= anchorLSN {
				keptIn = append(keptIn, item)
				nextInCost += item.cost
			}
		}
		inBatch = keptIn
		inBatchCost = nextInCost

		preAnchor := anchorLSN
		if preAnchor < truncFloor {
			preAnchor = truncFloor
		}
		keptPre := preList[:0]
		var nextPreCost int64
		for _, item := range preList {
			if item.lsn <= preAnchor {
				keptPre = append(keptPre, item)
				nextPreCost += item.cost
			}
		}
		preList = keptPre
		preCost = nextPreCost
	}

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset:
			dropTracked(it.AnchorLSN, true)
		case shard.AdmitShardTruncate:
			dropTracked(it.AnchorLSN, false)
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			muts, err := DecodeMutations(tbl.replDecode[:0], it.Payload)
			tbl.replDecode = muts
			clear(muts)
			if err != nil {
				return false, err
			}
			if budget >= 0 {
				cost := queueOverlayRecordCost(len(it.Payload))
				used := untrackedBase + preCost + inBatchCost
				if cost > budget || used > budget-cost {
					return false, nil
				}
				inBatch = append(inBatch, batchOverlayItem{lsn: it.LSN, cost: cost})
				inBatchCost += cost
			}
		}
	}
	return true, nil
}

// Add enqueues one replicated or replayed WAL payload at lsn into the Table's
// overlay without applying it and without enforcing the admission budget.
func (s *ShardStaging) Add(lsn uint64, payload []byte) error {
	if s.onBeforeReplay != nil {
		s.onBeforeReplay()
	}
	tbl := s.table()
	if tbl == nil {
		return queue.ErrClosed
	}
	return tbl.AddReplicated(lsn, payload)
}

// SetLastLSN monotonically advances the Table's last-seen LSN floor for
// non-engine WAL records (RecTermBarrier, RecShardReset).
func (s *ShardStaging) SetLastLSN(lsn uint64) {
	if tbl := s.table(); tbl != nil {
		tbl.SetLastLSN(lsn)
	}
}

// SetPersistedCommitLSN monotonically raises the Table's persisted-commit LSN
// watermark gating cold spills, flushes, and pending cold ops.
func (s *ShardStaging) SetPersistedCommitLSN(lsn uint64) {
	if s.onBeforeReplay != nil {
		s.onBeforeReplay()
	}
	if tbl := s.table(); tbl != nil {
		tbl.SetPersistedCommitLSN(lsn)
	}
}

// MinNonTruncatableLSN returns the lowest LSN below which Queue engine state
// cannot be truncated:
// max(appliedLSN, persistedCommitLSN, checkpointLSN, PartialApplyLSN, cold.MaxPersistedLSN).
func (s *ShardStaging) MinNonTruncatableLSN() uint64 {
	var floor uint64
	tbl := s.table()
	if tbl != nil {
		floor = max(
			tbl.appliedLSN.Load(),
			tbl.persistedCommitLSN.Load(),
			tbl.checkpointLSN.Load(),
			tbl.PartialApplyLSN(),
		)
	}
	if cold := s.activeCold(tbl); cold != nil {
		floor = max(floor, cold.MaxPersistedLSN())
	}
	return floor
}

// AdvanceCommit monotonically advances the Table's committed LSN watermark ONLY,
// performing zero disk I/O and zero synchronous Apply work.
func (s *ShardStaging) AdvanceCommit(lsn uint64) {
	if lsn == 0 {
		return
	}
	tbl := s.table()
	if tbl == nil {
		return
	}
	for {
		cur := tbl.committed.Load()
		if lsn <= cur || tbl.committed.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// Apply drains committed overlay records up to min(upTo, committed) into the
// Table and maps Queue errors to shard.ApplyResult fields:
//   - AppliedThrough reflects tbl.AppliedLSN() (never advancing past a partial record)
//   - Partial reflects tbl.PartialApplyLSN() != 0
//   - queue.ErrArenaFull sets NeedPersistedCommit = upTo (when cold storage is configured)
//   - transient cold-index read errors set Stalled = true (never fatal)
//   - fatal storage errors are explicitly tagged with shard.ClassFatalStorage.
func (s *ShardStaging) Apply(upTo uint64) shard.ApplyResult {
	if s.onBeforeReplay != nil {
		s.onBeforeReplay()
	}
	tbl := s.table()
	if tbl == nil {
		return shard.ApplyResult{Err: queue.ErrClosed}
	}

	err := tbl.Apply(upTo)
	res := shard.ApplyResult{
		AppliedThrough: tbl.AppliedLSN(),
		Partial:        tbl.PartialApplyLSN() != 0,
	}
	if err == nil {
		return res
	}

	switch {
	case errors.Is(err, queue.ErrArenaFull):
		if s.activeCold(tbl) != nil {
			res.NeedPersistedCommit = upTo
		} else {
			res.Stalled = true
		}
		res.Err = err
		return res
	case isTransientColdIndexReadErr(err):
		res.Stalled = true
		res.Err = err
		return res
	default:
		if class, ok := ClassifyQueueError(err); ok {
			if class == shard.ClassFatalStorage {
				res.Err = shard.WrapClass(shard.ClassFatalStorage, err)
				return res
			}
			res.Err = err
			return res
		}
		if isFatalColdStorageErr(err) {
			res.Err = shard.WrapClass(shard.ClassFatalStorage, err)
			return res
		}
		res.Err = err
		return res
	}
}

// Truncate drops every uncommitted overlay record with LSN > lsn via Table.Truncate.
func (s *ShardStaging) Truncate(lsn uint64) {
	if tbl := s.table(); tbl != nil {
		tbl.Truncate(lsn)
	}
}

// Bytes returns the current overlay memory usage in bytes.
func (s *ShardStaging) Bytes() int64 {
	if tbl := s.table(); tbl != nil {
		return tbl.OverlayBytes()
	}
	return 0
}

// ShardEngineAdapterConfig configures a ShardEngineAdapter mounting a queue
// *Table, optional ColdQueueStore, and optional ColdIndex onto shard.Runtime.
type ShardEngineAdapterConfig struct {
	ShardID         uint32
	VShard          coldqueue.VShardID
	Clock           sys.Clock
	Cold            coldqueue.ColdQueueStore
	ColdIndex       ColdIndex
	TableOptions    TableOptions
	MaxOverlayBytes int64
	Log             shard.Log
	// IsPrimaryActive, when non-nil, gates ReadyObserver events emitted by the
	// active Table so followers and closed shards never emit stale notifications.
	IsPrimaryActive func() bool
}

// ShardEngineAdapter implements shard.Engine and its optional storage-engine
// capabilities for queue/engine so QueueShard can be driven by shard.Runtime.
type ShardEngineAdapter struct {
	shardID         uint32
	vshard          coldqueue.VShardID
	clock           sys.Clock
	cold            coldqueue.ColdQueueStore
	coldIdx         ColdIndex
	baseOpts        TableOptions
	isPrimaryActive func() bool

	logBridge *ShardLogAdapter
	staging   *ShardStaging
	table     atomic.Pointer[Table]
	tableGen  atomic.Uint64

	needsPruneBeforeReplay atomic.Bool
	closed                 atomic.Bool
}

var (
	_ shard.Engine                  = (*ShardEngineAdapter)(nil)
	_ shard.BackgroundErrorChecker  = (*ShardEngineAdapter)(nil)
	_ shard.LocalDataChecker        = (*ShardEngineAdapter)(nil)
	_ shard.MaxPersistedLSNProvider = (*ShardEngineAdapter)(nil)
	_ shard.InstallMarkerStore      = (*ShardEngineAdapter)(nil)
	_ shard.QuarantineMarkerStore   = (*ShardEngineAdapter)(nil)
	_ shard.SnapshotInstallVerifier = (*ShardEngineAdapter)(nil)
	_ shard.SnapshotInstallAborter  = (*ShardEngineAdapter)(nil)
	_ shard.ReplayPreparer          = (*ShardEngineAdapter)(nil)
)

// NewShardEngineAdapter creates a ShardEngineAdapter ready to be passed to
// shard.OpenRuntime. Call AttachLog(rt) after shard.OpenRuntime returns so
// primary Table mutations stage and finish through the runtime.
func NewShardEngineAdapter(cfg ShardEngineAdapterConfig) *ShardEngineAdapter {
	clk := cfg.Clock
	if clk == nil {
		clk = cfg.TableOptions.Clock
	}
	if clk == nil {
		clk = sys.NewRealClock()
	}

	vshard := cfg.VShard
	if vshard == 0 {
		vshard = cfg.TableOptions.VShard
	}
	cold := cfg.Cold
	if cold == nil {
		cold = cfg.TableOptions.Cold
	}
	coldIdx := cfg.ColdIndex
	if coldIdx == nil {
		coldIdx = cfg.TableOptions.ColdIndex
	}

	baseOpts := cfg.TableOptions
	baseOpts.VShard = vshard
	baseOpts.Clock = clk
	baseOpts.Cold = cold
	baseOpts.ColdIndex = coldIdx
	if baseOpts.LeaseTokenPrefix == 0 && cfg.ShardID > 0 && uint64(cfg.ShardID) <= queue.MaxLeaseTokenShardID {
		baseOpts.LeaseTokenPrefix = queue.LeaseTokenPrefixForShard(cfg.ShardID)
	}

	bridge := NewShardLogAdapter(cfg.Log)
	baseOpts.Log = bridge

	a := &ShardEngineAdapter{
		shardID:         cfg.ShardID,
		vshard:          vshard,
		clock:           clk,
		cold:            cold,
		coldIdx:         coldIdx,
		baseOpts:        baseOpts,
		isPrimaryActive: cfg.IsPrimaryActive,
		logBridge:       bridge,
	}
	bridge.tablePtr = &a.table
	a.staging = newDynamicShardStaging(&a.table, cold, cfg.MaxOverlayBytes, a.pruneColdOnceBeforeReplay)
	return a
}

// AttachLog binds log (typically the *shard.Runtime returned by OpenRuntime)
// as the Table's primary WAL Log.
func (a *ShardEngineAdapter) AttachLog(log shard.Log) {
	a.logBridge.SetLog(log)
}

// Table returns the adapter's currently active *Table (nil before Recover or after Close).
func (a *ShardEngineAdapter) Table() *Table {
	return a.table.Load()
}

// Cold returns the configured ColdQueueStore, if any.
func (a *ShardEngineAdapter) Cold() coldqueue.ColdQueueStore {
	return a.cold
}

// ColdIndex returns the configured ColdIndex, if any.
func (a *ShardEngineAdapter) ColdIndex() ColdIndex {
	return a.coldIdx
}

type adapterTableObserver struct {
	a   *ShardEngineAdapter
	gen uint64
	obs queue.ReadyObserver
}

func (o *adapterTableObserver) active() bool {
	if o.a.tableGen.Load() != o.gen || o.a.closed.Load() {
		return false
	}
	if o.a.isPrimaryActive != nil && !o.a.isPrimaryActive() {
		return false
	}
	return true
}

func (o *adapterTableObserver) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	if o.active() {
		o.obs.OnPointerReady(ptr, minAtMS, count)
	}
}

func (o *adapterTableObserver) OnPointerEmpty(ptr queue.PointerKey) {
	if o.active() {
		o.obs.OnPointerEmpty(ptr)
	}
}

func (o *adapterTableObserver) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	if o.active() {
		o.obs.OnPointerParked(ptr, wakeAtMS)
	}
}

func (o *adapterTableObserver) NotifyExternalReady() {
	if o.active() {
		if n, ok := o.obs.(readyExternalNotifier); ok {
			n.NotifyExternalReady()
		}
	}
}

type adapterTableEventObserver struct {
	adapterTableObserver
	ev queue.ReadyEventObserver
}

func (o *adapterTableEventObserver) OnReadyEvent(ev queue.ReadyEvent) {
	if o.active() {
		o.ev.OnReadyEvent(ev)
	}
}

func (a *ShardEngineAdapter) wrapObserver(gen uint64, obs queue.ReadyObserver) queue.ReadyObserver {
	base := adapterTableObserver{a: a, gen: gen, obs: obs}
	if evo, ok := obs.(queue.ReadyEventObserver); ok {
		return &adapterTableEventObserver{
			adapterTableObserver: base,
			ev:                   evo,
		}
	}
	return &base
}

func (a *ShardEngineAdapter) newTable() (*Table, error) {
	opts := a.baseOpts
	if opts.Observer != nil {
		gen := a.tableGen.Add(1)
		opts.Observer = a.wrapObserver(gen, opts.Observer)
	}
	return NewTable(opts)
}

func (a *ShardEngineAdapter) swapTable(next *Table) {
	if old := a.table.Swap(next); old != nil && old != next {
		_ = old.Close()
	}
}

// PrepareForReplay implements shard.ReplayPreparer by pruning post-checkpoint
// cold writes strictly after WAL-loss quarantine and missing-prefix checks pass.
func (a *ShardEngineAdapter) PrepareForReplay(ctx context.Context) error {
	if !a.needsPruneBeforeReplay.CompareAndSwap(true, false) {
		return nil
	}
	if pruner, ok := a.cold.(coldqueue.CheckpointCutPruner); ok {
		if ctx == nil {
			ctx = context.Background()
		}
		return pruner.PruneToCheckpoint(ctx, a.vshard)
	}
	return nil
}

func (a *ShardEngineAdapter) pruneColdOnceBeforeReplay() {
	if err := a.PrepareForReplay(context.Background()); err != nil {
		if tbl := a.table.Load(); tbl != nil {
			tbl.recordColdFatalErr(err)
		}
	}
}

// Staging implements shard.Engine.
func (a *ShardEngineAdapter) Staging() shard.Staging {
	return a.staging
}

// SpillForHeadroom implements shard.Engine by forwarding persistedLSN to the
// active Table and spilling committed hot items to free arena headroom.
func (a *ShardEngineAdapter) SpillForHeadroom(ctx context.Context, persistedLSN uint64) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	tbl := a.table.Load()
	if tbl == nil || tbl.closed.Load() {
		return queue.ErrClosed
	}
	if a.cold == nil {
		return queue.ErrArenaFull
	}
	if persistedLSN > 0 {
		tbl.SetPersistedCommitLSN(persistedLSN)
	}
	return tbl.spillForArenaHeadroomForApply()
}

// Checkpoint implements shard.Engine by spilling eligible hot/L0 items up to
// persistedCommitLSN and executing Queue's coldGateMu -> cmu checkpoint cut,
// invoking persistCommit instead of writing to the WAL directly.
//
// When PartialApplyLSN() != 0 or pending cold work requires deferral, it
// returns shard.CheckpointResult{Deferred: true} with Err == nil.
func (a *ShardEngineAdapter) Checkpoint(
	ctx context.Context,
	upTo uint64,
	persistCommit func(uint64) (uint64, error),
) shard.CheckpointResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return shard.CheckpointResult{Err: err}
	}
	tbl := a.table.Load()
	if tbl == nil || tbl.closed.Load() {
		return shard.CheckpointResult{Err: queue.ErrClosed}
	}
	if tbl.PartialApplyLSN() != 0 {
		return shard.CheckpointResult{Deferred: true}
	}
	if a.cold == nil {
		return shard.CheckpointResult{CoveredLSN: 0}
	}
	if upTo == 0 && tbl.AppliedLSN() == 0 && tbl.LastColdIdxError() == nil {
		return shard.CheckpointResult{CoveredLSN: tbl.CheckpointLSN()}
	}
	// Monotonically advance Table.persistedCommitLSN up to upTo without ever
	// lowering it, and clamp the local spill ceiling to min(persistedCommitLSN, upTo)
	// so checkpoint spills never exceed P.
	if upTo > 0 {
		tbl.SetPersistedCommitLSN(upTo)
	}

	// Spill eligible hot tails and far-future L0 items up to min(persistedCommitLSN, upTo)
	// strictly off coldGateMu (matching Table.spillAndCheckpointUnlocked step 1).
	if p := min(tbl.persistedCommitLSN.Load(), upTo); p > 0 {
		kHot := tbl.AdaptiveKHot()
		var activePtrs []queue.PointerKey
		for i := range tbl.stripes {
			st := &tbl.stripes[i]
			st.mu.Lock()
			for ptr, ps := range st.ptrs {
				if ps.hw.Len() > effectivePointerKHotLocked(ps, kHot) {
					activePtrs = append(activePtrs, ptr)
				}
			}
			st.mu.Unlock()
		}
		for _, ptr := range activePtrs {
			if curP := tbl.persistedCommitLSN.Load(); curP > 0 {
				if err := tbl.spillPointerUpTo(ptr, kHot, curP); err != nil {
					return shard.CheckpointResult{Err: err}
				}
			}
		}
		if curP := min(tbl.persistedCommitLSN.Load(), upTo); curP > 0 {
			if err := tbl.spillFutureUpTo(curP); err != nil {
				return shard.CheckpointResult{Err: err}
			}
		}
	}

	tbl.coldGateMu.Lock()
	ckpt, wrote, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, upTo, persistCommit)
	tbl.coldGateMu.Unlock()
	if err != nil {
		return shard.CheckpointResult{Err: err}
	}
	if !wrote {
		return shard.CheckpointResult{Deferred: true}
	}
	return shard.CheckpointResult{CoveredLSN: ckpt.CheckpointLSN}
}

// Recover implements shard.Engine by recovering ColdQueueStore, restoring the
// latest 0x13 checkpoint into a fresh *Table, and returning the covered
// checkpoint LSN (K).
//
// Post-checkpoint cold blocks are NOT pruned until WAL coverage checks succeed
// (deferred to the one-shot prune before replay) so WAL-loss quarantine preserves
// all on-disk blocks intact.
func (a *ShardEngineAdapter) Recover(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var (
		ckptData coldqueue.CheckpointData
		hasCkpt  bool
		ckptLSN  uint64
	)
	if a.cold != nil {
		if err := a.cold.Recover(ctx); err != nil {
			return 0, err
		}
		if a.cold.NeedsCatchup() || a.cold.HasInstallMarker() {
			return 0, fmt.Errorf("%w: %w", shard.ErrNeedsCatchup, coldqueue.ErrNeedsCatchup)
		}
		ckptData, hasCkpt = a.cold.LatestCheckpoint(a.vshard)
		if hasCkpt {
			ckptLSN = ckptData.CheckpointLSN
		}
	}

	tbl, err := a.newTable()
	if err != nil {
		return 0, err
	}
	if hasCkpt {
		if err := tbl.restoreFromCheckpointUnlocked(ckptData); err != nil {
			_ = tbl.Close()
			return 0, err
		}
	} else if a.coldIdx != nil {
		tbl.reconcileColdIndexOnOpenLocked(0, nil)
	}

	a.swapTable(tbl)
	if _, ok := a.cold.(coldqueue.CheckpointCutPruner); ok {
		a.needsPruneBeforeReplay.Store(true)
	}
	return ckptLSN, nil
}

// WipeLocal implements shard.Engine by wiping ColdQueueStore and ColdIndex for
// install and swapping in a fresh empty *Table.
func (a *ShardEngineAdapter) WipeLocal() error {
	a.needsPruneBeforeReplay.Store(false)
	if a.cold != nil {
		if err := a.cold.WipeForInstall(); err != nil {
			return err
		}
	}
	if a.coldIdx != nil {
		if err := a.coldIdx.WipeForInstall(); err != nil {
			return err
		}
	}
	tbl, err := a.newTable()
	if err != nil {
		return err
	}
	a.swapTable(tbl)
	return nil
}

// ClassifyError implements shard.Engine.
func (a *ShardEngineAdapter) ClassifyError(err error) (shard.ErrorClass, bool) {
	return ClassifyQueueError(err)
}

// Close implements shard.Engine by idempotently closing the active Table,
// ColdQueueStore, and ColdIndex in lifecycle teardown order.
func (a *ShardEngineAdapter) Close() error {
	if !a.closed.CompareAndSwap(false, true) {
		return nil
	}
	a.needsPruneBeforeReplay.Store(false)
	var firstErr error
	if tbl := a.table.Swap(nil); tbl != nil {
		if err := tbl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if a.cold != nil {
		if err := a.cold.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if a.coldIdx != nil {
		if err := a.coldIdx.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// AbortSnapshotInstall implements shard.SnapshotInstallAborter by aborting
// staged install state in ColdQueueStore and ColdIndex while keeping the
// durable install marker intact.
func (a *ShardEngineAdapter) AbortSnapshotInstall() error {
	var err error
	if a.cold != nil {
		err = a.cold.AbortSnapshotInstall()
	}
	if a.coldIdx != nil {
		if idxErr := a.coldIdx.AbortSnapshotInstall(); idxErr != nil && err == nil {
			err = idxErr
		}
	}
	return err
}

// BackgroundError implements shard.BackgroundErrorChecker by surfacing ONLY
// fatal asynchronous storage/index/apply errors (never transient pressure or
// retryable cold-index read errors).
func (a *ShardEngineAdapter) BackgroundError() error {
	isFatal := func(err error) bool {
		if err == nil {
			return false
		}
		return shard.ClassifyEngineOp(a, err) == shard.ClassFatalStorage
	}

	if a.coldIdx != nil {
		if err := a.coldIdx.BackgroundError(); isFatal(err) {
			return err
		}
	}
	if tbl := a.table.Load(); tbl != nil {
		if err := tbl.LastColdFatalError(); isFatal(err) {
			return err
		}
		if err := tbl.LastColdIdxFatalError(); isFatal(err) {
			return err
		}
		if err := tbl.LastApplyError(); isFatal(err) {
			return err
		}
	}
	return nil
}

// HasLocalData implements shard.LocalDataChecker so startup recovery detects
// WAL loss (WAL DurableLSN == 0 while local cold blocks or ColdIndex exist).
func (a *ShardEngineAdapter) HasLocalData() (bool, error) {
	if a.cold != nil {
		if a.cold.MaxPersistedLSN() > 0 {
			return true, nil
		}
		if ck, ok := a.cold.LatestCheckpoint(a.vshard); ok && ck.CheckpointLSN > 0 {
			return true, nil
		}
		if bc, ok := a.cold.(coldBlockChecker); ok {
			hasBlocks, err := bc.HasBlockFiles()
			if err != nil {
				return false, err
			}
			if hasBlocks {
				return true, nil
			}
		}
	}
	if a.coldIdx != nil && a.coldIdx.MaxWrittenEpoch() > 0 {
		return true, nil
	}
	return false, nil
}

// MaxPersistedLSN implements shard.MaxPersistedLSNProvider, returning the
// highest LSN durably persisted in cold storage or checkpoints.
func (a *ShardEngineAdapter) MaxPersistedLSN() uint64 {
	var high uint64
	if a.cold != nil {
		high = a.cold.MaxPersistedLSN()
		if ck, ok := a.cold.LatestCheckpoint(a.vshard); ok && ck.CheckpointLSN > high {
			high = ck.CheckpointLSN
		}
	}
	if tbl := a.table.Load(); tbl != nil {
		if ck := tbl.CheckpointLSN(); ck > high {
			high = ck
		}
	}
	return high
}

// HasInstallMarker implements shard.InstallMarkerStore.
func (a *ShardEngineAdapter) HasInstallMarker() (bool, error) {
	if a.cold == nil {
		return false, nil
	}
	return a.cold.HasInstallMarker(), nil
}

// WriteInstallMarker implements shard.InstallMarkerStore, preserving both
// shard.ErrInstallMarkerIndeterminate and coldqueue.ErrInstallMarkerIndeterminate
// when marker state on disk is indeterminate.
func (a *ShardEngineAdapter) WriteInstallMarker() error {
	if a.cold == nil {
		return nil
	}
	if err := a.cold.WriteInstallMarker(); err != nil {
		if errors.Is(err, coldqueue.ErrInstallMarkerIndeterminate) {
			return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
		}
		return err
	}
	return nil
}

// RemoveInstallMarker implements shard.InstallMarkerStore.
func (a *ShardEngineAdapter) RemoveInstallMarker() error {
	if a.cold == nil {
		return nil
	}
	if phased, ok := a.cold.(coldqueue.InstallPhasedColdStore); ok {
		return phased.CompleteSnapshotInstall()
	}
	return nil
}

// HasQuarantineMarker implements shard.QuarantineMarkerStore.
func (a *ShardEngineAdapter) HasQuarantineMarker() (bool, error) {
	if qm, ok := a.cold.(coldQuarantineMarker); ok {
		return qm.HasQuarantineMarker(), nil
	}
	return false, nil
}

// WriteQuarantineMarker implements shard.QuarantineMarkerStore.
func (a *ShardEngineAdapter) WriteQuarantineMarker() error {
	if qm, ok := a.cold.(coldQuarantineMarker); ok {
		return qm.WriteQuarantineMarker()
	}
	return nil
}

// RemoveQuarantineMarker implements shard.QuarantineMarkerStore.
func (a *ShardEngineAdapter) RemoveQuarantineMarker() error {
	if qm, ok := a.cold.(coldQuarantineMarker); ok {
		return qm.RemoveQuarantineMarker()
	}
	return nil
}

// QuarantineLocal implements shard.QuarantineMarkerStore by moving local cold
// blocks and ColdIndex files aside before wiping during WAL-loss recovery.
func (a *ShardEngineAdapter) QuarantineLocal(markerLSN, walLSN uint64) error {
	a.needsPruneBeforeReplay.Store(false)
	now := a.clock.Now()
	attrs := []any{
		"cause", "wal_lost_or_damaged",
		"shard_id", a.shardID,
		"snapshot_lsn", markerLSN,
		"wal_durable_lsn", walLSN,
	}
	if q, ok := a.cold.(coldQuarantiner); ok {
		shouldQuarCold := true
		if markerLSN == 0 && walLSN == 0 {
			if bc, hasBC := a.cold.(coldBlockChecker); hasBC {
				hasBlocks, err := bc.HasBlockFiles()
				if err != nil {
					return err
				}
				shouldQuarCold = hasBlocks
			}
			if shouldQuarCold {
				if phased, hasPhased := a.cold.(coldqueue.InstallPhasedColdStore); hasPhased {
					if recErr := phased.ReloadSnapshotFiles(context.Background()); recErr == nil {
						coldMax := a.cold.MaxPersistedLSN()
						var ckptLSN uint64
						if ck, ok := a.cold.LatestCheckpoint(a.vshard); ok {
							ckptLSN = ck.CheckpointLSN
						}
						markerLSN = max(coldMax, ckptLSN)
					}
				}
			}
		}
		if shouldQuarCold {
			if err := q.Quarantine(markerLSN, now, slog.LevelError, attrs...); err != nil {
				return err
			}
		}
	}
	if q, ok := a.coldIdx.(coldIndexQuarantiner); ok {
		shouldQuarIdx := true
		if markerLSN == 0 && walLSN == 0 && a.coldIdx.MaxWrittenEpoch() == 0 {
			shouldQuarIdx = false
		}
		if shouldQuarIdx {
			if err := q.Quarantine(markerLSN, now, slog.LevelError, attrs...); err != nil {
				return err
			}
		}
	}
	return nil
}

// HasPendingColdMaintWork reports whether t still has cold-index or tombstone
// cleanup work that MaintainCold must visit even when ColdItemCount and cold
// block counts are zero (aborted ColdIndex epochs, unscrubbed drop LSN,
// coldSuperseded entries, or pending deferred cold ops/index deletes).
func (t *Table) HasPendingColdMaintWork() bool {
	if t == nil {
		return false
	}
	if t.unscrubbedDropLSN.Load() > 0 || t.hasPendingColdOps.Load() || t.hasPendingIdxDeletes.Load() {
		return true
	}
	if _, _, _, _, superseded := t.tombstones.Counts(); superseded > 0 {
		return true
	}
	return len(t.coldIdxRawAbortedState()) > 0
}

// VerifyInstalledSnapshot implements shard.SnapshotInstallVerifier by reloading
// installed snapshot files without removing the install marker, validating the
// 0x13 checkpoint LSN against expectedLSN, pruning cold blocks to the cut,
// committing the ColdIndex install, and restoring a fresh *Table.
func (a *ShardEngineAdapter) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if a.cold != nil {
		if phased, ok := a.cold.(coldqueue.InstallPhasedColdStore); ok {
			if err := phased.ReloadSnapshotFiles(ctx); err != nil {
				return 0, err
			}
		} else {
			if err := a.cold.ResetFromSnapshot(ctx); err != nil {
				return 0, err
			}
		}
	}

	var ckpt coldqueue.CheckpointData
	if expectedLSN > 0 {
		if a.cold == nil {
			return 0, fmt.Errorf("statestore/queue: reset to snap lsn %d requires cold store: %w", expectedLSN, queue.ErrInvalidArg)
		}
		c, ok := a.cold.LatestCheckpoint(a.vshard)
		if !ok || c.CheckpointLSN != expectedLSN {
			return 0, fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d (present=%v) does not match snap lsn %d", c.CheckpointLSN, ok, expectedLSN)
		}
		ckpt = c
	} else if a.cold != nil {
		if c, ok := a.cold.LatestCheckpoint(a.vshard); ok && c.CheckpointLSN != 0 {
			return 0, fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d does not match snap lsn 0", c.CheckpointLSN)
		}
	}

	if pruner, ok := a.cold.(coldqueue.CheckpointCutPruner); ok {
		if err := pruner.PruneToCheckpoint(ctx, a.vshard); err != nil {
			return 0, err
		}
	}
	if a.coldIdx != nil {
		if err := a.coldIdx.CommitSnapshotInstall(); err != nil {
			return 0, err
		}
	}

	tbl, err := a.newTable()
	if err != nil {
		return 0, err
	}
	if err := tbl.restoreFromCheckpointUnlocked(ckpt); err != nil {
		_ = tbl.Close()
		return 0, err
	}

	a.needsPruneBeforeReplay.Store(false)
	a.swapTable(tbl)
	return expectedLSN, nil
}
