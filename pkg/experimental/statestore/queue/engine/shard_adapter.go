package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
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

// ClassifyQueueError tells the runtime how to handle a queue failure.  a
// wrapper that allows retries must not hide a storage failure.
func ClassifyQueueError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}

	if errors.Is(err, ErrRunTrackerCorrupt) ||
		errors.Is(err, ErrBadPayload) ||
		errors.Is(err, ErrColdIndexCorrupt) ||
		errors.Is(err, coldqueue.ErrCorruptData) ||
		errors.Is(err, coldqueue.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, coldqueue.ErrOutOfBlocks) {
		return shard.ClassFatalStorage, true
	}

	if errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, queue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, queue.ErrNeedCatchup) ||
		errors.Is(err, queue.ErrSuffixAlreadyApplied) ||
		errors.Is(err, ErrColdIndexClosed) ||
		errors.Is(err, ErrWaitAborted) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) ||
		errors.Is(err, coldqueue.ErrCheckpointSuperseded) {
		return shard.ClassRuntimeControl, true
	}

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

	if errors.Is(err, queue.ErrNotFound) ||
		errors.Is(err, queue.ErrDuplicateItem) ||
		errors.Is(err, queue.ErrIdempotentDuplicate) ||
		errors.Is(err, queue.ErrInvalidLease) ||
		errors.Is(err, queue.ErrItemLeased) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, queue.ErrCanceled) ||
		errors.Is(err, queue.ErrNotFenced) ||
		errors.Is(err, queue.ErrTruncateBelowCommitted) ||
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

// isTransientColdIndexReadErr identifies reads that can resume with the same
// staged record.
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

// isCallerValidationColdIdxErr identifies requests that retries cannot
// fix.  the index remains available to other callers.
func isCallerValidationColdIdxErr(err error) bool {
	if err == nil {
		return false
	}
	class, ok := ClassifyQueueError(err)
	return ok && class == shard.ClassCallerValidation
}

// runtimeWriteGate checks the primary role before a request can return without
// writing to the WAL.  a fenced table cannot decide whether an enqueue is a
// duplicate.
type runtimeWriteGate interface {
	checkPrimaryWrite() error
}

// runtimeApplyDriver routes table operations through the runtime so a caller
// cannot start apply while the shard replaces its files.
type runtimeApplyDriver interface {
	hasRuntime() bool
	advanceRuntimeCommit(lsn uint64)
	driveRuntimeApply(ctx context.Context, lsn uint64) error
	driveRuntimeApplyOnce(ctx context.Context, lsn uint64) error
	driveRuntimeCommit(ctx context.Context, lsn uint64) error
}

// ShardLogAdapter preserves queue errors and the identity of each staged
// record when the table uses shard.Log.
type ShardLogAdapter struct {
	log      atomic.Pointer[shard.Log]
	tablePtr *atomic.Pointer[Table]
	// syncApply is true when the runtime has no background applier and
	// Finish applies the record itself.
	syncApply bool
}

var (
	_ Log                = (*ShardLogAdapter)(nil)
	_ bypassAdmissionLog = (*ShardLogAdapter)(nil)
	_ runtimeWriteGate   = (*ShardLogAdapter)(nil)
	_ runtimeApplyDriver = (*ShardLogAdapter)(nil)
	_ stageHookLog       = (*ShardLogAdapter)(nil)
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
	return a.stage(payload, false, nil, nil)
}

// StageBypassAdmission implements bypassAdmissionLog by delegating to
// shard.Runtime.StageBypassAdmission inside WithEngine so non-growth drain,
// ack, cancel, delete, and maintenance writes proceed under admission shedding.
func (a *ShardLogAdapter) StageBypassAdmission(payload []byte) (Staged, error) {
	return a.stage(payload, true, nil, nil)
}

// stageWithHook runs onStaged under the shard stageMu read lock, so a
// truncate or a control record cannot pass the LSN before the record is in
// the overlay.  the runtime calls onLSN under the WAL lock.  the runtime keeps
// the payload for replication after Finish, so it gets a copy and the overlay
// buffer can go back to its pool.
func (a *ShardLogAdapter) stageWithHook(payload []byte, bypassAdmission bool, onLSN func(lsn uint64), onStaged func(lsn uint64) bool) (Staged, error) {
	return a.stage(payload, bypassAdmission, onLSN, onStaged)
}

// wakeApplier starts an apply pass on the bound runtime.
func (a *ShardLogAdapter) wakeApplier() {
	if rt := a.runtime(); rt != nil {
		rt.WakeApplier()
	}
}

func (a *ShardLogAdapter) stage(payload []byte, bypassAdmission bool, onLSN func(lsn uint64), onStaged func(lsn uint64) bool) (Staged, error) {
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
			switch {
			case onStaged != nil:
				hook := func(id shard.RecordID) error {
					if onStaged(id.LSN) {
						rt.WakeApplier()
					}
					return nil
				}
				st, stageErr = rt.StageWithLSNHook(bytes.Clone(payload), bypassAdmission, onLSN, hook)
			case bypassAdmission:
				st, stageErr = rt.StageBypassAdmission(payload)
			default:
				st, stageErr = rt.Stage(payload)
			}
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
	var (
		st  shard.Staged
		err error
	)
	// a log that is not a runtime has no hook.  the stage takes its bound now
	// and stays in flight until the insert below, so apply cannot pass its LSN.
	if onLSN != nil {
		onLSN(0)
	}
	b, ok := (*lp).(interface {
		StageBypassAdmission(payload []byte) (shard.Staged, error)
	})
	if bypassAdmission && ok {
		st, err = b.StageBypassAdmission(payload)
	} else {
		st, err = (*lp).Stage(payload)
	}
	if err != nil {
		return Staged{}, mapShardLogErr(err, false)
	}
	if onStaged != nil {
		onStaged(st.ID.LSN)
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
	// a shard with no background applier applies in Finish, and a pass that
	// a stage in flight stops makes Finish report an unknown outcome.
	if a.syncApply && a.tablePtr != nil {
		if tbl := a.tablePtr.Load(); tbl != nil {
			tbl.waitStagesBelow(ctx, s.LSN)
		}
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

// ShardStaging keeps queue records available across retries.  the runtime
// needs the last complete LSN to decide which WAL records to retain.
type ShardStaging struct {
	staticTbl       *Table
	dynamicTbl      *atomic.Pointer[Table]
	cold            coldqueue.ColdQueueStore
	maxOverlayBytes atomic.Int64
	forceNextApply  atomic.Bool
	inRecovery      atomic.Bool
	isReplicaOnly   func() bool
	onBeforeReplay  func()
}

var _ shard.Staging = (*ShardStaging)(nil)

// NewShardStaging binds staging to one table.  zero selects the table's
// overlay budget.  a negative limit skips the size check but still requires
// valid records.
func NewShardStaging(tbl *Table, cold coldqueue.ColdQueueStore, maxOverlayBytes int64) *ShardStaging {
	if cold == nil && tbl != nil {
		cold = tbl.cold
	}
	if maxOverlayBytes == 0 && tbl != nil {
		maxOverlayBytes = tbl.OverlayBudget()
	}
	s := &ShardStaging{
		staticTbl: tbl,
		cold:      cold,
	}
	s.maxOverlayBytes.Store(maxOverlayBytes)
	return s
}

func newDynamicShardStaging(
	tablePtr *atomic.Pointer[Table],
	cold coldqueue.ColdQueueStore,
	maxOverlayBytes int64,
	isReplicaOnly func() bool,
	onBeforeReplay func(),
) *ShardStaging {
	s := &ShardStaging{
		dynamicTbl:     tablePtr,
		cold:           cold,
		isReplicaOnly:  isReplicaOnly,
		onBeforeReplay: onBeforeReplay,
	}
	s.maxOverlayBytes.Store(maxOverlayBytes)
	return s
}

func (s *ShardStaging) table() *Table {
	if s.dynamicTbl != nil {
		return s.dynamicTbl.Load()
	}
	return s.staticTbl
}

func (s *ShardStaging) effectiveBudget(tbl *Table) int64 {
	if b := s.maxOverlayBytes.Load(); b != 0 {
		return b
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

// Admit checks the budget in WAL order before append.  a reset or truncation
// can free space for later records in the batch.  a full overlay permits a
// retry while a malformed payload returns an error.
func (s *ShardStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}
	tbl := s.table()
	if tbl == nil {
		return false, queue.ErrClosed
	}

	var total int64
	hasResetOrTrunc := false
	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset, shard.AdmitShardTruncate:
			hasResetOrTrunc = true
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			if err := validateMutationPayload(it.Payload); err != nil {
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

	// the runtime serializes follower appends.  apply can release bytes
	// during validation, so read the current usage after the last record.
	budget := s.effectiveBudget(tbl)
	if budget < 0 {
		return true, nil
	}
	if !hasResetOrTrunc {
		return total <= budget && tbl.OverlayBytes() <= budget-total, nil
	}

	tbl.cmu.Lock()
	defer tbl.cmu.Unlock()

	type batchOverlayItem struct {
		lsn  uint64
		cost int64
	}

	// a truncation can discard records already in the overlay.  count their
	// cost separately so records below the truncation limit keep their space.
	var (
		preBuf  [32]batchOverlayItem
		preList = preBuf[:0]
		preCost int64
	)
	tbl.omu.Lock()
	for r := tbl.overlayHead; r != nil; r = r.next {
		preList = append(preList, batchOverlayItem{lsn: r.lsn, cost: r.cost})
		preCost += r.cost
	}
	tbl.omu.Unlock()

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
			// a reset starts a new overlay budget for the rest of the
			// batch.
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
		case shard.AdmitEngineRecord:
			cost := queueOverlayRecordCost(len(it.Payload))
			used := untrackedBase + preCost + inBatchCost
			if cost > budget || used > budget-cost {
				return false, nil
			}
			inBatch = append(inBatch, batchOverlayItem{lsn: it.LSN, cost: cost})
			inBatchCost += cost
		}
	}
	return true, nil
}

// Add stages a record from the WAL.  rejecting it for lack of space here would
// leave a gap in replay.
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

// SetLastLSN includes control records so the next queue write cannot reuse
// their LSNs.
func (s *ShardStaging) SetLastLSN(lsn uint64) {
	if tbl := s.table(); tbl != nil {
		tbl.SetLastLSN(lsn)
	}
}

// SetPersistedCommitLSN releases cold writes covered by the saved commit
// point.
func (s *ShardStaging) SetPersistedCommitLSN(lsn uint64) {
	if s.onBeforeReplay != nil {
		s.onBeforeReplay()
	}
	if tbl := s.table(); tbl != nil {
		tbl.SetPersistedCommitLSN(lsn)
	}
}

// SetPersistedCommitLSNNoDrain raises the persisted commit barrier without
// synchronously draining pendingColdOps or taking coldGateMu (used on the
// follower AppendReplicated ACK critical path).
func (s *ShardStaging) SetPersistedCommitLSNNoDrain(lsn uint64) {
	if tbl := s.table(); tbl != nil {
		tbl.SetPersistedCommitLSNNoDrain(lsn)
	}
}

var _ shard.StagingPersistedCommitNoDrainer = (*ShardStaging)(nil)

// MinNonTruncatableLSN includes partial records and cold blocks because
// truncation cannot undo those writes.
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

// AdvanceCommit publishes the commit point without running apply.  the
// replicator owns its lock until this call returns.
func (s *ShardStaging) AdvanceCommit(lsn uint64) {
	if lsn == 0 {
		return
	}
	tbl := s.table()
	if tbl == nil {
		return
	}
	advanced := false
	for {
		cur := tbl.committed.Load()
		if lsn <= cur {
			break
		}
		if tbl.committed.CompareAndSwap(cur, lsn) {
			advanced = true
			break
		}
	}
	if advanced {
		tbl.maybeWakeFollowerPrefetch()
	}
}

// the runtime publishes the applied LSN after each call to Apply.
// a long drain can otherwise make the primary report a stalled follower.
const maxFollowerApplyRecords = 256

// followerApplyTarget includes control records before the next queue record.
// a reset or term barrier can leave a long gap in the overlay.
func (t *Table) followerApplyTarget(upTo uint64) uint64 {
	if applied := t.AppliedLSN(); upTo <= applied || upTo-applied <= maxFollowerApplyRecords {
		return upTo
	}

	t.omu.Lock()
	defer t.omu.Unlock()
	r := t.overlayHead
	for range maxFollowerApplyRecords {
		if r == nil || r.lsn >= upTo {
			return upTo
		}
		r = r.next
	}
	if r != nil && r.lsn <= upTo {
		return r.lsn - 1
	}
	return upTo
}

// Apply stops the applied LSN before a partial record so a retry can finish
// it.  a full arena needs a spill when cold storage is available.  a transient
// index failure leaves the record staged for retry.
func (s *ShardStaging) Apply(upTo uint64) shard.ApplyResult {
	if s.onBeforeReplay != nil {
		s.onBeforeReplay()
	}
	tbl := s.table()
	if tbl == nil {
		return shard.ApplyResult{Err: queue.ErrClosed}
	}

	follower := s.isReplicaOnly != nil && s.isReplicaOnly()
	if follower {
		upTo = tbl.followerApplyTarget(upTo)
	}
	hasCold := s.activeCold(tbl) != nil
	var err error
	switch {
	case !hasCold && (s.inRecovery.Load() || follower):
		// WAL replay and follower apply without cold storage
		// always allocate with force and never stall on ArenaMaxBytes.
		s.forceNextApply.Store(false)
		err = tbl.ApplyForce(upTo)
	case s.forceNextApply.Swap(false):
		// only the blocked record can exceed the cap.  the next record
		// must use the normal spill path.
		err = tbl.ApplyForceOne(upTo)
	default:
		err = tbl.Apply(upTo)
	}
	res := shard.ApplyResult{
		AppliedThrough: tbl.AppliedLSN(),
		Partial:        tbl.PartialApplyLSN() != 0,
	}
	if err == nil {
		res.WaitingOnStage = res.AppliedThrough < upTo && tbl.stageFloorMin.Load() < upTo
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

// Truncate removes records above lsn that the table can still discard.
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

// ShardEngineAdapterConfig supplies the queue table and its storage for
// recovery and snapshot installation.
type ShardEngineAdapterConfig struct {
	ShardID         uint32
	VShard          coldqueue.VShardID
	Clock           sys.Clock
	Logger          *slog.Logger
	Cold            coldqueue.ColdQueueStore
	ColdIndex       ColdIndex
	TableOptions    TableOptions
	MaxOverlayBytes int64
	Log             shard.Log
	// IsPrimaryActive limits ready notifications to the current primary.  a
	// follower's table can contain the same items.
	IsPrimaryActive func() bool
}

// ShardEngineAdapter keeps the active table and its cold storage together when
// a snapshot replaces the table.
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

	// budgetMu is a leaf mutex serializing dynamic budget override updates,
	// pinned Table.Set* applications, and swapTable override propagation.
	// Never hold budgetMu across Runtime calls (such as WithEnginePinned) or
	// Table.Close.
	budgetMu               sync.Mutex
	arenaMaxOverride       atomic.Int64
	hasArenaMaxOverride    atomic.Bool
	finalizeMaxOverride    atomic.Int64
	hasFinalizeMaxOverride atomic.Bool
	maxOverlayOverride     atomic.Int64
	hasMaxOverlayOverride  atomic.Bool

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
	_ shard.SnapshotCutVerifier     = (*ShardEngineAdapter)(nil)
	_ shard.SnapshotInstallAborter  = (*ShardEngineAdapter)(nil)
	_ shard.ReplayPreparer          = (*ShardEngineAdapter)(nil)
)

// NewShardEngineAdapter prepares the queue for shard.OpenRuntime.  call
// AttachLog after recovery so writes use the recovered WAL position.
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
	if cfg.Logger != nil {
		baseOpts.Logger = cfg.Logger
	}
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
	a.staging = newDynamicShardStaging(
		&a.table,
		cold,
		cfg.MaxOverlayBytes,
		func() bool {
			rt := bridge.runtime()
			return rt != nil && rt.ReplicaOnly()
		},
		a.pruneColdOnceBeforeReplay,
	)
	return a
}

// AttachLog connects the recovered table to the primary WAL.
func (a *ShardEngineAdapter) AttachLog(log shard.Log) {
	a.logBridge.SetLog(log)
	if log != nil {
		a.staging.inRecovery.Store(false)
	}
}

// Table returns the adapter's currently active *Table (nil before Recover or after Close).
func (a *ShardEngineAdapter) Table() *Table {
	return a.table.Load()
}

func (a *ShardEngineAdapter) arenaMaxBytes(tbl *Table) int64 {
	if tbl != nil {
		return tbl.ArenaMaxBytes()
	}
	if a.hasArenaMaxOverride.Load() {
		return a.arenaMaxOverride.Load()
	}
	return a.baseOpts.ArenaMaxBytes
}

func (a *ShardEngineAdapter) finalizePoolMaxBytes(tbl *Table) int64 {
	if tbl != nil {
		return tbl.FinalizePoolMaxBytes()
	}
	if a.hasFinalizeMaxOverride.Load() {
		return a.finalizeMaxOverride.Load()
	}
	if a.baseOpts.FinalizePoolMaxBytes == 0 {
		return DefaultFinalizePoolMaxBytes
	}
	if a.baseOpts.FinalizePoolMaxBytes < 0 {
		return 0
	}
	return a.baseOpts.FinalizePoolMaxBytes
}

func (a *ShardEngineAdapter) maxOverlayBytes(tbl *Table) int64 {
	if a.staging != nil {
		if b := a.staging.maxOverlayBytes.Load(); b != 0 {
			return b
		}
	}
	if tbl != nil {
		return tbl.OverlayBudget()
	}
	if a.hasMaxOverlayOverride.Load() {
		return a.maxOverlayOverride.Load()
	}
	if a.baseOpts.OverlayBytes > 0 {
		return a.baseOpts.OverlayBytes
	}
	return DefaultOverlayBytes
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

func (o *adapterTableObserver) OnScopePriorityChanged(level uint8, scopeID [16]byte, ptr queue.PointerKey) {
	if o.active() {
		if n, ok := o.obs.(readyPriorityNotifier); ok {
			n.OnScopePriorityChanged(level, scopeID, ptr)
		}
	}
}

var _ readyPriorityNotifier = (*adapterTableObserver)(nil)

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
	a.budgetMu.Lock()
	if a.hasArenaMaxOverride.Load() {
		ov := a.arenaMaxOverride.Load()
		opts.ArenaMaxBytes = ov
		if ov > 0 {
			opts.MaxHotDRAMBytes = ov
		}
	}
	if a.hasFinalizeMaxOverride.Load() {
		ov := a.finalizeMaxOverride.Load()
		if ov == 0 {
			opts.FinalizePoolMaxBytes = -1 // unlimited
		} else {
			opts.FinalizePoolMaxBytes = ov
		}
	}
	if a.hasMaxOverlayOverride.Load() {
		opts.OverlayBytes = a.maxOverlayOverride.Load()
	}
	a.budgetMu.Unlock()
	if opts.Observer != nil {
		gen := a.tableGen.Add(1)
		opts.Observer = a.wrapObserver(gen, opts.Observer)
	}
	return NewTable(opts)
}

func (a *ShardEngineAdapter) swapTable(next *Table) {
	a.budgetMu.Lock()
	if a.closed.Load() {
		old := a.table.Swap(nil)
		a.budgetMu.Unlock()
		if old != nil && old != next {
			_ = old.Close()
		}
		if next != nil {
			_ = next.Close()
		}
		return
	}
	if next != nil {
		if a.hasArenaMaxOverride.Load() {
			next.SetArenaMaxBytes(a.arenaMaxOverride.Load())
		}
		if a.hasFinalizeMaxOverride.Load() {
			next.SetFinalizePoolMaxBytes(a.finalizeMaxOverride.Load())
		}
		if a.hasMaxOverlayOverride.Load() {
			next.SetOverlayBudget(a.maxOverlayOverride.Load())
		}
	}
	old := a.table.Swap(next)
	a.budgetMu.Unlock()
	if old != nil && old != next {
		_ = old.Close()
	}
}

// PrepareForReplay prunes cold writes after the runtime verifies WAL
// coverage.  pruning earlier can hide a lost WAL segment.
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

// SpillForHeadroom frees arena space for the record that blocked apply.  only
// items covered by the saved commit can move to cold storage.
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
	allocBefore := tbl.arena.AllocatedBytes()
	needed := tbl.applyArenaNeeded.Swap(0)
	if err := tbl.spillForArenaHeadroomForApply(needed); err != nil {
		return err
	}
	allocAfter := tbl.arena.AllocatedBytes()
	maxBytes := tbl.arena.MaxBytes()
	short := maxBytes > 0 && (allocAfter >= maxBytes || maxBytes-allocAfter < needed)
	if allocAfter >= allocBefore || allocAfter == 0 || short || a.staging.inRecovery.Load() {
		a.staging.forceNextApply.Store(true)
	}
	return nil
}

// Checkpoint saves the table and cold index at the same LSN.  a partial record
// or unfinished cold write defers the checkpoint so recovery can replay the
// entire record.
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
	if upTo > 0 {
		tbl.SetPersistedCommitLSN(upTo)
	}

	// spill before taking coldGateMu.  the checkpoint needs exclusive access
	// only while it selects and saves the records.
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
				if err := tbl.spillPointerUpToContext(ctx, ptr, kHot, curP); err != nil {
					return shard.CheckpointResult{Err: err}
				}
			}
		}
		if curP := min(tbl.persistedCommitLSN.Load(), upTo); curP > 0 {
			if err := tbl.spillFutureUpToContext(ctx, curP); err != nil {
				return shard.CheckpointResult{Err: err}
			}
		}
	}

	waitAt := tbl.clock.MonoNow()
	if err := tbl.coldGateMu.LockContext(ctx); err != nil {
		return shard.CheckpointResult{Err: err}
	}
	lockedAt := tbl.observeColdGate(ColdGateWaitCheckpoint, waitAt)
	cut, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, upTo, persistCommit)
	tbl.observeColdGate(ColdGateCheckpoint, lockedAt)
	tbl.coldGateMu.Unlock()
	if err != nil {
		return shard.CheckpointResult{Err: err}
	}
	if cut == nil {
		return shard.CheckpointResult{Deferred: true}
	}
	ckpt, wrote, err := tbl.writeAndCommitCheckpoint(ctx, cut)
	if err != nil {
		return shard.CheckpointResult{Err: err}
	}
	if !wrote {
		return shard.CheckpointResult{Deferred: true}
	}
	// the checkpoint is on disk, so keys that remain do not fail it.
	tbl.drainPendingIdxDeletes(ctx, checkpointIdxDeleteLocked, checkpointIdxDeleteTotal)
	return shard.CheckpointResult{CoveredLSN: ckpt.CheckpointLSN}
}

// Recover restores a fresh table from the last queue checkpoint.  cold blocks
// written after that checkpoint stay intact until the runtime checks the WAL
// for missing records.
func (a *ShardEngineAdapter) Recover(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Close any existing live Table (stopping its async cold spill worker)
	// before cold.Recover or ColdIndex reconciliation touches cold state.
	a.swapTable(nil)

	var (
		ckptData coldqueue.CheckpointData
		hasCkpt  bool
		ckptLSN  uint64
	)
	if a.cold != nil {
		if err := a.cold.Recover(ctx); err != nil {
			return 0, err
		}
		marked, mErr := a.cold.HasInstallMarkerErr()
		if mErr != nil {
			return 0, mErr
		}
		if a.cold.NeedsCatchup() || marked {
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

	a.staging.inRecovery.Store(true)
	a.staging.forceNextApply.Store(false)
	a.swapTable(tbl)
	if _, ok := a.cold.(coldqueue.CheckpointCutPruner); ok {
		a.needsPruneBeforeReplay.Store(true)
	}
	return ckptLSN, nil
}

// WipeLocal replaces the table and clears both sets of files.  keeping the old
// index would leave references to discarded blocks.
func (a *ShardEngineAdapter) WipeLocal() error {
	a.needsPruneBeforeReplay.Store(false)
	a.staging.forceNextApply.Store(false)
	// Close any live Table (and wait for its async cold spill worker to stop)
	// BEFORE wiping cold/coldIdx so no pre-wipe background spill can write
	// stale records after WipeForInstall resets epoch watermarks.
	a.swapTable(nil)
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

// Close shuts down the table before releasing the cold storage it uses.
func (a *ShardEngineAdapter) Close() error {
	a.budgetMu.Lock()
	if !a.closed.CompareAndSwap(false, true) {
		a.budgetMu.Unlock()
		return nil
	}
	a.needsPruneBeforeReplay.Store(false)
	tbl := a.table.Swap(nil)
	a.budgetMu.Unlock()
	var firstErr error
	if tbl != nil {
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

// AbortSnapshotInstall keeps the marker on disk so a restart detects the
// incomplete transfer, and wipes ColdIndex back to a clean state.
func (a *ShardEngineAdapter) AbortSnapshotInstall() error {
	// Close any live Table (and wait for its async spill worker to stop) before
	// wiping ColdIndex, then install a fresh empty Table so callers holding
	// Shard.Table() while fenced still see a non-nil Table (returning ErrFenced).
	a.swapTable(nil)
	var err error
	if a.cold != nil {
		err = a.cold.AbortSnapshotInstall()
	}
	if a.coldIdx != nil {
		if wipeErr := a.coldIdx.WipeForInstall(); wipeErr != nil && err == nil {
			err = wipeErr
		}
		if idxErr := a.coldIdx.AbortSnapshotInstall(); idxErr != nil && err == nil {
			err = idxErr
		}
	}
	if !a.closed.Load() {
		if tbl, tErr := a.newTable(); tErr == nil {
			a.swapTable(tbl)
		} else if err == nil {
			err = tErr
		}
	}
	return err
}

// BackgroundError reports fatal errors from storage or apply.  temporary index
// pressure must leave the shard available for retry.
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

// HasLocalData detects a lost WAL even when no checkpoint covers the cold
// blocks or index files.
func (a *ShardEngineAdapter) HasLocalData() (bool, error) {
	if a.cold != nil {
		if a.cold.MaxPersistedLSN() > 0 {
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

// MaxPersistedLSN includes cold writes beyond the last checkpoint so recovery
// can detect a missing WAL segment.
func (a *ShardEngineAdapter) MaxPersistedLSN() uint64 {
	var high uint64
	if a.cold != nil {
		high = a.cold.MaxPersistedLSN()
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
	return a.cold.HasInstallMarkerErr()
}

// WriteInstallMarker preserves both error types when the state of the marker
// is unknown.  the runtime must keep the shard fenced and retain its WAL
// records.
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
	if a.cold != nil {
		if phased, ok := a.cold.(coldqueue.InstallPhasedColdStore); ok {
			if err := phased.CompleteSnapshotInstall(); err != nil {
				return err
			}
		}
	}
	if clearer, ok := a.coldIdx.(coldIndexBgErrClearer); ok {
		clearer.ClearInstallBackgroundErrors()
	}
	return nil
}

// HasQuarantineMarker implements shard.QuarantineMarkerStore.
func (a *ShardEngineAdapter) HasQuarantineMarker() (bool, error) {
	if qm, ok := a.cold.(coldQuarantineMarker); ok {
		return qm.HasQuarantineMarkerErr()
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

// QuarantineLocal moves cold blocks and index files aside before recovery
// clears the active files.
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
						markerLSN = a.cold.MaxPersistedLSN()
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

// HasPendingColdMaintWork includes aborted index writes, pending deletes,
// cold index scrubs, and tombstones.  these still need cleanup after the last
// cold item disappears.
func (t *Table) HasPendingColdMaintWork() bool {
	return t.hasPendingColdMaintWork(true)
}

func (t *Table) hasPendingColdMaintWork(checkSupersededTombstones bool) bool {
	if t == nil {
		return false
	}
	if t.unscrubbedDropLSN.Load() > 0 || t.hasPendingColdOps.Load() || t.hasPendingIdxDeletes.Load() {
		return true
	}
	if minEp := t.pendingRunIdxDeleteMinEpoch.Load(); minEp > 0 && minEp <= t.committedSpillEpoch.Load() {
		return true
	}
	if checkSupersededTombstones {
		if _, _, _, _, superseded := t.tombstones.Counts(); superseded > 0 {
			return true
		}
	}
	if t.coldIdx != nil {
		if t.coldScrubActive.Load() || t.HasPendingColdBloomMaint() {
			return true
		}
		if t.checkpointLSN.Load() > 0 && t.committedSpillEpoch.Load() > 0 && t.persistedCommitLSN.Load() > 0 {
			ptrWrite, ptrScrubbed := t.coldPtrVersionWriteSeq.Load(), t.coldPtrVersionScrubbedSeq.Load()
			if ptrWrite >= ptrScrubbed && ptrWrite-ptrScrubbed >= coldPtrVersionScrubThreshold {
				return true
			}
			runWrite, runScrubbed := t.coldRunVersionWriteSeq.Load(), t.coldRunVersionScrubbedSeq.Load()
			if runWrite >= runScrubbed && runWrite-runScrubbed >= coldPtrVersionScrubThreshold {
				return true
			}
		}
	}
	return len(t.coldIdxRawAbortedState()) > 0
}

type openedQueueSnapshot struct {
	ckpt coldqueue.CheckpointData
	snap *ckptSnapshot
}

// OpenInstalledSnapshot opens both installed snapshot families (cold blocks and
// cold index) without appending RecShardReset or removing the install marker.
// The checkpoint LSN is validated before committing the cold index so a wrong
// snapLSN never swaps an unverified cold index directory into place.
func (a *ShardEngineAdapter) OpenInstalledSnapshot(ctx context.Context, manifest shard.SnapshotCutManifest) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if a.cold != nil {
		if phased, ok := a.cold.(coldqueue.InstallPhasedColdStore); ok {
			if err := phased.ReloadSnapshotFiles(ctx); err != nil {
				return nil, err
			}
		} else {
			if err := a.cold.ResetFromSnapshot(ctx); err != nil {
				return nil, err
			}
		}
	}

	expectedLSN := manifest.SnapLSN
	var ckpt coldqueue.CheckpointData
	if expectedLSN > 0 {
		if a.cold == nil {
			return nil, fmt.Errorf("statestore/queue: reset to snap lsn %d requires cold store: %w", expectedLSN, queue.ErrInvalidArg)
		}
		c, ok := a.cold.LatestCheckpoint(a.vshard)
		if !ok || c.CheckpointLSN != expectedLSN {
			return nil, fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d (present=%v) does not match snap lsn %d", c.CheckpointLSN, ok, expectedLSN)
		}
		ckpt = c
	} else if a.cold != nil {
		if c, ok := a.cold.LatestCheckpoint(a.vshard); ok && c.CheckpointLSN != 0 {
			return nil, fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d does not match snap lsn 0", c.CheckpointLSN)
		}
	}

	var snap *ckptSnapshot
	if len(ckpt.Payload) > 0 {
		var err error
		snap, err = decodeCheckpointPayload(ckpt.Payload)
		if err != nil {
			return nil, err
		}
	} else {
		snap = &ckptSnapshot{}
	}

	if pruner, ok := a.cold.(coldqueue.CheckpointCutPruner); ok {
		if err := pruner.PruneToCheckpoint(ctx, a.vshard); err != nil {
			return nil, err
		}
	}
	if a.coldIdx != nil {
		if err := a.coldIdx.CommitSnapshotInstall(); err != nil {
			return nil, err
		}
	}

	return &openedQueueSnapshot{
		ckpt: ckpt,
		snap: snap,
	}, nil
}

// VerifyCut checks that the opened block family and cold-index family form one
// consistent cut matching manifest.SnapLSN (verifying CutID,
// ColdIdxCommittedEpoch, evicted counts and digests, and CheckpointLSN) BEFORE
// mounting the new table, appending RecShardReset, or removing the install
// marker. If verification fails, any mounted ColdIndex state is wiped so no
// mismatched or corrupt ColdIndex remains live.
func (a *ShardEngineAdapter) VerifyCut(ctx context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	verified := false
	defer func() {
		if !verified && a.coldIdx != nil {
			_ = a.coldIdx.WipeForInstall()
			_ = a.coldIdx.AbortSnapshotInstall()
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	os, ok := opened.(*openedQueueSnapshot)
	if !ok || os == nil {
		return 0, fmt.Errorf("statestore/queue: unexpected opened snapshot type %T", opened)
	}
	expectedLSN := manifest.SnapLSN
	if os.ckpt.CheckpointLSN != expectedLSN {
		return os.ckpt.CheckpointLSN, fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d does not match snap lsn %d", os.ckpt.CheckpointLSN, expectedLSN)
	}

	snap := os.snap
	if snap == nil {
		snap = &ckptSnapshot{}
	}
	var shallowPtrCount, shallowItemCount int64
	for i := range snap.Pointers {
		pm := &snap.Pointers[i]
		if pm.StorageTier == ColdStorageTierPebble && pm.ColdCount > pm.ColdWheelCount {
			shallowPtrCount++
			shallowItemCount += pm.ColdCount - pm.ColdWheelCount
		}
	}

	// Cross-family cut verification between the 0x13 cold-block checkpoint and
	// the opened ColdIndex family.
	needsAuxCut := snap.EvictedColdPtrCount > 0 || snap.EvictedColdItemCount > 0 || snap.EvictedColdWheelCount > 0 ||
		snap.EvictedReadyPtrCount > 0 || snap.EvictedShallowPtrCount > 0 || snap.EvictedShallowItemCount > 0 ||
		snap.EvictedRunCount > 0 || snap.EvictedPendingFinCount > 0 ||
		shallowPtrCount > 0 || shallowItemCount > 0 || snap.ColdIdxCutID != ([16]byte{})
	if needsAuxCut {
		if a.coldIdx == nil {
			return 0, fmt.Errorf("statestore/queue: snapshot cut requires ColdIndex (evicted=%d shallow=%d evRuns=%d evPendFin=%d cutID=%x): %w",
				snap.EvictedColdPtrCount, shallowPtrCount, snap.EvictedRunCount, snap.EvictedPendingFinCount, snap.ColdIdxCutID, errBadCheckpoint)
		}
		if snap.ColdIdxCommittedEpoch == 0 {
			return 0, fmt.Errorf("statestore/queue: snapshot cut has zero ColdIdxCommittedEpoch: %w", errBadCheckpoint)
		}
		if commEp := a.coldIdx.CommittedEpoch(); commEp != snap.ColdIdxCommittedEpoch {
			return 0, fmt.Errorf("statestore/queue: ColdIndex committed epoch %d does not match checkpoint epoch %d: %w",
				commEp, snap.ColdIdxCommittedEpoch, errBadCheckpoint)
		}
		binding, found, err := a.coldIdx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)
		if err != nil {
			return 0, fmt.Errorf("statestore/queue: read ColdIndex cut binding for epoch %d: %w", snap.ColdIdxCommittedEpoch, err)
		}
		if !found {
			return 0, fmt.Errorf("statestore/queue: ColdIndex missing durable cut binding for checkpoint epoch %d: %w",
				snap.ColdIdxCommittedEpoch, errBadCheckpoint)
		}
		if binding.CutID == ([16]byte{}) ||
			binding.CheckpointLSN != os.ckpt.CheckpointLSN ||
			binding.CutID != snap.ColdIdxCutID ||
			binding.EvictedPtrCount != snap.EvictedColdPtrCount ||
			binding.EvictedItemCount != snap.EvictedColdItemCount ||
			binding.EvictedWheelCount != snap.EvictedColdWheelCount ||
			binding.ShallowFIFOPtrCount != shallowPtrCount ||
			binding.ShallowFIFOItemCount != shallowItemCount ||
			binding.EvictedReadyPtrCount != snap.EvictedReadyPtrCount ||
			binding.EvictedShallowPtrCount != snap.EvictedShallowPtrCount ||
			binding.EvictedShallowItemCount != snap.EvictedShallowItemCount ||
			binding.EvictedRunCount != snap.EvictedRunCount ||
			binding.EvictedRunItemCount != snap.EvictedRunItemCount ||
			binding.EvictedRunFOECount != snap.EvictedRunFOECount ||
			binding.EvictedRunUnfinalizedCount != snap.EvictedRunUnfinalizedCount ||
			binding.EvictedSingletonLockCount != snap.EvictedSingletonLockCount ||
			binding.EvictedPendingFinCount != snap.EvictedPendingFinCount ||
			binding.EvictedRunDigest != snap.EvictedRunDigest {
			return 0, fmt.Errorf("statestore/queue: ColdIndex cut binding mismatch for epoch %d (aux=%+v, ckpt lsn=%d cutID=%x evDigest=%x): %w",
				snap.ColdIdxCommittedEpoch, binding, os.ckpt.CheckpointLSN, snap.ColdIdxCutID, snap.EvictedRunDigest, errBadCheckpoint)
		}
	} else if a.coldIdx != nil && snap.ColdIdxCommittedEpoch > 0 {
		// Even without evicted/shallow items, when a ColdIndex epoch is
		// recorded in the checkpoint, require exact CommittedEpoch equality
		// and ensure the ColdIndex cut binding has a non-zero CutID and
		// matches CheckpointLSN and zero evicted counts/digest.
		if commEp := a.coldIdx.CommittedEpoch(); commEp != snap.ColdIdxCommittedEpoch {
			return 0, fmt.Errorf("statestore/queue: ColdIndex committed epoch %d does not match checkpoint epoch %d: %w",
				commEp, snap.ColdIdxCommittedEpoch, errBadCheckpoint)
		}
		binding, found, err := a.coldIdx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)
		if err != nil {
			return 0, fmt.Errorf("statestore/queue: read ColdIndex cut binding for epoch %d: %w", snap.ColdIdxCommittedEpoch, err)
		}
		if !found {
			return 0, fmt.Errorf("statestore/queue: ColdIndex missing durable cut binding for checkpoint epoch %d: %w",
				snap.ColdIdxCommittedEpoch, errBadCheckpoint)
		}
		if binding.CutID == ([16]byte{}) ||
			binding.CheckpointLSN != os.ckpt.CheckpointLSN ||
			binding.EvictedPtrCount != 0 ||
			binding.EvictedItemCount != 0 ||
			binding.EvictedWheelCount != 0 ||
			binding.ShallowFIFOPtrCount != 0 ||
			binding.ShallowFIFOItemCount != 0 ||
			binding.EvictedReadyPtrCount != 0 ||
			binding.EvictedShallowPtrCount != 0 ||
			binding.EvictedShallowItemCount != 0 ||
			binding.EvictedRunCount != 0 ||
			binding.EvictedRunItemCount != 0 ||
			binding.EvictedRunFOECount != 0 ||
			binding.EvictedRunUnfinalizedCount != 0 ||
			binding.EvictedSingletonLockCount != 0 ||
			binding.EvictedPendingFinCount != 0 ||
			binding.EvictedRunDigest != ([16]byte{}) {
			return 0, fmt.Errorf("statestore/queue: ColdIndex cut binding mismatch for non-evicted epoch %d (aux=%+v, ckpt lsn=%d): %w",
				snap.ColdIdxCommittedEpoch, binding, os.ckpt.CheckpointLSN, errBadCheckpoint)
		}
	} else if a.coldIdx != nil {
		if maxEp := a.coldIdx.MaxWrittenEpoch(); maxEp != 0 {
			return 0, fmt.Errorf("statestore/queue: ColdIndex has non-zero MaxWrittenEpoch %d for checkpoint with ColdIdxCommittedEpoch 0: %w",
				maxEp, errBadCheckpoint)
		}
		if commEp := a.coldIdx.CommittedEpoch(); commEp != 0 {
			return 0, fmt.Errorf("statestore/queue: ColdIndex has non-zero CommittedEpoch %d for checkpoint with ColdIdxCommittedEpoch 0: %w",
				commEp, errBadCheckpoint)
		}
	}

	tbl, err := a.newTable()
	if err != nil {
		return 0, err
	}
	if err := tbl.restoreFromCheckpointUnlocked(os.ckpt); err != nil {
		_ = tbl.Close()
		return 0, err
	}

	verified = true
	a.needsPruneBeforeReplay.Store(false)
	a.staging.forceNextApply.Store(false)
	a.swapTable(tbl)
	return expectedLSN, nil
}

// VerifyInstalledSnapshot opens and verifies the installed snapshot cut against
// expectedLSN.  Kept as a compatibility delegate over OpenInstalledSnapshot +
// VerifyCut.
func (a *ShardEngineAdapter) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	manifest := shard.SnapshotCutManifest{SnapLSN: expectedLSN}
	opened, err := a.OpenInstalledSnapshot(ctx, manifest)
	if err != nil {
		return 0, err
	}
	return a.VerifyCut(ctx, manifest, opened)
}
