package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

var (
	errSimInjectedColdIdx      = errors.New("sim: injected cold index error")
	errSimInjectedColdIdxRetry = fmt.Errorf("%w: %w", errSimInjectedColdIdx, ErrColdIndexDraining)
	errSimInjectedAppendFIFO   = errors.New("sim: injected AppendFIFO error")
)

// faultColdIndex wraps *MemColdIndex with deterministic atomic fault-injection
// toggles covering every ColdIndex read/write/delete/commit method.
type faultColdIndex struct {
	*MemColdIndex
	failGetItem         atomic.Bool
	failPutBatch        atomic.Bool
	failMarkDeleted     atomic.Bool
	failRecordCommitted atomic.Bool
	failDeleteKeys      atomic.Bool
	failScrubStep       atomic.Bool
}

var _ ColdIndex = (*faultColdIndex)(nil)

func newFaultColdIndex() *faultColdIndex {
	return &faultColdIndex{MemColdIndex: NewMemColdIndex()}
}

func (f *faultColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	if f.failGetItem.Load() {
		return ColdIndexEntry{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

func (f *faultColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	if len(itemKeys) > 0 && f.failGetItem.Load() {
		return nil, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, aborted)
}

func (f *faultColdIndex) PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error {
	if f.failPutBatch.Load() {
		return errSimInjectedColdIdx
	}
	return f.MemColdIndex.PutBatch(spillEpoch, entries)
}

func (f *faultColdIndex) MarkDeleted(retireEpoch uint64, keys []ColdIndexDeleteKey) error {
	if f.failMarkDeleted.Load() {
		return errSimInjectedColdIdx
	}
	return f.MemColdIndex.MarkDeleted(retireEpoch, keys)
}

func (f *faultColdIndex) WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error {
	if f.failPutBatch.Load() && (len(batch.Items) > 0 || len(batch.ShallowItems) > 0 || len(batch.ReadyPtrs) > 0 || len(batch.ReadyScopes) > 0 || len(batch.Runs) > 0 || len(batch.UpdateRuns) > 0 || len(batch.PendingFinalizes) > 0) {
		return errSimInjectedColdIdx
	}
	if f.failMarkDeleted.Load() && (len(batch.RetireItemKeys) > 0 || len(batch.RetireShallowKeys) > 0 || len(batch.RetireReadyPtrKeys) > 0 || len(batch.RetireReadyScopeKeys) > 0 || len(batch.UpdateRuns) > 0 || len(batch.RetireRuns) > 0 || len(batch.RetirePendingFinalizes) > 0) {
		return errSimInjectedColdIdx
	}
	return f.MemColdIndex.WriteSpillBatch(spillEpoch, batch)
}

func (f *faultColdIndex) RecordCommittedEpoch(committedEpoch uint64) error {
	if f.failRecordCommitted.Load() {
		return errSimInjectedColdIdxRetry
	}
	return f.MemColdIndex.RecordCommittedEpoch(committedEpoch)
}

func (f *faultColdIndex) RecordCheckpointCut(binding ColdCheckpointCutBinding) error {
	if f.failRecordCommitted.Load() {
		return errSimInjectedColdIdxRetry
	}
	return f.MemColdIndex.RecordCheckpointCut(binding)
}

func (f *faultColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	if f.failDeleteKeys.Load() {
		return errSimInjectedColdIdxRetry
	}
	return f.MemColdIndex.DeleteKeys(maxSpillEpoch, keys)
}

func (f *faultColdIndex) DeleteReadyKeys(maxEpoch uint64, ptrKeys []ColdReadyPtrKey, scopeKeys []ColdReadyScopeKey) error {
	if f.failDeleteKeys.Load() {
		return errSimInjectedColdIdxRetry
	}
	return f.MemColdIndex.DeleteReadyKeys(maxEpoch, ptrKeys, scopeKeys)
}

func (f *faultColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	if f.failDeleteKeys.Load() {
		return errSimInjectedColdIdxRetry
	}
	return f.MemColdIndex.DeleteRunKeys(maxSpillEpoch, keys)
}

func (f *faultColdIndex) GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	if f.failGetItem.Load() {
		return ColdRunMeta{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetColdRun(groupID, maxValidEpoch, aborted)
}

func (f *faultColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	if f.failGetItem.Load() {
		return [16]byte{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetColdSingletonLock(scopeL4, keyHash, maxValidEpoch, aborted)
}

func (f *faultColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	if f.failGetItem.Load() {
		return [16]byte{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetColdRunByItem(itemIDHash, maxValidEpoch, aborted)
}

func (f *faultColdIndex) GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	if f.failGetItem.Load() {
		return ColdPendingFinalize{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetColdPendingFinalize(enqueueLSN, groupID, maxValidEpoch, aborted)
}

func (f *faultColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	if f.failGetItem.Load() {
		return ColdPendingFinalize{}, false, errSimInjectedColdIdx
	}
	return f.MemColdIndex.GetColdPendingFinalizeByItemKey(itemKey, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByPointerListResult, error) {
	if f.failGetItem.Load() {
		return ColdRunByPointerListResult{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ListColdRunsByPointer(opts, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error) {
	if f.failGetItem.Load() {
		return ColdRunByScopeTSListResult{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ListColdRunsByScopeTS(opts, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	if f.failGetItem.Load() {
		return ColdRunListAllResult{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ListColdRunsAll(opts, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if f.failGetItem.Load() {
		return ColdPendingFinalizeListResult{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ListColdPendingFinalizes(opts, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if f.failGetItem.Load() {
		return ColdPendingFinalizeListResult{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ListColdPendingFinalizesByScope(opts, maxValidEpoch, aborted)
}

func (f *faultColdIndex) ScrubStep(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry) bool,
) (ColdIndexScrubStats, error) {
	if f.failScrubStep.Load() {
		return ColdIndexScrubStats{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ScrubStep(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

func (f *faultColdIndex) ScrubStepWithPtrMeta(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
) (ColdIndexScrubStats, error) {
	if f.failScrubStep.Load() {
		return ColdIndexScrubStats{}, errSimInjectedColdIdx
	}
	return f.MemColdIndex.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

// simHookColdStore wraps *coldqueue.ODirectFIFOWheelStore while preserving
// ColdQueueStore, ColdMaintenanceStore, CheckpointCutPruner, and
// InstallPhasedColdStore via embedding, adding deterministic fault/sync hooks
// around AppendFIFO and PinSnapshotWithHandle.
type simHookColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	mu                  sync.Mutex
	onBeforeAppendFIFO  func(call int, lane coldqueue.LaneID, items []coldqueue.ColdItem) error
	onAfterAppendFIFO   func(call int, lane coldqueue.LaneID, items []coldqueue.ColdItem)
	onBeforePinSnapshot func(minSnapLSN uint64)
	appendCalls         atomic.Int32
}

var (
	_ coldqueue.ColdQueueStore         = (*simHookColdStore)(nil)
	_ coldqueue.ColdMaintenanceStore   = (*simHookColdStore)(nil)
	_ coldqueue.CheckpointCutPruner    = (*simHookColdStore)(nil)
	_ coldqueue.InstallPhasedColdStore = (*simHookColdStore)(nil)
)

func (w *simHookColdStore) AppendFIFO(
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	parked bool,
	items []coldqueue.ColdItem,
) ([]coldqueue.ColdLocHint, error) {
	call := int(w.appendCalls.Add(1))
	w.mu.Lock()
	beforeFn := w.onBeforeAppendFIFO
	afterFn := w.onAfterAppendFIFO
	w.mu.Unlock()
	if beforeFn != nil {
		if err := beforeFn(call, lane, items); err != nil {
			return nil, err
		}
	}
	hints, err := w.ODirectFIFOWheelStore.AppendFIFO(vshard, ptr, lane, parked, items)
	if err == nil && afterFn != nil {
		afterFn(call, lane, items)
	}
	return hints, err
}

func (w *simHookColdStore) BeginPinSnapshot(minSnapLSN uint64) (uint64, uint64, error) {
	return w.BeginPinSnapshotContext(context.Background(), minSnapLSN)
}

func (w *simHookColdStore) BeginPinSnapshotContext(ctx context.Context, minSnapLSN uint64) (uint64, uint64, error) {
	w.mu.Lock()
	fn := w.onBeforePinSnapshot
	w.mu.Unlock()
	if fn != nil {
		fn(minSnapLSN)
	}
	return w.ODirectFIFOWheelStore.BeginPinSnapshotContext(ctx, minSnapLSN)
}

func (w *simHookColdStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []coldqueue.SnapshotFile, func(), error) {
	w.mu.Lock()
	fn := w.onBeforePinSnapshot
	w.mu.Unlock()
	if fn != nil {
		fn(minSnapLSN)
	}
	return w.ODirectFIFOWheelStore.PinSnapshotWithHandle(minSnapLSN)
}

func pointerColdWheelCount(tbl *Table, ptr queue.PointerKey) (int64, bool) {
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps != nil && ps.coldMetaLoaded {
		cnt := ps.coldWheelCount
		st.mu.Unlock()
		return cnt, true
	}
	st.mu.Unlock()
	if tbl.coldIdx != nil {
		maxValid, aborted := tbl.coldIdxReadState()
		if meta, ok, err := tbl.coldIdx.GetPointerMeta(ptr.Scope.L4, ptr.PointerHash(), maxValid, aborted); err == nil && ok {
			return meta.ColdWheelCount, true
		}
	}
	return 0, false
}

// ============================================================================
// 1. TestSim_WheelPartialConsumedIdxCrashRecovery
// ============================================================================

func TestSim_WheelPartialConsumedIdxCrashRecovery(t *testing.T) {
	t.Run("TrimDeadWheel_PartialSegment", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7101))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		coldOpts := coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		}
		cold, err := coldqueue.Open(coldOpts)
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}

		idxFS := vfs.NewMem()
		const idxDir = "/sim-wheel-trim-idx"
		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            idxFS,
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		if err != nil {
			_ = cold.Close()
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}

		const vshard coldqueue.VShardID = 1
		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:    vshard,
			Log:       log,
			Clock:     clk,
			Cold:      cold,
			ColdIndex: coldIdx,
			MaxKHot:   4,
			MinKHot:   4,
		})
		if err != nil {
			_ = coldIdx.Close()
			_ = cold.Close()
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		ptr := perfTestPtr(7, 1, 1, 10, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue 20 far-future items (> L0MaxHorizonMS = 60s) into the same
		// L1 60s wheel bucket so all 20 land in a SINGLE wheel segment.
		const totalItems = 20
		const cancelCount = 10
		itemHashes := make([]queue.ItemKey, totalItems)
		for i := range totalItems {
			id := []byte(fmt.Sprintf("tw-%02d", i))
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  id,
				AtMS:    now + 120_000 + int64(i)*10,
				Payload: []byte(fmt.Sprintf("payload-%02d", i)),
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			itemHashes[i] = resp.ItemIDHash
		}
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("initial SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
		}
		if st := tbl.Stats(); st.ColdItemCount != totalItems {
			t.Fatalf("expected ColdItemCount=%d after spill, got %d", totalItems, st.ColdItemCount)
		}

		// Cancel items 0..9; keep 10..19 live.
		for i := range cancelCount {
			if err := tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptr,
				ItemIDHash: itemHashes[i],
				GroupID:    gid,
			}); err != nil {
				t.Fatalf("CancelItem %d: %v", i, err)
			}
		}

		// Advance clock past AtMS and run MaintainCold -> TrimDeadWheel trims
		// items 0..9 (consumedIdx = 10), stops at live item 10, decrements
		// ColdWheelCount 20 -> 10.
		clk.Advance(3 * time.Minute)
		mStats, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		if err != nil {
			t.Fatalf("MaintainCold before crash: %v", err)
		}
		if mStats.WheelItemsTrimmed != cancelCount {
			t.Fatalf("MaintainCold WheelItemsTrimmed=%d, want %d", mStats.WheelItemsTrimmed, cancelCount)
		}
		wheelCnt, ok := pointerColdWheelCount(tbl, ptr)
		if !ok || wheelCnt != totalItems-cancelCount {
			t.Fatalf("before crash ColdWheelCount: ok=%v ColdWheelCount=%d, want %d", ok, wheelCnt, totalItems-cancelCount)
		}

		// Checkpoint 0x13 (must persist WheelPopOffsets with ConsumedIdx=10).
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint after trim: wrote=%v err=%v", wrote, err)
		}
		ckptBeforeCrash, ok := cold.LatestCheckpoint(vshard)
		if !ok || len(ckptBeforeCrash.WheelPopOffsets) != 1 || ckptBeforeCrash.WheelPopOffsets[0].ConsumedIdx != cancelCount {
			t.Fatalf("expected 1 WheelPopOffset with ConsumedIdx=%d, got ok=%v offsets=%+v",
				cancelCount, ok, ckptBeforeCrash.WheelPopOffsets)
		}

		// Simulate abrupt power loss keeping only fsynced SimFS data (no cold.Close!).
		coldFS.Crash(sim.PowerLossDropAll)
		_ = tbl.Close()
		if err := coldIdx.Close(); err != nil {
			t.Fatalf("coldIdx.Close: %v", err)
		}

		// Reopen cold store + PebbleColdIndex + Table from 0x13 checkpoint.
		cold2, err := coldqueue.Open(coldOpts)
		if err != nil {
			t.Fatalf("reopen coldqueue: %v", err)
		}
		defer func() { _ = cold2.Close() }()
		if err := cold2.Recover(ctx); err != nil {
			t.Fatalf("cold2.Recover: %v", err)
		}
		recCkpt, ok := cold2.LatestCheckpoint(vshard)
		if !ok || recCkpt.CheckpointLSN != ckptBeforeCrash.CheckpointLSN {
			t.Fatalf("recovered checkpoint mismatch: ok=%v got=%d want=%d", ok, recCkpt.CheckpointLSN, ckptBeforeCrash.CheckpointLSN)
		}
		coldIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            idxFS,
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("reopen PebbleColdIndex: %v", err)
		}
		defer func() { _ = coldIdx2.Close() }()

		log2 := NewLocalLog()
		log2.AutoCommit = true
		log2.AutoPersist = true
		log2.SetBaseLSN(recCkpt.CheckpointLSN)
		tbl2, err := NewTable(TableOptions{
			VShard:    vshard,
			Log:       log2,
			Clock:     clk,
			Cold:      cold2,
			ColdIndex: coldIdx2,
			MaxKHot:   4,
			MinKHot:   4,
		})
		if err != nil {
			t.Fatalf("NewTable recovery: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		log2.BindTable(tbl2)
		if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}

		// Run MaintainCold again after crash recovery: MUST NOT re-trim 0..9 or
		// double-decrement ColdWheelCount or prematurely prune pointer P.
		mStats2, err := tbl2.MaintainCold(ctx, clk.NowMS(), 0, 0)
		if err != nil {
			t.Fatalf("MaintainCold post-crash: %v", err)
		}
		if mStats2.WheelItemsTrimmed != 0 {
			t.Fatalf("post-crash MaintainCold re-trimmed %d items (WheelPopOffsets lost!)", mStats2.WheelItemsTrimmed)
		}
		wheelCnt2, ok := pointerColdWheelCount(tbl2, ptr)
		if !ok {
			t.Fatalf("pointer P was prematurely pruned after post-crash MaintainCold")
		}
		if wheelCnt2 != totalItems-cancelCount {
			t.Fatalf("ColdWheelCount=%d after post-crash MaintainCold, want %d (double-decremented!)",
				wheelCnt2, totalItems-cancelCount)
		}

		// PromoteDue + drain all remaining live items 10..19.
		promoted, err := tbl2.PromoteDue(ctx, clk.NowMS())
		if err != nil {
			t.Fatalf("PromoteDue post-crash: %v", err)
		}
		if promoted != totalItems-cancelCount {
			t.Fatalf("PromoteDue promoted=%d, want %d", promoted, totalItems-cancelCount)
		}

		got := make(map[string]int, totalItems-cancelCount)
		for {
			resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, ClientID: "w-trim"})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				got[string(it.ItemID)]++
				if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease(%s): %v", it.ItemID, err)
				}
			}
		}
		for i := range totalItems {
			id := fmt.Sprintf("tw-%02d", i)
			want := 1
			if i < cancelCount {
				want = 0
			}
			if got[id] != want {
				t.Fatalf("item %s claimed %d times, want %d", id, got[id], want)
			}
		}
		if st := tbl2.Stats(); st.ColdItemCount != 0 || st.BacklogSize != 0 || st.InProgCount != 0 {
			t.Fatalf("non-zero post-drain stats: %+v", st)
		}
	})

	t.Run("BudgetedPromoteDue_AckedNoResurrection", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7102))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		coldOpts := coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                false,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
			StormThresholdBytes:   64 << 20, // keep PromoteDue in direct HeadWindow mode
		}
		cold, err := coldqueue.Open(coldOpts)
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}

		idxFS := vfs.NewMem()
		const idxDir = "/sim-wheel-budget-idx"
		cache := pebble.NewCache(8 << 20)
		defer cache.Unref()
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            idxFS,
			Cache:         cache,
			MemTableBytes: 4 << 20,
		})
		if err != nil {
			_ = cold.Close()
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}

		const (
			vshard     coldqueue.VShardID = 2
			totalItems                    = 4_200
			budgetMax                     = 4_096 // exact CascadeBudget.MaxItems in Table.PromoteDue
		)
		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = false
		tbl, err := NewTable(TableOptions{
			VShard:    vshard,
			Log:       log,
			Clock:     clk,
			Cold:      cold,
			ColdIndex: coldIdx,
			MaxKHot:   4_200,
			MinKHot:   4_200,
		})
		if err != nil {
			_ = coldIdx.Close()
			_ = cold.Close()
			t.Fatalf("NewTable: %v", err)
		}
		log.BindTable(tbl)

		ptr := perfTestPtr(7, 1, 1, 20, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		muts := make([]Mutation, totalItems)
		for i := range totalItems {
			id := []byte(fmt.Sprintf("bw-%04d", i))
			muts[i] = Mutation{
				Op:         OpEnqueue,
				Pointer:    ptr,
				GroupID:    gid,
				ItemIDHash: queue.HashItemID(id),
				AtMS:       now + 120_000 + int64(i%10_000),
				NowMS:      now,
				ItemID:     id,
				Payload:    []byte("p"),
			}
		}
		lastLSN := enqueueBulkReplicated(t, tbl, log, muts)
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, lastLSN); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint initial: wrote=%v err=%v", wrote, err)
		}
		if st := tbl.Stats(); st.ColdItemCount != totalItems {
			t.Fatalf("ColdItemCount=%d, want %d", st.ColdItemCount, totalItems)
		}

		// Advance clock past AtMS and run ONE PromoteDue call, which stops
		// mid-segment at the 4,096-item CascadeBudget limit.
		clk.Advance(3 * time.Minute)
		promoted1, err := tbl.PromoteDue(ctx, clk.NowMS())
		if err != nil {
			t.Fatalf("PromoteDue(1): %v", err)
		}
		if promoted1 != budgetMax {
			t.Fatalf("PromoteDue(1) promoted=%d, want %d", promoted1, budgetMax)
		}

		// Claim and ack ALL 4,096 promoted items (normal ack -> no tombstones!).
		log.AutoPersist = true
		ackedFirstBatch := make(map[string]struct{}, promoted1)
		for len(ackedFirstBatch) < promoted1 {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 256, ClientID: "w-b1"})
			if err != nil {
				t.Fatalf("ClaimBatch firstBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				t.Fatalf("firstBatch stalled after %d/%d items", len(ackedFirstBatch), promoted1)
			}
			ackMuts := make([]Mutation, len(resp.Items))
			for i, it := range resp.Items {
				ackedFirstBatch[string(it.ItemID)] = struct{}{}
				ackMuts[i] = Mutation{
					Op:         OpAckLease,
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					NowMS:      clk.NowMS(),
				}
			}
			lastLSN = enqueueBulkReplicated(t, tbl, log, ackMuts)
		}

		// Checkpoint 0x13 (must record non-zero WheelPopOffsets for partial segment).
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, lastLSN); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint mid-segment: wrote=%v err=%v", wrote, err)
		}
		ckptMid, ok := cold.LatestCheckpoint(vshard)
		if !ok || len(ckptMid.WheelPopOffsets) == 0 {
			t.Fatalf("expected persisted WheelPopOffsets after mid-segment PromoteDue, got ok=%v offsets=%+v", ok, ckptMid.WheelPopOffsets)
		}

		// Abrupt crash keeping only fsynced writes + reopen + RestoreFromCheckpoint.
		coldFS.Crash(sim.PowerLossDropAll)
		_ = tbl.Close()
		if err := coldIdx.Close(); err != nil {
			t.Fatalf("coldIdx.Close: %v", err)
		}

		cold2, err := coldqueue.Open(coldOpts)
		if err != nil {
			t.Fatalf("reopen coldqueue: %v", err)
		}
		defer func() { _ = cold2.Close() }()
		if err := cold2.Recover(ctx); err != nil {
			t.Fatalf("cold2.Recover: %v", err)
		}
		recCkpt, ok := cold2.LatestCheckpoint(vshard)
		if !ok || recCkpt.CheckpointLSN != ckptMid.CheckpointLSN {
			t.Fatalf("recovered checkpoint mismatch: ok=%v got=%d want=%d", ok, recCkpt.CheckpointLSN, ckptMid.CheckpointLSN)
		}
		coldIdx2, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            idxFS,
			Cache:         cache,
			MemTableBytes: 4 << 20,
		})
		if err != nil {
			t.Fatalf("reopen PebbleColdIndex: %v", err)
		}
		defer func() { _ = coldIdx2.Close() }()

		log2 := NewLocalLog()
		log2.AutoCommit = true
		log2.AutoPersist = true
		log2.SetBaseLSN(recCkpt.CheckpointLSN)
		tbl2, err := NewTable(TableOptions{
			VShard:    vshard,
			Log:       log2,
			Clock:     clk,
			Cold:      cold2,
			ColdIndex: coldIdx2,
			MaxKHot:   4_200,
			MinKHot:   4_200,
		})
		if err != nil {
			t.Fatalf("NewTable recovery: %v", err)
		}
		defer func() { _ = tbl2.Close() }()
		log2.BindTable(tbl2)
		if err := tbl2.RestoreFromCheckpoint(recCkpt); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}

		// PromoteDue after crash must promote ONLY the remaining 104 items
		// (ZERO resurrection of any of the 4,096 already-acked items!).
		wantRem := totalItems - promoted1
		promoted2, err := tbl2.PromoteDue(ctx, clk.NowMS())
		if err != nil {
			t.Fatalf("PromoteDue post-crash: %v", err)
		}
		if promoted2 != wantRem {
			t.Fatalf("post-crash PromoteDue promoted=%d, want %d (resurrection or loss!)", promoted2, wantRem)
		}

		ackedSecondBatch := make(map[string]struct{}, wantRem)
		for {
			resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 256, ClientID: "w-b2"})
			if err != nil {
				t.Fatalf("ClaimBatch secondBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				if _, resurrected := ackedFirstBatch[id]; resurrected {
					t.Fatalf("already-acked item %s was resurrected after crash!", id)
				}
				if _, dup := ackedSecondBatch[id]; dup {
					t.Fatalf("item %s claimed twice in secondBatch!", id)
				}
				ackedSecondBatch[id] = struct{}{}
				if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease(%s): %v", id, err)
				}
			}
		}
		if len(ackedSecondBatch) != wantRem {
			t.Fatalf("secondBatch drained %d items, want %d", len(ackedSecondBatch), wantRem)
		}
		if len(ackedFirstBatch)+len(ackedSecondBatch) != totalItems {
			t.Fatalf("total drained %d != %d", len(ackedFirstBatch)+len(ackedSecondBatch), totalItems)
		}
		if wheelCnt, ok := pointerColdWheelCount(tbl2, ptr); ok && wheelCnt != 0 {
			t.Fatalf("expected ColdWheelCount==0, got %d", wheelCnt)
		}
		if st := tbl2.Stats(); st.ColdItemCount != 0 || st.BacklogSize != 0 || st.InProgCount != 0 {
			t.Fatalf("expected drained stats (ColdItemCount=0, BacklogSize=0), got %+v", st)
		}
	})
}

// ============================================================================
// 2. TestSim_ColdIndexErrorHaltsApplyAndBlocksCheckpoint
// ============================================================================

func TestSim_ColdIndexErrorHaltsApplyAndBlocksCheckpoint(t *testing.T) {
	ctx := context.Background()

	openFaultShard := func(t *testing.T, seed uint64) (*realEnv, *faultColdIndex) {
		t.Helper()
		fIdx := newFaultColdIndex()
		env := openRealEnv(t, seed, nil, func(o *ShardOptions) {
			o.ColdIndex = fIdx
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		return env, fIdx
	}

	// (a) failGetItem during Apply of Enqueue / Claim / MutateItemByID halts
	// Apply (LastApplyError != nil, appliedLSN does NOT advance); clearing
	// failGetItem and retrying Apply succeeds cleanly.
	t.Run("FailGetItem_HaltsApply_AndRecoversOnRetry", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7201))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		fIdx := newFaultColdIndex()
		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       log,
			Clock:     clk,
			Cold:      cold,
			ColdIndex: fIdx,
			MaxKHot:   1,
			MinKHot:   1,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfTestPtr(8, 1, 1, 1, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue 4 items: item-0 stays hot, items 1..3 spill to cold.
		coldIDs := make([][]byte, 4)
		coldHashes := make([]queue.ItemKey, 4)
		for i := range 4 {
			id := []byte(fmt.Sprintf("fgi-%d", i))
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  id,
				AtMS:    now + int64((i+1)*10),
				Payload: []byte(fmt.Sprintf("pl-%d", i)),
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			coldIDs[i] = id
			coldHashes[i] = resp.ItemIDHash
		}
		tbl.DrainAsyncSpills()
		if tbl.Stats().ColdItemCount != 3 {
			t.Fatalf("expected 3 cold items, got %d", tbl.Stats().ColdItemCount)
		}

		verifyHaltedApply := func(label string, mut Mutation) {
			t.Helper()
			beforeLSN := tbl.Stats().AppliedLSN
			nextLSN := max(beforeLSN, log.LastLSN()) + 1
			payload := AppendMutations(nil, []Mutation{mut})
			if err := tbl.AddReplicated(nextLSN, payload); err != nil {
				t.Fatalf("%s AddReplicated(%d): %v", label, nextLSN, err)
			}
			fIdx.failGetItem.Store(true)
			commitErr := tbl.Commit(nextLSN)
			if !errors.Is(commitErr, errSimInjectedColdIdx) {
				t.Fatalf("%s Commit(%d): got err=%v, want %v", label, nextLSN, commitErr, errSimInjectedColdIdx)
			}
			if !errors.Is(tbl.LastApplyError(), errSimInjectedColdIdx) {
				t.Fatalf("%s LastApplyError=%v, want %v", label, tbl.LastApplyError(), errSimInjectedColdIdx)
			}
			if gotLSN := tbl.Stats().AppliedLSN; gotLSN != beforeLSN {
				t.Fatalf("%s appliedLSN advanced on ColdIndex error: got %d, want %d", label, gotLSN, beforeLSN)
			}

			// Clear fault and retry Apply: must advance cleanly and clear LastApplyError.
			fIdx.failGetItem.Store(false)
			if err := tbl.Apply(nextLSN); err != nil {
				t.Fatalf("%s retry Apply(%d): %v", label, nextLSN, err)
			}
			if tbl.LastApplyError() != nil {
				t.Fatalf("%s LastApplyError still set after retry: %v", label, tbl.LastApplyError())
			}
			if gotLSN := tbl.Stats().AppliedLSN; gotLSN != nextLSN {
				t.Fatalf("%s appliedLSN=%d after retry, want %d", label, gotLSN, nextLSN)
			}
			log.SetBaseLSN(nextLSN)
		}

		// 1. Replicated Enqueue (checks ColdIndex for duplicate; force unseeded
		//    Bloom bypass so a fresh key probes ColdIndex and triggers the fault).
		tbl.coldItemBloom.ResetUnseeded()
		newID := []byte("fgi-new-enq")
		verifyHaltedApply("Enqueue", Mutation{
			Op:         OpEnqueue,
			Pointer:    ptr,
			GroupID:    gid,
			ItemIDHash: queue.HashItemID(newID),
			AtMS:       now + 500,
			NowMS:      now,
			ItemID:     newID,
			Payload:    []byte("new-pl"),
		})

		// 2. Replicated Claim targeting cold item-1 (fromCold pre-alloc + applyClaimLocked).
		verifyHaltedApply("Claim", Mutation{
			Op:             OpClaim,
			Pointer:        ptr,
			GroupID:        gid,
			ItemIDHash:     coldHashes[1],
			AtMS:           now + 20,
			EnqueueLSN:     2,
			LeaseToken:     1,
			NowMS:          now + 1000,
			LeaseExpiresAt: now + 6000,
			ItemID:         coldIDs[1],
			Payload:        []byte("pl-1"),
		})

		// 3. Replicated MutateItemByID (Delete) targeting cold item-2.
		verifyHaltedApply("MutateItemByID", Mutation{
			Op:                 OpMutateItemByID,
			ItemIDHash:         coldHashes[2],
			NowMS:              now + 1000,
			MutateDelete:       true,
			MutateUnleasedOnly: true,
		})
	})

	// (b) failPutBatch, failMarkDeleted, and failRecordCommitted each record
	// LastColdIdxError != nil (and Shard.BackgroundError != nil) AND block
	// SpillAndCheckpoint / FlushAndCheckpoint BEFORE writing 0x13 checkpoint.
	t.Run("FailPutBatch_BlocksCheckpoint", func(t *testing.T) {
		env, fIdx := openFaultShard(t, 7202)
		tbl := env.sh.Table()
		ptr := makePtr(2, 0, 7202)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Establish an initial clean checkpoint.
		for i := range 2 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("fpb-init-%d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("init"),
			}); err != nil {
				t.Fatalf("Enqueue init %d: %v", i, err)
			}
		}
		ckptBefore, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptBefore == 0 {
			t.Fatalf("initial FlushAndCheckpoint: lsn=%d err=%v", ckptBefore, err)
		}

		// Arm failPutBatch and enqueue an item that triggers a cold spill.
		fIdx.failPutBatch.Store(true)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte("fpb-fail"),
			AtMS:    now + 100,
			Payload: []byte("spill"),
		}); err != nil {
			t.Fatalf("Enqueue fpb-fail: %v", err)
		}
		tbl.DrainAsyncSpills()

		if !errors.Is(tbl.LastColdIdxError(), errSimInjectedColdIdx) {
			t.Fatalf("LastColdIdxError=%v, want %v", tbl.LastColdIdxError(), errSimInjectedColdIdx)
		}
		if !errors.Is(env.sh.BackgroundError(), errSimInjectedColdIdx) {
			t.Fatalf("Shard.BackgroundError=%v, want %v", env.sh.BackgroundError(), errSimInjectedColdIdx)
		}
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().AppliedLSN); !errors.Is(err, errSimInjectedColdIdx) || wrote {
			t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v, want wrote=false err=%v", wrote, err, errSimInjectedColdIdx)
		}
		if got := tbl.CheckpointLSN(); got != ckptBefore {
			t.Fatalf("CheckpointLSN advanced despite failPutBatch: got %d, want %d", got, ckptBefore)
		}
		if ck, ok := env.cold.LatestCheckpoint(env.sh.vshard); !ok || ck.CheckpointLSN != ckptBefore {
			t.Fatalf("0x13 checkpoint on disk advanced: ok=%v lsn=%d want %d", ok, ck.CheckpointLSN, ckptBefore)
		}
	})

	t.Run("FailMarkDeleted_BlocksCheckpoint", func(t *testing.T) {
		env, fIdx := openFaultShard(t, 7203)
		tbl := env.sh.Table()
		ptr := makePtr(3, 0, 7203)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := range 3 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("fmd-%d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		ckptBefore, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptBefore == 0 {
			t.Fatalf("initial FlushAndCheckpoint: lsn=%d err=%v", ckptBefore, err)
		}

		// Drain the single hot item so the next ClaimBatch refills from cold
		// and calls queuePendingIdxDeletesLocked -> MarkDeleted.
		env.clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(c0.Items) != 1 {
			t.Fatalf("Claim hot: items=%d err=%v", len(c0.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack hot: %v", err)
		}

		fIdx.failMarkDeleted.Store(true)
		if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1}); err != nil && !errors.Is(err, errSimInjectedColdIdx) {
			t.Fatalf("Claim refill: %v", err)
		}

		if !errors.Is(tbl.LastColdIdxError(), errSimInjectedColdIdx) {
			t.Fatalf("LastColdIdxError=%v, want %v", tbl.LastColdIdxError(), errSimInjectedColdIdx)
		}
		if !errors.Is(env.sh.BackgroundError(), errSimInjectedColdIdx) {
			t.Fatalf("Shard.BackgroundError=%v, want %v", env.sh.BackgroundError(), errSimInjectedColdIdx)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); !errors.Is(err, errSimInjectedColdIdx) {
			t.Fatalf("FlushAndCheckpoint: got err=%v, want %v", err, errSimInjectedColdIdx)
		}
		if got := tbl.CheckpointLSN(); got != ckptBefore {
			t.Fatalf("CheckpointLSN advanced despite failMarkDeleted: got %d, want %d", got, ckptBefore)
		}
	})

	t.Run("FailRecordCommitted_BlocksCheckpoint", func(t *testing.T) {
		env, fIdx := openFaultShard(t, 7204)
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 7204)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := range 2 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("frc-%d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		ckptBefore, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptBefore == 0 {
			t.Fatalf("initial FlushAndCheckpoint: lsn=%d err=%v", ckptBefore, err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte("frc-2"),
			AtMS:    now + 50,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue frc-2: %v", err)
		}

		fIdx.failRecordCommitted.Store(true)
		if _, err := env.sh.FlushAndCheckpoint(ctx); !errors.Is(err, errSimInjectedColdIdx) {
			t.Fatalf("FlushAndCheckpoint: got err=%v, want %v", err, errSimInjectedColdIdx)
		}
		if !errors.Is(tbl.LastColdIdxError(), errSimInjectedColdIdx) {
			t.Fatalf("LastColdIdxError=%v, want %v", tbl.LastColdIdxError(), errSimInjectedColdIdx)
		}
		if !errors.Is(env.sh.BackgroundError(), errSimInjectedColdIdx) {
			t.Fatalf("Shard.BackgroundError=%v, want %v", env.sh.BackgroundError(), errSimInjectedColdIdx)
		}
		if got := tbl.CheckpointLSN(); got != ckptBefore {
			t.Fatalf("CheckpointLSN advanced despite failRecordCommitted: got %d, want %d", got, ckptBefore)
		}

		// RecordCommittedEpoch failure is retryable: once cleared, a subsequent
		// normal FlushAndCheckpoint succeeds and clears LastColdIdxError().
		fIdx.failRecordCommitted.Store(false)
		ckptAfter, err := env.sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptAfter <= ckptBefore {
			t.Fatalf("recovery FlushAndCheckpoint after clearing failRecordCommitted: lsn=%d (want >%d) err=%v",
				ckptAfter, ckptBefore, err)
		}
		if err := tbl.LastColdIdxError(); err != nil {
			t.Fatalf("LastColdIdxError still set after recovery checkpoint: %v", err)
		}
		if err := env.sh.BackgroundError(); err != nil {
			t.Fatalf("Shard.BackgroundError still set after recovery checkpoint: %v", err)
		}
	})

	// (c) failDeleteKeys retains the batch in tbl.pendingIdxDeletes
	// (hasPendingIdxDeletes == true), records LastColdIdxError != nil, and once
	// cleared, a subsequent normal FlushAndCheckpoint succeeds, drains pending
	// deletes cleanly, and clears LastColdIdxError().
	t.Run("FailDeleteKeys_RetainsPendingAndDrainsAfterClear", func(t *testing.T) {
		env, fIdx := openFaultShard(t, 7205)
		tbl := env.sh.Table()
		ptr := makePtr(5, 0, 7205)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		var spilledHash queue.ItemKey
		for i := range 3 {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("fdk-%d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("p"),
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			if i == 1 {
				spilledHash = resp.ItemIDHash
			}
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("initial FlushAndCheckpoint: %v", err)
		}

		// Claim hot item-0 + refill cold item-1 (queues pendingIdxDeletes).
		env.clk.Advance(time.Second)
		c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(c0.Items) != 1 {
			t.Fatalf("Claim 0: items=%d err=%v", len(c0.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack 0: %v", err)
		}
		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(c1.Items) != 1 || c1.Items[0].ItemIDHash != spilledHash {
			t.Fatalf("Claim 1 (refilled): items=%+v err=%v", c1.Items, err)
		}
		if !tbl.hasPendingIdxDeletes.Load() {
			t.Fatalf("expected hasPendingIdxDeletes == true after cold refill")
		}

		// Fail DeleteKeys during checkpoint post-commit drain.
		fIdx.failDeleteKeys.Store(true)
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint (step 4 DeleteKeys fails): %v", err)
		}
		if !errors.Is(tbl.LastColdIdxError(), errSimInjectedColdIdx) {
			t.Fatalf("LastColdIdxError=%v, want %v", tbl.LastColdIdxError(), errSimInjectedColdIdx)
		}
		if !errors.Is(env.sh.BackgroundError(), errSimInjectedColdIdx) {
			t.Fatalf("Shard.BackgroundError=%v, want %v", env.sh.BackgroundError(), errSimInjectedColdIdx)
		}
		if !tbl.hasPendingIdxDeletes.Load() {
			t.Fatalf("expected hasPendingIdxDeletes == true after failed DeleteKeys")
		}
		tbl.coldGateMu.Lock()
		pendingLen := len(tbl.pendingIdxDeletes)
		tbl.coldGateMu.Unlock()
		if pendingLen == 0 {
			t.Fatalf("expected tbl.pendingIdxDeletes to retain failed batch")
		}

		// Clear transient DeleteKeys fault and run a normal FlushAndCheckpoint
		// (without calling internal drainPendingIdxDeletesUpToLocked): must
		// succeed, drain pendingIdxDeletes, purge MemColdIndex, and clear
		// LastColdIdxError().
		fIdx.failDeleteKeys.Store(false)
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("recovery FlushAndCheckpoint after clearing failDeleteKeys: %v", err)
		}
		if err := tbl.LastColdIdxError(); err != nil {
			t.Fatalf("LastColdIdxError still set after recovery FlushAndCheckpoint: %v", err)
		}
		if err := env.sh.BackgroundError(); err != nil {
			t.Fatalf("Shard.BackgroundError still set after recovery FlushAndCheckpoint: %v", err)
		}
		tbl.coldGateMu.Lock()
		remaining := len(tbl.pendingIdxDeletes)
		tbl.coldGateMu.Unlock()
		if remaining != 0 || tbl.hasPendingIdxDeletes.Load() {
			t.Fatalf("pendingIdxDeletes not drained after recovery checkpoint: remaining=%d hasPending=%v",
				remaining, tbl.hasPendingIdxDeletes.Load())
		}
		// Verify the underlying MemColdIndex actually purged the records for spilledHash.
		fIdx.mu.Lock()
		_, stillPresent := fIdx.items[spilledHash]
		fIdx.mu.Unlock()
		if stillPresent {
			t.Fatalf("expected MemColdIndex records for %x to be deleted after recovery checkpoint", spilledHash)
		}
	})
}

// ============================================================================
// 3. TestSim_RefillArenaFullConcurrentCancelAndMutate
// ============================================================================

func TestSim_RefillArenaFullConcurrentCancelAndMutate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(7301))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	rawCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = rawCold.Close() }()
	cold := &simHookColdStore{ODirectFIFOWheelStore: rawCold}

	coldIdx := NewMemColdIndex()
	defer func() { _ = coldIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	// Tight 12 KiB arena = exactly 3 Class-0 (4 KiB) chunks.
	tbl, err := NewTable(TableOptions{
		VShard:                 1,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              coldIdx,
		MaxKHot:                1,
		MinKHot:                1,
		ArenaMaxBytes:          3 * int64(arenaClassSizes[0]),
		PoisonOnFree:           true,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptrP := perfTestPtr(9, 1, 1, 1, 1)
	ptrQ1 := perfTestPtr(9, 1, 1, 1, 2)
	ptrQ2 := perfTestPtr(9, 1, 1, 1, 3)
	now := clk.NowMS()
	gidP := makeGroupIDWithTS(now, 1)
	gidQ := makeGroupIDWithTS(now, 2)

	// Enqueue 10 items on ptrP (item-0 stays hot, items 1..9 spill to ColdFIFO).
	const initialN = 10
	itemHashes := make([]queue.ItemKey, initialN)
	for i := range initialN {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrP,
			GroupID: gidP,
			ItemID:  []byte(fmt.Sprintf("ra-%02d", i)),
			AtMS:    now + int64((i+1)*10),
			Payload: []byte(fmt.Sprintf("pl-%02d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue ra-%02d: %v", i, err)
		}
		itemHashes[i] = resp.ItemIDHash
	}
	if tbl.Stats().ColdItemCount != initialN-1 {
		t.Fatalf("expected %d cold items, got %d", initialN-1, tbl.Stats().ColdItemCount)
	}

	// Drain hot item-0 so ptrP HeadWindow is empty and arena has 0 allocated chunks.
	clk.Advance(time.Second)
	c0, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrP, MaxItems: 1})
	if err != nil || len(c0.Items) != 1 || string(c0.Items[0].ItemID) != "ra-00" {
		t.Fatalf("Claim ra-00: items=%+v err=%v", c0.Items, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c0.Items[0].ItemIDHash, LeaseToken: c0.Items[0].LeaseToken}); err != nil {
		t.Fatalf("Ack ra-00: %v", err)
	}

	// Fill 2 of 3 arena chunks with blockers on ptrQ1 and ptrQ2 so only 1 chunk
	// (4 KiB) remains when refillPointerFromCold tries to insert 5 popped items.
	q1Resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrQ1,
		GroupID: gidQ,
		ItemID:  []byte("blocker-1"),
		AtMS:    now + 2000,
		Payload: []byte("blk1"),
	})
	if err != nil {
		t.Fatalf("Enqueue blocker-1: %v", err)
	}
	q2Resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrQ2,
		GroupID: gidQ,
		ItemID:  []byte("blocker-2"),
		AtMS:    now + 2000,
		Payload: []byte("blk2"),
	})
	if err != nil {
		t.Fatalf("Enqueue blocker-2: %v", err)
	}

	// Record ra-03's original MutLSN before the concurrent mutate during re-append.
	origEnt3, origFound3, err := coldIdx.GetItem(itemHashes[3], tbl.currentSpillEpoch.Load(), nil)
	if err != nil || !origFound3 {
		t.Fatalf("initial coldIdx.GetItem(ra-03): found=%v err=%v", origFound3, err)
	}
	mutatedAtMS3 := now + 1500 // stays within L0ImmediateHorizonMS (> ra-01 AtMS) so it spills cleanly

	// Hook the arena-full LanePriority re-append inside refillPointerFromCold:
	// while refillPointerFromCold owns coldGateMu right after AppendFIFO wrote
	// [ra-02..ra-05] to LanePriority and BEFORE PutBatch / inTransitCold cleanup,
	// run a synchronized goroutine that:
	//   1. Cancels blocker-1 (freeing 1 arena chunk so MutateItemByID doesn't hit spillForArenaHeadroom),
	//   2. Cancels ra-02 (in-transit item just re-appended to LanePriority),
	//   3. Mutates ra-03 to mutatedAtMS3 (moves ra-03 out of inTransitCold with higher MutLSN).
	var reappendHookFired atomic.Bool
	var hookErrMu sync.Mutex
	var hookErr error
	cold.mu.Lock()
	cold.onAfterAppendFIFO = func(_ int, lane coldqueue.LaneID, items []coldqueue.ColdItem) {
		if lane != coldqueue.LanePriority {
			return
		}
		if !reappendHookFired.CompareAndSwap(false, true) {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptrQ1,
				ItemIDHash: q1Resp.ItemIDHash,
				GroupID:    gidQ,
			}); err != nil {
				hookErrMu.Lock()
				hookErr = fmt.Errorf("cancel blocker-1: %w", err)
				hookErrMu.Unlock()
				return
			}
			if err := tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    ptrP,
				ItemIDHash: itemHashes[2],
				GroupID:    gidP,
			}); err != nil {
				hookErrMu.Lock()
				hookErr = fmt.Errorf("cancel ra-02: %w", err)
				hookErrMu.Unlock()
				return
			}
			if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash:   itemHashes[3],
				HasAtMS:      true,
				NewAtMS:      mutatedAtMS3,
				UnleasedOnly: true,
			}); err != nil {
				hookErrMu.Lock()
				hookErr = fmt.Errorf("mutate ra-03: %w", err)
				hookErrMu.Unlock()
				return
			}
		}()
		<-done
	}
	cold.mu.Unlock()

	if err := tbl.refillPointerFromCold(ctx, ptrP, 5, 5); err != nil {
		t.Fatalf("refillPointerFromCold: %v", err)
	}
	cold.mu.Lock()
	cold.onAfterAppendFIFO = nil
	cold.mu.Unlock()

	if !reappendHookFired.Load() {
		t.Fatalf("expected arena-full LanePriority re-append hook to fire")
	}
	hookErrMu.Lock()
	hErr := hookErr
	hookErrMu.Unlock()
	if hErr != nil {
		t.Fatalf("concurrent hook error: %v", hErr)
	}

	// Immediately after refillPointerFromCold returns (BEFORE SpillAndCheckpoint),
	// ColdIndex MUST NOT contain stale re-append entries for canceled ra-02 or
	// concurrently mutated ra-03!
	preMaxEpoch, preAborted := tbl.coldIdxReadState()
	if ent2, found2, err := coldIdx.GetItem(itemHashes[2], preMaxEpoch, preAborted); err != nil || found2 {
		t.Fatalf("immediate post-refill ColdIndex.GetItem(ra-02): found=%v ent=%+v err=%v, want found=false", found2, ent2, err)
	}
	if ent3, found3, err := coldIdx.GetItem(itemHashes[3], preMaxEpoch, preAborted); err != nil || found3 {
		t.Fatalf("immediate post-refill ColdIndex.GetItem(ra-03): found=%v ent=%+v err=%v, want found=false", found3, ent3, err)
	}

	// Cancel blocker-2 and checkpoint/spill so mutated ra-03 spills into cold
	// and ColdIndex (ra-01 stays hot because MaxKHot=1 and ra-01.AtMS < mutatedAtMS3).
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptrQ2,
		ItemIDHash: q2Resp.ItemIDHash,
		GroupID:    gidQ,
	}); err != nil {
		t.Fatalf("cancel blocker-2: %v", err)
	}
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint after concurrent mutate: wrote=%v err=%v", wrote, err)
	}

	// Verify mutated ra-03 remained visible in ColdIndex with UPDATED AtMS and
	// MutLSN (NOT overwritten by the stale re-append copy!), and ra-02 is gone.
	maxEpoch, aborted := tbl.coldIdxReadState()
	idxEnt3, found3, err := coldIdx.GetItem(itemHashes[3], maxEpoch, aborted)
	if err != nil || !found3 {
		t.Fatalf("ColdIndex.GetItem(ra-03) after re-append+spill: found=%v err=%v", found3, err)
	}
	if idxEnt3.AtMS != mutatedAtMS3 || idxEnt3.MutLSN <= origEnt3.MutLSN {
		t.Fatalf("ColdIndex entry for ra-03 overwritten with stale copy: got AtMS=%d MutLSN=%d, want AtMS=%d MutLSN>%d",
			idxEnt3.AtMS, idxEnt3.MutLSN, mutatedAtMS3, origEnt3.MutLSN)
	}
	got3, err := tbl.GetItem(ctx, itemHashes[3])
	if err != nil {
		t.Fatalf("tbl.GetItem(ra-03): %v", err)
	}
	if got3.AtMS != mutatedAtMS3 || string(got3.Payload) != "pl-03" {
		t.Fatalf("tbl.GetItem(ra-03) mismatch: AtMS=%d Payload=%q (want AtMS=%d Payload=pl-03)",
			got3.AtMS, got3.Payload, mutatedAtMS3)
	}
	if _, err := tbl.GetItem(ctx, itemHashes[2]); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("canceled ra-02 still visible via GetItem: err=%v, want ErrNotFound", err)
	}

	// concurrent goroutines with deterministic buggify running
	// ClaimBatch/refill, CancelItem, and MutateItemByID under tight arena.
	cleanupBuggify := sim.EnableBuggify(7302)
	defer cleanupBuggify()

	mutatedAtMS5 := now + 1800
	mutate := queue.MutateItemByIDReq{
		ItemIDHash:   itemHashes[5],
		HasAtMS:      true,
		NewAtMS:      mutatedAtMS5,
		UnleasedOnly: true,
	}
	var cancelErr, mutateErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cancelErr = tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptrP,
			ItemIDHash: itemHashes[4],
			GroupID:    gidP,
		})
	}()
	go func() {
		defer wg.Done()
		mutateErr = tbl.MutateItemByID(ctx, mutate)
	}()
	refillErr := tbl.refillPointerFromCold(ctx, ptrP, 4, 4)
	wg.Wait()
	cleanupBuggify()
	if cancelErr != nil || refillErr != nil {
		t.Fatalf("cancel ra-04 returned %v, refill returned %v", cancelErr, refillErr)
	}
	// refill can reserve the last chunk before the mutation.  the rejected
	// request must leave the old time intact until a retry succeeds.
	if errors.Is(mutateErr, queue.ErrArenaFull) {
		got, err := tbl.GetItem(ctx, itemHashes[5])
		if err != nil || got.AtMS != now+60 {
			t.Fatalf("ra-05 after rejected mutation has AtMS=%d, err=%v", got.AtMS, err)
		}
		if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
			t.Fatalf("spill after refill returned %v", err)
		}
		mutateErr = tbl.MutateItemByID(ctx, mutate)
	}
	if mutateErr != nil {
		t.Fatalf("mutate ra-05 returned %v", mutateErr)
	}

	// Advance clock past all AtMS, drain ALL remaining items, and run MaintainCold.
	clk.Advance(10 * time.Second)
	claimed := make(map[string]queue.ClaimedItem)
	for iter := 0; iter < 500; iter++ {
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrP, MaxItems: 4, ClientID: "w-drain"})
		if err != nil {
			t.Fatalf("ClaimBatch drain: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			id := string(it.ItemID)
			if _, dup := claimed[id]; dup {
				t.Fatalf("item %s claimed more than once!", id)
			}
			claimed[id] = it
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease(%s): %v", id, err)
			}
		}
	}
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold final: %v", err)
	}

	// Exact item conservation: ra-00 acked earlier, ra-02 and ra-04 canceled;
	// ra-01, ra-03, ra-05..ra-09 MUST all be claimed exactly once, with ra-03
	// carrying its updated AtMS.
	canceledSet := map[int]bool{0: true, 2: true, 4: true}
	for i := range initialN {
		id := fmt.Sprintf("ra-%02d", i)
		it, got := claimed[id]
		if canceledSet[i] {
			if got {
				t.Fatalf("canceled/acked item %s was resurrected!", id)
			}
			continue
		}
		if !got {
			t.Fatalf("live item %s was lost!", id)
		}
		if i == 3 && it.AtMS != mutatedAtMS3 {
			t.Fatalf("ra-03 claimed with stale AtMS=%d, want %d", it.AtMS, mutatedAtMS3)
		}
		if i == 5 && it.AtMS != mutatedAtMS5 {
			t.Fatalf("ra-05 claimed with stale AtMS=%d, want %d", it.AtMS, mutatedAtMS5)
		}
	}

	st := tbl.Stats()
	if st.ColdItemCount != 0 || st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("non-zero Table stats at quiescence: %+v", st)
	}
	if cst := rawCold.Stats(); cst.LiveItems != 0 {
		t.Fatalf("expected cold.Stats().LiveItems == 0 at quiescence, got %d", cst.LiveItems)
	}
}

// ============================================================================
// 4. TestSim_StormPromotePartialAppendFIFOFailureNoResurrection
// ============================================================================

func TestSim_StormPromotePartialAppendFIFOFailureNoResurrection(t *testing.T) {
	runStormCase := func(t *testing.T, seed uint64, singlePointerPrioNorm bool) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		rawCold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
			StormThresholdBytes:   4 << 10, // low threshold so L1 wheel bucket triggers stormMode
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = rawCold.Close() }()
		cold := &simHookColdStore{ODirectFIFOWheelStore: rawCold}

		coldIdx := NewMemColdIndex()
		defer func() { _ = coldIdx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cold,
			ColdIndex:              coldIdx,
			MaxKHot:                2,
			MinKHot:                2,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptrA := perfTestPtr(10, 1, 1, 1, 1)
		ptrB := perfTestPtr(10, 1, 1, 1, 2)
		now := clk.NowMS()
		gidA := makeGroupIDWithTS(now, 1)
		gidB := makeGroupIDWithTS(now, 2)
		payload := bytes.Repeat([]byte("s"), 512)

		expected := make(map[string]struct{})
		var activePtrs []queue.PointerKey

		if singlePointerPrioNorm {
			activePtrs = []queue.PointerKey{ptrA}
			// Seed 3 immediate items on ptrA so 1 spills to ColdFIFO at AtMS = now + 2_000,
			// setting coldFloorMS = now + 2_000; then claim & ack the 2 hot items so
			// HeadWindow is empty (HotItemCount == 0) before storm PromoteDue.
			// Actually, to route wheel items around coldFloorMS, use coldFloorMS = now + 125_000:
			// spill 3 items with AtMS in [now+10, now+20, now+125_000]? No, AtMS > now+5s goes to L0.
			// Instead, seed 3 immediate items with AtMS = now+4000, now+4500, now+4900,
			// spill the tail (now+4900 -> coldFloorMS = now+4900), drain the 2 hot items,
			// then place wheel items with AtMS < now+4900? Wheel items require AtMS > now+60s at enqueue!
			// So enqueue 3 immediate items AFTER advancing clock to now+125s? Better:
			// Enqueue 12 far-future wheel items FIRST at now+125s and now+126s, advance clock to
			// now+124s? No, simpler: enqueue 3 immediate items at now+125_000 after advancing clock
			// isn't needed — just enqueue 12 wheel items at now+240_000 (L1) and 3 items at
			// now+242_000 after advancing clock to now+241_000! Wait: if clock is at now+241_000,
			// bucket now+240_000 is already due and waits for PromoteDue!
			// Let's do that cleanly:
			// 1. At t=now: enqueue 12 far-future items in L1 bucket (now+240_000):
			//    6 items at now+240_000+i*10 (will be < coldFloorMS -> LanePriority),
			//    6 items at now+245_000+i*10 (will be >= coldFloorMS -> LaneNormal).
			for i := range 6 {
				id := fmt.Sprintf("sp-prio-%02d", i)
				expected[id] = struct{}{}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrA,
					GroupID: gidA,
					ItemID:  []byte(id),
					AtMS:    now + 240_000 + int64(i)*10,
					Payload: payload,
				}); err != nil {
					t.Fatalf("Enqueue %s: %v", id, err)
				}
			}
			for i := range 6 {
				id := fmt.Sprintf("sp-norm-%02d", i)
				expected[id] = struct{}{}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrA,
					GroupID: gidA,
					ItemID:  []byte(id),
					AtMS:    now + 245_000 + int64(i)*10,
					Payload: payload,
				}); err != nil {
					t.Fatalf("Enqueue %s: %v", id, err)
				}
			}
			if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
				t.Fatalf("SpillAndCheckpoint wheel items: wrote=%v err=%v", wrote, err)
			}

			// 2. Advance clock to now+242_000 (between prio and norm items!) and seed
			//    3 immediate items at now+242_000, +242_100, +242_500 so +242_500 spills
			//    into ColdFIFO (setting coldFloorMS = now+242_500), then drain the 2 hot items.
			clk.Advance(242 * time.Second)
			for i, off := range []int64{0, 100, 500} {
				id := fmt.Sprintf("sp-seed-%d", i)
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrA,
					GroupID: gidA,
					ItemID:  []byte(id),
					AtMS:    now + 242_000 + off,
					Payload: []byte("seed"),
				}); err != nil {
					t.Fatalf("Enqueue %s: %v", id, err)
				}
				if i == 2 {
					expected[id] = struct{}{} // spilled to ColdFIFO, stays live
				}
			}
			clk.Advance(300 * time.Millisecond)
			for range 2 {
				c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1})
				if err != nil || len(c.Items) != 1 {
					t.Fatalf("Claim seed hot: items=%d err=%v", len(c.Items), err)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c.Items[0].ItemIDHash, LeaseToken: c.Items[0].LeaseToken}); err != nil {
					t.Fatalf("Ack seed hot: %v", err)
				}
			}
			clk.Advance(5 * time.Second) // past all wheel AtMS (now+245_050)
		} else {
			activePtrs = []queue.PointerKey{ptrA, ptrB}
			for i := range 12 {
				idA := fmt.Sprintf("mp-A-%02d", i)
				idB := fmt.Sprintf("mp-B-%02d", i)
				expected[idA] = struct{}{}
				expected[idB] = struct{}{}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrA,
					GroupID: gidA,
					ItemID:  []byte(idA),
					AtMS:    now + 120_000 + int64(i)*10,
					Payload: payload,
				}); err != nil {
					t.Fatalf("Enqueue %s: %v", idA, err)
				}
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrB,
					GroupID: gidB,
					ItemID:  []byte(idB),
					AtMS:    now + 120_000 + int64(i)*10,
					Payload: payload,
				}); err != nil {
					t.Fatalf("Enqueue %s: %v", idB, err)
				}
			}
			if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
				t.Fatalf("SpillAndCheckpoint wheel items: wrote=%v err=%v", wrote, err)
			}
			clk.Advance(3 * time.Minute)
		}

		if st := tbl.Stats(); st.HotItemCount != 0 {
			t.Fatalf("precondition failed: expected HotItemCount==0 before PromoteDue, got %d", st.HotItemCount)
		}

		// Arm deterministic fault: allow the 1st AppendFIFO call (ptrA or LanePriority)
		// to succeed, then fail the 2nd AppendFIFO call (ptrB or LaneNormal)!
		cold.appendCalls.Store(0)
		var sawFirstSuccess, sawSecondFail atomic.Bool
		cold.mu.Lock()
		cold.onBeforeAppendFIFO = func(call int, lane coldqueue.LaneID, _ []coldqueue.ColdItem) error {
			if call == 1 {
				sawFirstSuccess.Store(true)
				return nil
			}
			if call == 2 {
				if singlePointerPrioNorm && lane != coldqueue.LaneNormal {
					t.Errorf("expected 2nd AppendFIFO call to be LaneNormal, got lane=%d", lane)
				}
				sawSecondFail.Store(true)
				return errSimInjectedAppendFIFO
			}
			return nil
		}
		cold.mu.Unlock()

		_, promoteErr := tbl.PromoteDue(ctx, clk.NowMS())
		if !errors.Is(promoteErr, errSimInjectedAppendFIFO) {
			t.Fatalf("PromoteDue: got err=%v, want %v", promoteErr, errSimInjectedAppendFIFO)
		}
		if !sawFirstSuccess.Load() || !sawSecondFail.Load() {
			t.Fatalf("expected partial AppendFIFO failure (call1=%v call2=%v)", sawFirstSuccess.Load(), sawSecondFail.Load())
		}

		// CRITICAL INVARIANT: ZERO items entered HeadWindow before recovery,
		// and ZERO arena handles were leaked!
		if st := tbl.Stats(); st.HotItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("partial AppendFIFO failure leaked items into HeadWindow/Arena: hot=%d chunks=%d",
				st.HotItemCount, st.AllocatedHotChunks)
		}

		// Clear fault and retry PromoteDue.
		cold.mu.Lock()
		cold.onBeforeAppendFIFO = nil
		cold.mu.Unlock()
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("retry PromoteDue: %v", err)
		}

		// Drain 100% of items across active pointers: ZERO duplicates, ZERO losses.
		got := make(map[string]int, len(expected))
		for _, ptr := range activePtrs {
			for {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, ClientID: "w-storm"})
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				if len(resp.Items) == 0 {
					break
				}
				for _, it := range resp.Items {
					id := string(it.ItemID)
					got[id]++
					if got[id] > 1 {
						t.Fatalf("duplicate claim of item %s after storm retry!", id)
					}
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
						t.Fatalf("AckLease(%s): %v", id, err)
					}
				}
			}
		}

		if len(got) != len(expected) {
			t.Fatalf("drained %d items, want %d", len(got), len(expected))
		}
		for id := range expected {
			if got[id] != 1 {
				t.Fatalf("item %s claimed %d times, want 1", id, got[id])
			}
		}
		if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 || st.HotItemCount != 0 || st.InProgCount != 0 {
			t.Fatalf("non-zero post-drain stats: %+v", st)
		}
		if cst := rawCold.Stats(); cst.LiveItems != 0 {
			t.Fatalf("expected cold.Stats().LiveItems == 0, got %d", cst.LiveItems)
		}
	}

	t.Run("MultiPointer_SecondAppendFails", func(t *testing.T) {
		runStormCase(t, 7401, false)
	})
	t.Run("SinglePointer_PrioSucceedsNormalFails", func(t *testing.T) {
		runStormCase(t, 7402, true)
	})

	// Concrete repro (a): partial AppendFIFO failure -> workers Claim+Ack ALL
	// written ColdFIFO items (and checkpoint drains ColdIndex) BEFORE retrying
	// PromoteDue. Retry MUST NOT resurrect acked items or drift coldCount /
	// coldWheelCount / backlogSize!
	t.Run("PartialAppendFailure_ClaimAckBeforeRetry_NoResurrectionOrDrift", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 5, 1, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7403))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		rawCold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
			StormThresholdBytes:   4 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = rawCold.Close() }()
		cold := &simHookColdStore{ODirectFIFOWheelStore: rawCold}

		coldIdx := NewMemColdIndex()
		defer func() { _ = coldIdx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cold,
			ColdIndex:              coldIdx,
			MaxKHot:                2,
			MinKHot:                2,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptrA := perfTestPtr(10, 1, 1, 2, 1)
		ptrB := perfTestPtr(10, 1, 1, 2, 2)
		now := clk.NowMS()
		gidA := makeGroupIDWithTS(now, 1)
		gidB := makeGroupIDWithTS(now, 2)
		payload := bytes.Repeat([]byte("a"), 512)

		expected := make(map[string]struct{}, 24)
		for i := range 12 {
			idA := fmt.Sprintf("ack-A-%02d", i)
			idB := fmt.Sprintf("ack-B-%02d", i)
			expected[idA] = struct{}{}
			expected[idB] = struct{}{}
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrA,
				GroupID: gidA,
				ItemID:  []byte(idA),
				AtMS:    now + 120_000 + int64(i)*10,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", idA, err)
			}
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrB,
				GroupID: gidB,
				ItemID:  []byte(idB),
				AtMS:    now + 120_000 + int64(i)*10,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", idB, err)
			}
		}
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint initial: wrote=%v err=%v", wrote, err)
		}
		clk.Advance(3 * time.Minute)

		// Fail 2nd AppendFIFO call so ptrA's 10 excess items land in ColdFIFO while
		// ptrB fails and AdvanceWheel does NOT retire the wheel segment.
		cold.appendCalls.Store(0)
		var firstPtr coldqueue.PointerHash
		cold.mu.Lock()
		cold.onBeforeAppendFIFO = func(call int, _ coldqueue.LaneID, items []coldqueue.ColdItem) error {
			if call == 1 && len(items) > 0 {
				firstPtr = items[0].PointerHash
				return nil
			}
			if call == 2 {
				return errSimInjectedAppendFIFO
			}
			return nil
		}
		cold.mu.Unlock()

		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); !errors.Is(err, errSimInjectedAppendFIFO) {
			t.Fatalf("PromoteDue: got err=%v, want %v", err, errSimInjectedAppendFIFO)
		}
		cold.mu.Lock()
		cold.onBeforeAppendFIFO = nil
		cold.mu.Unlock()

		// Claim + Ack ALL 10 items already written to ColdFIFO on the first pointer,
		// then checkpoint so ColdIndex physically purges them (ZERO tracker, ZERO
		// tombstone, ZERO ColdIndex entries remain for those 10 items!).
		writtenPtr := ptrA
		if firstPtr == ptrB.PointerHash() {
			writtenPtr = ptrB
		}
		ackedFirstBatch := make(map[string]struct{}, 10)
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: writtenPtr, MaxItems: 16, ClientID: "w-early"})
			if err != nil {
				t.Fatalf("ClaimBatch early: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				ackedFirstBatch[string(it.ItemID)] = struct{}{}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease(%s): %v", it.ItemID, err)
				}
			}
		}
		if len(ackedFirstBatch) != 10 {
			t.Fatalf("expected 10 written ColdFIFO items claimed+acked before retry, got %d", len(ackedFirstBatch))
		}
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint after early ack: wrote=%v err=%v", wrote, err)
		}
		if wc, ok := pointerColdWheelCount(tbl, writtenPtr); !ok || wc != 2 {
			t.Fatalf("expected writtenPtr coldWheelCount==2 before retry, got ok=%v wc=%d", ok, wc)
		}

		// Retry PromoteDue: MUST NOT resurrect any of the 10 acked items or drift counters!
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("retry PromoteDue: %v", err)
		}

		ackedSecondBatch := make(map[string]struct{}, 14)
		for _, ptr := range []queue.PointerKey{ptrA, ptrB} {
			for {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, ClientID: "w-retry"})
				if err != nil {
					t.Fatalf("ClaimBatch retry: %v", err)
				}
				if len(resp.Items) == 0 {
					break
				}
				for _, it := range resp.Items {
					id := string(it.ItemID)
					if _, res := ackedFirstBatch[id]; res {
						t.Fatalf("already-acked item %s was resurrected by storm PromoteDue retry!", id)
					}
					if _, dup := ackedSecondBatch[id]; dup {
						t.Fatalf("duplicate claim of item %s after storm PromoteDue retry!", id)
					}
					ackedSecondBatch[id] = struct{}{}
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
						t.Fatalf("AckLease(%s): %v", id, err)
					}
				}
			}
		}
		if len(ackedFirstBatch)+len(ackedSecondBatch) != len(expected) {
			t.Fatalf("total claimed %d != %d (firstBatch=%d secondBatch=%d)",
				len(ackedFirstBatch)+len(ackedSecondBatch), len(expected), len(ackedFirstBatch), len(ackedSecondBatch))
		}
		for id := range expected {
			_, in1 := ackedFirstBatch[id]
			_, in2 := ackedSecondBatch[id]
			if !in1 && !in2 {
				t.Fatalf("expected item %s was lost!", id)
			}
		}
		for _, ptr := range []queue.PointerKey{ptrA, ptrB} {
			if wc, ok := pointerColdWheelCount(tbl, ptr); ok && wc != 0 {
				t.Fatalf("expected coldWheelCount==0, got %d", wc)
			}
		}
		if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 || st.HotItemCount != 0 || st.InProgCount != 0 {
			t.Fatalf("counter drift after storm retry drain: %+v", st)
		}
		if cst := rawCold.Stats(); cst.LiveItems != 0 {
			t.Fatalf("expected cold.Stats().LiveItems == 0, got %d", cst.LiveItems)
		}
	})

	// Concrete repro (b): PutBatch fails AFTER AppendFIFO wrote storm excess items
	// to ColdFIFO. Retry PromoteDue MUST NOT re-append those items to ColdFIFO
	// (ZERO ColdFIFO duplicates, ZERO counter drift).
	t.Run("PutBatchFailureAfterAppendFIFO_RetryNoColdFIFODup", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 5, 2, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7404))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		rawCold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
			StormThresholdBytes:   4 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = rawCold.Close() }()
		cold := &simHookColdStore{ODirectFIFOWheelStore: rawCold}

		fIdx := newFaultColdIndex()
		defer func() { _ = fIdx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cold,
			ColdIndex:              fIdx,
			MaxKHot:                2,
			MinKHot:                2,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfTestPtr(10, 1, 1, 3, 1)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)
		payload := bytes.Repeat([]byte("p"), 512)

		expected := make(map[string]struct{}, 12)
		for i := range 12 {
			id := fmt.Sprintf("pb-%02d", i)
			expected[id] = struct{}{}
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(id),
				AtMS:    now + 120_000 + int64(i)*10,
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", id, err)
			}
		}
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint initial: wrote=%v err=%v", wrote, err)
		}
		clk.Advance(3 * time.Minute)

		// Fail ColdIndex.PutBatch right after AppendFIFO writes the 10 storm items.
		fIdx.failPutBatch.Store(true)
		cold.appendCalls.Store(0)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); !errors.Is(err, errSimInjectedColdIdx) {
			t.Fatalf("PromoteDue with failPutBatch: got err=%v, want %v", err, errSimInjectedColdIdx)
		}
		if cold.appendCalls.Load() != 1 {
			t.Fatalf("expected 1 AppendFIFO call before PutBatch failure, got %d", cold.appendCalls.Load())
		}
		if st := tbl.Stats(); st.HotItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("PutBatch failure leaked hot items: hot=%d chunks=%d", st.HotItemCount, st.AllocatedHotChunks)
		}
		if wc, ok := pointerColdWheelCount(tbl, ptr); !ok || wc != 2 {
			t.Fatalf("expected coldWheelCount==2 after PutBatch failure, got ok=%v wc=%d", ok, wc)
		}

		// Clear PutBatch fault and retry PromoteDue: MUST NOT duplicate items in ColdFIFO!
		fIdx.failPutBatch.Store(false)
		cold.appendCalls.Store(0)
		if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
			t.Fatalf("retry PromoteDue: %v", err)
		}
		if cold.appendCalls.Load() != 0 {
			t.Fatalf("retry PromoteDue re-appended to ColdFIFO (%d calls), expected 0!", cold.appendCalls.Load())
		}

		got := make(map[string]int, len(expected))
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, ClientID: "w-pb"})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				id := string(it.ItemID)
				got[id]++
				if got[id] > 1 {
					t.Fatalf("duplicate item %s in ColdFIFO after PutBatch failure retry!", id)
				}
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease(%s): %v", id, err)
				}
			}
		}
		if len(got) != len(expected) {
			t.Fatalf("claimed %d items, want %d", len(got), len(expected))
		}
		if wc, ok := pointerColdWheelCount(tbl, ptr); ok && wc != 0 {
			t.Fatalf("expected coldWheelCount==0, got %d", wc)
		}
		if st := tbl.Stats(); st.BacklogSize != 0 || st.ColdItemCount != 0 || st.HotItemCount != 0 || st.InProgCount != 0 {
			t.Fatalf("counter drift after PutBatch retry drain: %+v", st)
		}
		if cst := rawCold.Stats(); cst.LiveItems != 0 {
			t.Fatalf("expected cold.Stats().LiveItems == 0, got %d", cst.LiveItems)
		}
	})
}

// ============================================================================
// 4b. TestSim_DedupColdIndexDeleteKeysDistinctGroups
// ============================================================================

func TestSim_DedupColdIndexDeleteKeysDistinctGroups(t *testing.T) {
	ctx := context.Background()

	t.Run("Unit_PreservesDistinctGroupIDs", func(t *testing.T) {
		id := queue.HashItemID([]byte("reused-item-id"))
		g1 := makeGroupIDWithTS(1000, 1)
		g2 := makeGroupIDWithTS(2000, 2)
		in := []ColdIndexDeleteKey{
			{ItemIDHash: id, GroupID: g1, MaxMutLSN: 5},
			{ItemIDHash: id, GroupID: g2, MaxMutLSN: 10},
			{ItemIDHash: id, GroupID: g1, MaxMutLSN: 8},
		}
		out := dedupColdIndexDeleteKeys(in)
		if len(out) != 2 {
			t.Fatalf("dedupColdIndexDeleteKeys len=%d, want 2: %+v", len(out), out)
		}
		byG := map[[16]byte]uint64{}
		for _, k := range out {
			byG[k.GroupID] = k.MaxMutLSN
		}
		if byG[g1] != 8 || byG[g2] != 10 {
			t.Fatalf("unexpected dedup result: g1=%d (want 8) g2=%d (want 10)", byG[g1], byG[g2])
		}
	})

	t.Run("EndToEnd_PebbleColdIndex_NoZombieGroupEntry", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(7601))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/sim-dedup-group-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		defer func() { _ = coldIdx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       log,
			Clock:     clk,
			Cold:      cold,
			ColdIndex: coldIdx,
			MaxKHot:   1,
			MinKHot:   1,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		ptr := perfTestPtr(11, 1, 1, 1, 1)
		now := clk.NowMS()
		g1 := makeGroupIDWithTS(now, 1)
		g2 := makeGroupIDWithTS(now, 2)
		sharedID := []byte("shared-reused-id")

		// 1. Enqueue filler (stays hot) + sharedID in G1 (spills to ColdFIFO).
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: g1,
			ItemID:  []byte("filler-hot"),
			AtMS:    now + 10,
			Payload: []byte("fill"),
		}); err != nil {
			t.Fatalf("Enqueue filler: %v", err)
		}
		enq1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: g1,
			ItemID:  sharedID,
			AtMS:    now + 20,
			Payload: []byte("v1"),
		})
		if err != nil {
			t.Fatalf("Enqueue sharedID in G1: %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 {
			t.Fatalf("expected 1 cold item after G1 enqueue, got %d", tbl.Stats().ColdItemCount)
		}

		// 2. Delete sharedID WITHOUT idempotency TTL, then re-enqueue the same
		//    ItemID under G2 so both dead G1 and live G2 reside in ColdFIFO.
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:       enq1.ItemIDHash,
			Delete:           true,
			IdempotencyTTLMS: 0,
			UnleasedOnly:     true,
		}); err != nil {
			t.Fatalf("MutateItemByID delete G1: %v", err)
		}
		enq2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: g2,
			ItemID:  sharedID,
			AtMS:    now + 30,
			Payload: []byte("v2"),
		})
		if err != nil {
			t.Fatalf("Re-enqueue sharedID in G2: %v", err)
		}
		if enq2.ItemIDHash != enq1.ItemIDHash {
			t.Fatalf("expected identical ItemIDHash, got %x vs %x", enq2.ItemIDHash, enq1.ItemIDHash)
		}

		// Confirm G2 currently has 1 live ColdIndex entry before claim/pop.
		maxEpoch, aborted := tbl.coldIdxReadState()
		g2Before, err := coldIdx.ItemsByGroup(g2, maxEpoch, aborted)
		if err != nil || len(g2Before) != 1 {
			t.Fatalf("expected 1 ColdIndex entry in G2 before drain, got len=%d err=%v", len(g2Before), err)
		}

		// 3. Drain filler-hot, then Claim+Ack sharedID from G2: PopFIFO skips dead
		//    G1 copy AND pops live G2 copy in one batch, passing both {G1, id} and
		//    {G2, id} to dedupColdIndexDeleteKeys -> MarkDeleted -> DeleteKeys.
		clk.Advance(time.Second)
		cFill, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(cFill.Items) != 1 {
			t.Fatalf("Claim filler: items=%d err=%v", len(cFill.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cFill.Items[0].ItemIDHash, LeaseToken: cFill.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack filler: %v", err)
		}
		c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(c2.Items) != 1 || c2.Items[0].GroupID != g2 {
			t.Fatalf("Claim G2 sharedID: items=%+v err=%v", c2.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack G2 sharedID: %v", err)
		}

		// 4. Checkpoint so DeleteKeys runs and flushes PebbleColdIndex.
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint final: wrote=%v err=%v", wrote, err)
		}

		// 5. Assert ZERO zombie 'g' entries in BOTH ItemsByGroup(G1) and ItemsByGroup(G2)!
		maxEpoch, aborted = tbl.coldIdxReadState()
		g1After, err := coldIdx.ItemsByGroup(g1, maxEpoch, aborted)
		if err != nil || len(g1After) != 0 {
			t.Fatalf("zombie 'g' entry left in ItemsByGroup(G1): len=%d ents=%+v err=%v", len(g1After), g1After, err)
		}
		g2After, err := coldIdx.ItemsByGroup(g2, maxEpoch, aborted)
		if err != nil || len(g2After) != 0 {
			t.Fatalf("zombie 'g' entry left in ItemsByGroup(G2): len=%d ents=%+v err=%v", len(g2After), g2After, err)
		}
		if ent, found, err := coldIdx.GetItem(enq1.ItemIDHash, maxEpoch, aborted); err != nil || found {
			t.Fatalf("expected GetItem==false after drain+checkpoint, got found=%v ent=%+v err=%v", found, ent, err)
		}
	})
}

// ============================================================================
// 5. TestSim_ClusterSnapshotPinAndWipeAdvanceCommitSafety
// ============================================================================

func TestSim_ClusterSnapshotPinAndWipeAdvanceCommitSafety(t *testing.T) {
	ctx := context.Background()

	openClusterShard := func(t *testing.T, seed uint64, idxDir string) (*Shard, *simHookColdStore, *PebbleColdIndex, *sim.SimClock) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(seed*17 + 1))
		coldFS := sim.NewSimFS(sim.NewRand(seed*31 + 3))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		rawCold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			_ = w.Close()
			t.Fatalf("coldqueue.Open: %v", err)
		}
		hookCold := &simHookColdStore{ODirectFIFOWheelStore: rawCold}

		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           idxDir,
			FS:            vfs.NewMem(),
			MemTableBytes: 2 << 20,
		})
		if err != nil {
			_ = rawCold.Close()
			_ = w.Close()
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     15,
			VShard:      15,
			WAL:         w,
			Cold:        hookCold,
			ColdIndex:   coldIdx,
			Clock:       clk,
			MaxKHot:     2,
			MinKHot:     1,
			AutoPersist: true,
		})
		if err != nil {
			_ = coldIdx.Close()
			_ = rawCold.Close()
			_ = w.Close()
			t.Fatalf("OpenShard: %v", err)
		}
		t.Cleanup(func() {
			_ = sh.Close()
			_ = coldIdx.Close()
			_ = rawCold.Close()
			_ = w.Close()
		})
		return sh, hookCold, coldIdx, clk
	}

	// (a) Concurrent live maybeSpillPointer spills during Shard.PinSnapshotWithHandle
	// MUST serialize via Table.coldGateMu so PinSnapshotWithHandle never flushes an
	// unserialized post-checkpoint staging slab or hits ErrSnapshotTooNew.
	t.Run("PinSnapshotSerializesWithLiveMaybeSpillPointer", func(t *testing.T) {
		sh, hookCold, _, clk := openClusterShard(t, 7501, "/sim-snap-pin-idx")
		tbl := sh.Table()
		ptr := makePtr(1, 0, 7501)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		for i := range 10 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("pin-init-%02d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("init"),
			}); err != nil {
				t.Fatalf("Enqueue init %d: %v", i, err)
			}
		}
		ckptLSN, err := sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptLSN == 0 {
			t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", ckptLSN, err)
		}

		// Deterministic interleaving: right inside cold.PinSnapshotWithHandle
		// (AFTER Shard.PinSnapshotWithHandle validated MaxPersistedLSN <= ckptLSN
		// and BEFORE cold.PinSnapshotWithHandle flushes staging slabs), spawn a
		// goroutine that enqueues 5 new items (LSN > ckptLSN) and invokes
		// maybeSpillPointer.  Because Shard.PinSnapshotWithHandle locks
		// tbl.coldGateMu, maybeSpillPointer MUST NOT sneak a staging slab into
		// cold and raise MaxPersistedLSN past ckptLSN.
		var hookFired atomic.Bool
		var enqErrMu sync.Mutex
		var enqErr error
		hookCold.mu.Lock()
		hookCold.onBeforePinSnapshot = func(_ uint64) {
			if !hookFired.CompareAndSwap(false, true) {
				return
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := range 5 {
					if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						GroupID: gid,
						ItemID:  []byte(fmt.Sprintf("pin-race-%02d", i)),
						AtMS:    now + 500 + int64(i)*10,
						Payload: []byte("race"),
					}); err != nil {
						enqErrMu.Lock()
						enqErr = err
						enqErrMu.Unlock()
						return
					}
					tbl.maybeSpillPointer(ptr)
				}
			}()
			<-done
		}
		hookCold.mu.Unlock()

		_, actualLSN, files, unpin, err := sh.PinSnapshotWithHandle(ckptLSN)
		hookCold.mu.Lock()
		hookCold.onBeforePinSnapshot = nil
		hookCold.mu.Unlock()
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle(%d) failed under concurrent maybeSpillPointer: %v", ckptLSN, err)
		}
		defer unpin()
		if !hookFired.Load() {
			t.Fatalf("expected onBeforePinSnapshot hook to fire")
		}
		enqErrMu.Lock()
		rErr := enqErr
		enqErrMu.Unlock()
		if rErr != nil {
			t.Fatalf("concurrent Enqueue during PinSnapshotWithHandle failed: %v", rErr)
		}
		if actualLSN != ckptLSN || len(files) == 0 {
			t.Fatalf("unexpected pin result: actualLSN=%d (want %d) files=%d", actualLSN, ckptLSN, len(files))
		}
		if coldMax := hookCold.MaxPersistedLSN(); coldMax > ckptLSN {
			t.Fatalf("unserialized staging slab raised cold.MaxPersistedLSN=%d > ckptLSN=%d", coldMax, ckptLSN)
		}

		// A second PinSnapshotWithHandle(ckptLSN) MUST still succeed cleanly
		// (zero ErrSnapshotTooNew).
		_, actualLSN2, _, unpin2, err := sh.PinSnapshotWithHandle(ckptLSN)
		if err != nil {
			t.Fatalf("second PinSnapshotWithHandle(%d) hit error: %v", ckptLSN, err)
		}
		unpin2()
		if actualLSN2 != ckptLSN {
			t.Fatalf("second PinSnapshotWithHandle actualLSN=%d, want %d", actualLSN2, ckptLSN)
		}

		// Concurrent loop: repeatedly race maybeSpillPointer (on items <= ckptLSN)
		// against PinSnapshotWithHandle across 20 rounds.
		ckptLSN2, err := sh.FlushAndCheckpoint(ctx)
		if err != nil || ckptLSN2 <= ckptLSN {
			t.Fatalf("second FlushAndCheckpoint: lsn=%d err=%v", ckptLSN2, err)
		}
		stopCh := make(chan struct{})
		var spillWG sync.WaitGroup
		spillWG.Add(1)
		go func() {
			defer spillWG.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
					tbl.maybeSpillPointer(ptr)
				}
			}
		}()
		for i := range 20 {
			_, gotLSN, _, u, pErr := sh.PinSnapshotWithHandle(ckptLSN2)
			if pErr != nil {
				close(stopCh)
				spillWG.Wait()
				t.Fatalf("concurrent PinSnapshotWithHandle iter %d: %v", i, pErr)
			}
			u()
			if gotLSN != ckptLSN2 {
				close(stopCh)
				spillWG.Wait()
				t.Fatalf("concurrent PinSnapshotWithHandle iter %d: gotLSN=%d want %d", i, gotLSN, ckptLSN2)
			}
		}
		close(stopCh)
		spillWG.Wait()
	})

	// (b) WipeForInstall + delayed Raft heartbeat AdvanceCommit(100) MUST NOT
	// clobber committedLSN back to 100 while needsCatchup/installing is set.
	t.Run("WipeForInstall_AdvanceCommitDoesNotClobberCommittedLSN", func(t *testing.T) {
		sh, _, _, clk := openClusterShard(t, 7502, "/sim-wipe-adv-idx")
		tbl := sh.Table()
		ptr := makePtr(2, 0, 7502)
		now := clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		for i := range 5 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("wipe-%d", i)),
				AtMS:    now + int64((i+1)*10),
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if sh.CommittedLSN() < 5 {
			t.Fatalf("expected CommittedLSN >= 5 before wipe, got %d", sh.CommittedLSN())
		}

		// Race delayed Raft heartbeats calling AdvanceCommit(100..) concurrently
		// with WipeForInstall and right after WipeForInstall.
		stopCh := make(chan struct{})
		var advWG sync.WaitGroup
		advWG.Add(1)
		go func() {
			defer advWG.Done()
			for i := uint64(0); ; i++ {
				select {
				case <-stopCh:
					return
				default:
					sh.AdvanceCommit(100 + (i % 50))
				}
			}
		}()

		if err := sh.WipeForInstall(); err != nil {
			close(stopCh)
			advWG.Wait()
			t.Fatalf("WipeForInstall: %v", err)
		}

		// Explicitly invoke delayed heartbeat AdvanceCommit(100) while both
		// needsCatchup and installing are true.
		sh.AdvanceCommit(100)
		close(stopCh)
		advWG.Wait()

		if !sh.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup() == true after WipeForInstall")
		}
		if got := sh.CommittedLSN(); got != 0 {
			t.Fatalf("AdvanceCommit clobbered CommittedLSN during install: got %d, want 0", got)
		}
		if got := sh.Table().Stats().AppliedLSN; got != 0 {
			t.Fatalf("AdvanceCommit advanced Table.AppliedLSN during install: got %d, want 0", got)
		}

		// Even after AbortSnapshotInstall clears installing (while NeedsCatchup
		// remains latched), delayed AdvanceCommit MUST STILL be ignored.
		if err := sh.AbortSnapshotInstall(); err != nil {
			t.Fatalf("AbortSnapshotInstall: %v", err)
		}
		sh.AdvanceCommit(200)
		if got := sh.CommittedLSN(); got != 0 {
			t.Fatalf("AdvanceCommit clobbered CommittedLSN while NeedsCatchup latched: got %d, want 0", got)
		}
	})
}

type countingColdIndex struct {
	ColdIndex
	itemsByGroupCalls atomic.Int64
	onItemsByGroup    func()
}

var _ ColdIndex = (*countingColdIndex)(nil)

func (c *countingColdIndex) ItemsByGroup(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([]ColdIndexEntry, error) {
	c.itemsByGroupCalls.Add(1)
	if c.onItemsByGroup != nil {
		c.onItemsByGroup()
	}
	return c.ColdIndex.ItemsByGroup(groupID, maxValidEpoch, aborted)
}

func (c *countingColdIndex) ScrubStep(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry) bool,
) (ColdIndexScrubStats, error) {
	return c.ColdIndex.ScrubStep(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

func (c *countingColdIndex) ScrubStepWithPtrMeta(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
) (ColdIndexScrubStats, error) {
	return c.ColdIndex.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

// TestSim_CancelGroupOffCmuZeroPebbleIOUnderCommitLock proves that
// applyCancelGroupLocked performs ZERO ColdIndex.ItemsByGroup Pebble scans
// under Table.cmu (QueueCommit), deferring cold dirty-marking to
// pendingColdOps (coldOpMarkGroupDirty) drained under coldGateMu once
// persistedCommitLSN advances, while GetItem/ItemsByGroup immediately mask
// canceled cold items via GroupTombstone and MaintainCold reclaims 100% of
// canceled cold blocks across all affected pointers.
func TestSim_CancelGroupOffCmuZeroPebbleIOUnderCommitLock(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(7601))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4096,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	idxFS := vfs.NewMem()
	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/sim-cancel-group-off-cmu-idx",
		FS:            idxFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = pebbleIdx.Close() }()

	countingIdx := &countingColdIndex{ColdIndex: pebbleIdx}

	const vshard coldqueue.VShardID = 1
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:                 vshard,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              countingIdx,
		MaxKHot:                2,
		MinKHot:                2,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	var cmuHeldDuringScan atomic.Bool
	countingIdx.onItemsByGroup = func() {
		// QueueColdGate (17) < QueueCommit (18) and QueueColdIndex (27) is not
		// yet locked here, so TryLock cleanly proves t.cmu is NOT held.
		if !tbl.cmu.TryLock() {
			cmuHeldDuringScan.Store(true)
			return
		}
		tbl.cmu.Unlock()
	}

	ptr1 := perfTestPtr(7, 1, 1, 10, 1)
	ptr2 := perfTestPtr(7, 1, 1, 10, 2)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 42)

	// Enqueue 6 items per pointer for the same group G with MaxKHot=2 so 4
	// items per pointer (8 total across 2 pointers) spill to ColdFIFO.
	const perPtr = 6
	var allHashes []queue.ItemKey
	for pi, ptr := range []queue.PointerKey{ptr1, ptr2} {
		for i := range perPtr {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("cg-p%d-%02d", pi+1, i)),
				AtMS:    now + 100 + int64(i)*10,
				Payload: []byte(fmt.Sprintf("payload-p%d-%02d", pi+1, i)),
			})
			if err != nil {
				t.Fatalf("Enqueue ptr%d item %d: %v", pi+1, i, err)
			}
			allHashes = append(allHashes, resp.ItemIDHash)
		}
	}

	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	if st := tbl.Stats(); st.ColdItemCount != 8 {
		t.Fatalf("expected ColdItemCount=8 across 2 pointers after spill+checkpoint, got %d", st.ColdItemCount)
	}
	if cs := cold.Stats(); cs.LiveItems != 8 {
		t.Fatalf("expected cold LiveItems=8 after spill+checkpoint, got %d", cs.LiveItems)
	}

	// Disable AutoCommit/AutoPersist so CancelGroup applies via AdvanceCommit
	// without advancing persistedCommitLSN yet (pendingColdOps stays queued).
	log.AutoCommit = false
	log.AutoPersist = false
	countingIdx.itemsByGroupCalls.Store(0)

	if err := tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}
	cancelLSN := log.LastLSN()
	tbl.AdvanceCommit(cancelLSN)

	if st := tbl.Stats(); st.AppliedLSN != cancelLSN {
		t.Fatalf("expected AppliedLSN=%d after AdvanceCommit, got %d", cancelLSN, st.AppliedLSN)
	}
	if got := countingIdx.itemsByGroupCalls.Load(); got != 0 {
		t.Fatalf("expected 0 ColdIndex.ItemsByGroup calls during CancelGroup Apply under t.cmu, got %d", got)
	}
	if !tbl.hasPendingColdOps.Load() {
		t.Fatalf("expected coldOpMarkGroupDirty to remain queued in pendingColdOps before SetPersistedCommitLSN")
	}

	// Reads must immediately hide all items (both hot and cold) via GroupTombstone.
	for i, h := range allHashes {
		if _, err := tbl.GetItem(ctx, h); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("GetItem(item %d) after CancelGroup = %v, want ErrNotFound", i, err)
		}
	}
	groupResp, err := tbl.ItemsByGroup(ctx, gid)
	if err != nil {
		t.Fatalf("ItemsByGroup after CancelGroup: %v", err)
	}
	if len(groupResp.Items) != 0 {
		t.Fatalf("expected 0 live items from ItemsByGroup after CancelGroup, got %d", len(groupResp.Items))
	}

	// Advance persistedCommitLSN so coldOpMarkGroupDirty drains off t.cmu under coldGateMu.
	callsBeforePersist := countingIdx.itemsByGroupCalls.Load()
	tbl.SetPersistedCommitLSN(cancelLSN)

	if got := countingIdx.itemsByGroupCalls.Load(); got != callsBeforePersist+1 {
		t.Fatalf("expected coldOpMarkGroupDirty to invoke ColdIndex.ItemsByGroup once on persist: before=%d after=%d", callsBeforePersist, got)
	}
	if cmuHeldDuringScan.Load() {
		t.Fatalf("ColdIndex.ItemsByGroup ran while Table.cmu (QueueCommit) was held")
	}
	if tbl.hasPendingColdOps.Load() {
		t.Fatalf("expected pendingColdOps to be fully drained after SetPersistedCommitLSN")
	}

	isColdDirty := func(ptr queue.PointerKey) bool {
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		_, ok := st.coldDirtyPtrs[ptr.PointerHash()]
		st.mu.Unlock()
		return ok
	}
	if !isColdDirty(ptr1) || !isColdDirty(ptr2) {
		t.Fatalf("expected both pointers marked cold-dirty after coldOpMarkGroupDirty drain: ptr1=%v ptr2=%v",
			isColdDirty(ptr1), isColdDirty(ptr2))
	}

	// MaintainCold must trim & reclaim 100% of the canceled cold blocks across both pointers.
	for round := range 4 {
		if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
			t.Fatalf("MaintainCold round %d: %v", round, err)
		}
		if cold.Stats().LiveItems == 0 && tbl.Stats().ColdItemCount == 0 {
			break
		}
	}
	if got := cold.Stats().LiveItems; got != 0 {
		t.Fatalf("expected cold.Stats().LiveItems == 0 after MaintainCold, got %d", got)
	}
	if got := tbl.Stats().ColdItemCount; got != 0 {
		t.Fatalf("expected tbl.Stats().ColdItemCount == 0 after MaintainCold, got %d", got)
	}
}

type cappedScrubColdIndex struct {
	ColdIndex
	maxKeys    int
	scrubCalls atomic.Int64
}

var _ ColdIndex = (*cappedScrubColdIndex)(nil)

func (c *cappedScrubColdIndex) ScrubStep(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry) bool,
) (ColdIndexScrubStats, error) {
	c.scrubCalls.Add(1)
	if c.maxKeys > 0 && (maxKeys <= 0 || maxKeys > c.maxKeys) {
		maxKeys = c.maxKeys
	}
	return c.ColdIndex.ScrubStep(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

func (c *cappedScrubColdIndex) ScrubStepWithPtrMeta(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
) (ColdIndexScrubStats, error) {
	c.scrubCalls.Add(1)
	if c.maxKeys > 0 && (maxKeys <= 0 || maxKeys > c.maxKeys) {
		maxKeys = c.maxKeys
	}
	return c.ColdIndex.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, isDead)
}

// TestSim_ColdIndexScrubberClearsUnscrubbedDropLSNAndUnblocksTombstoneGC proves
// end-to-end on deterministic SimFS + PebbleColdIndex that:
//  1. CancelPointer(pointer 1) + BulkCancel(P_bulk) raise unscrubbedDropLSN while pointer 2
//     stays LIVE in cold so cold is never empty.
//  2. After checkpoint + SimFS.Crash + restart, bounded multi-tick MaintainCold
//     scrub passes physically delete all pointer 1 and P_bulk 'i' and 'g' keys from
//     Pebble (verified by direct raw Pebble scan), Flush Pebble durably, and
//     clear unscrubbedDropLSN to 0 while pointer 2 remains LIVE in cold.
//  3. PointerTombstone(pointer 1) and BulkCancelRule are then GC'd by GCTombstones
//     once live cold segments and WAL advance past the cancel LSN, still while
//     pointer 2 remains LIVE in cold.
//  4. A second SimFS.Crash + restart + re-enqueue on pointer 1 & P_bulk exhibits ZERO
//     resurrection of canceled items, and pointer 2 drains 100% intact.
func TestSim_ColdIndexScrubberClearsUnscrubbedDropLSNAndUnblocksTombstoneGC(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(7701))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	coldOpts := coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4096,
		MaxStagingBytes:       256 << 10,
	}
	cold1, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}

	idxFS := vfs.NewMem()
	const idxDir = "/sim-coldidx-scrubber"
	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()

	coldIdx1, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold1.Close()
		t.Fatalf("OpenPebbleColdIndex: %v", err)
	}

	const vshard coldqueue.VShardID = 1
	log1 := NewLocalLog()
	log1.AutoCommit = true
	log1.AutoPersist = true
	tbl1, err := NewTable(TableOptions{
		VShard:                 vshard,
		Log:                    log1,
		Clock:                  clk,
		Cold:                   cold1,
		ColdIndex:              coldIdx1,
		MaxKHot:                2,
		MinKHot:                2,
		DisableShallowColdFIFO: true,
	})
	if err != nil {
		_ = coldIdx1.Close()
		_ = cold1.Close()
		t.Fatalf("NewTable: %v", err)
	}
	log1.BindTable(tbl1)

	ptr1 := perfTestPtr(7, 1, 1, 10, 1)
	ptrBulk := perfTestPtr(7, 1, 1, 20, 1)
	ptr2 := perfTestPtr(7, 1, 1, 30, 1)

	nowMS := clk.NowMS()
	gid1 := perfBenchULID(uint64(nowMS-50_000), 1)
	gidBulk := perfBenchULID(uint64(nowMS-20_000), 2)
	gid2 := perfBenchULID(uint64(nowMS-5_000), 3)

	const perPtr = 18
	payload := bytes.Repeat([]byte("scrubber-payload-"), 24)
	var p1Keys, pBulkKeys, p2BatchAKeys []queue.ItemKey
	p1Set := make(map[queue.ItemKey]struct{}, perPtr)
	pBulkSet := make(map[queue.ItemKey]struct{}, perPtr)
	p2BatchASet := make(map[queue.ItemKey]struct{}, perPtr)

	for i := range perPtr {
		r1, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr1,
			GroupID: gid1,
			ItemID:  []byte(fmt.Sprintf("p1-item-%02d", i)),
			AtMS:    nowMS + int64(i+1),
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue ptr1[%d]: %v", i, err)
		}
		p1Keys = append(p1Keys, r1.ItemIDHash)
		p1Set[r1.ItemIDHash] = struct{}{}

		rb, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrBulk,
			GroupID: gidBulk,
			ItemID:  []byte(fmt.Sprintf("pbulk-item-%02d", i)),
			AtMS:    nowMS + int64(i+1),
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue ptrBulk[%d]: %v", i, err)
		}
		pBulkKeys = append(pBulkKeys, rb.ItemIDHash)
		pBulkSet[rb.ItemIDHash] = struct{}{}

		r2, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			GroupID: gid2,
			ItemID:  []byte(fmt.Sprintf("p2-a-item-%02d", i)),
			AtMS:    nowMS + int64(i+1),
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Enqueue ptr2[%d]: %v", i, err)
		}
		p2BatchAKeys = append(p2BatchAKeys, r2.ItemIDHash)
		p2BatchASet[r2.ItemIDHash] = struct{}{}
	}

	if _, wrote, err := tbl1.SpillAndCheckpoint(ctx, log1.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(1): wrote=%v err=%v", wrote, err)
	}
	if tbl1.Stats().ColdItemCount == 0 || cold1.Stats().LiveItems == 0 {
		t.Fatalf("expected spilled cold items before cancel: tbl=%d cold=%d", tbl1.Stats().ColdItemCount, cold1.Stats().LiveItems)
	}

	// cancel pointer 1 (DropPointerFIFO) + BulkCancel P_bulk (DropBlocksInGroupTSRange)
	// while pointer 2 stays LIVE in cold.
	if err := tbl1.CancelPointer(ctx, ptr1); err != nil {
		t.Fatalf("CancelPointer(ptr1): %v", err)
	}
	if err := tbl1.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptrBulk.Scope.L4,
		StartMS:    nowMS - 25_000,
		EndMS:      nowMS - 15_000,
	}); err != nil {
		t.Fatalf("BulkCancel(ptrBulk): %v", err)
	}
	cancelDoneLSN := log1.LastLSN()

	ckpt2, wrote, err := tbl1.SpillAndCheckpoint(ctx, cancelDoneLSN)
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(2): wrote=%v err=%v", wrote, err)
	}
	dropLSNBeforeCrash := tbl1.unscrubbedDropLSN.Load()
	if dropLSNBeforeCrash == 0 {
		t.Fatalf("expected unscrubbedDropLSN > 0 after CancelPointer + BulkCancel")
	}
	if tbl1.Stats().ColdItemCount == 0 || cold1.Stats().LiveItems == 0 {
		t.Fatalf("expected pointer 2 to remain live in cold after canceling pointer 1 and P_bulk")
	}

	// Write an uncommitted pre-crash spill epoch into PebbleColdIndex (and flush
	// it to SST) WITHOUT a subsequent 0x13 checkpoint so restart records an
	// aborted epoch range [uncommittedEp, uncommittedEp] > committedSpillEpoch.
	uncommittedEp := tbl1.currentSpillEpoch.Load()
	abortedItem := makeTestColdEntry("pre-crash-aborted-item", 999, 0xbeef, nowMS+1, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
	if err := coldIdx1.PutBatch(uncommittedEp, []ColdIndexEntry{abortedItem}); err != nil {
		t.Fatalf("PutBatch uncommitted epoch %d: %v", uncommittedEp, err)
	}
	if err := coldIdx1.Flush(ctx); err != nil {
		t.Fatalf("Flush uncommitted epoch %d: %v", uncommittedEp, err)
	}

	// Simulate abrupt power loss on SimFS + clean reopen of PebbleColdIndex.
	coldFS.Crash(sim.PowerLossDropAll)
	_ = tbl1.Close()
	if err := coldIdx1.Close(); err != nil {
		t.Fatalf("coldIdx1.Close: %v", err)
	}

	cold2, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("reopen cold2: %v", err)
	}
	if err := cold2.Recover(ctx); err != nil {
		_ = cold2.Close()
		t.Fatalf("cold2.Recover: %v", err)
	}
	recCkpt2, ok := cold2.LatestCheckpoint(vshard)
	if !ok || recCkpt2.CheckpointLSN != ckpt2.CheckpointLSN {
		_ = cold2.Close()
		t.Fatalf("recovered checkpoint mismatch: ok=%v got=%d want=%d", ok, recCkpt2.CheckpointLSN, ckpt2.CheckpointLSN)
	}
	coldIdx2Raw, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		_ = cold2.Close()
		t.Fatalf("reopen coldIdx2: %v", err)
	}
	coldIdx2 := &cappedScrubColdIndex{ColdIndex: coldIdx2Raw, maxKeys: 8}

	log2 := NewLocalLog()
	log2.AutoCommit = true
	log2.AutoPersist = true
	log2.SetBaseLSN(recCkpt2.CheckpointLSN)
	tbl2, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log2,
		Clock:     clk,
		Cold:      cold2,
		ColdIndex: coldIdx2,
		MaxKHot:   2,
		MinKHot:   2,
	})
	if err != nil {
		_ = coldIdx2Raw.Close()
		_ = cold2.Close()
		t.Fatalf("NewTable(2): %v", err)
	}
	log2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(recCkpt2); err != nil {
		_ = tbl2.Close()
		_ = coldIdx2Raw.Close()
		_ = cold2.Close()
		t.Fatalf("RestoreFromCheckpoint(2): %v", err)
	}

	if got := tbl2.unscrubbedDropLSN.Load(); got != dropLSNBeforeCrash {
		t.Fatalf("unscrubbedDropLSN after restart = %d, want %d", got, dropLSNBeforeCrash)
	}
	if _, _, ptrTombs, rules, _ := tbl2.tombstones.Counts(); ptrTombs == 0 || rules == 0 {
		t.Fatalf("expected PointerTombstone and BulkCancelRule present after restart: ptrTombs=%d rules=%d", ptrTombs, rules)
	}
	if _, abortedOnRestart := tbl2.coldIdxReadState(); !IsEpochAborted(uncommittedEp, abortedOnRestart) {
		t.Fatalf("expected uncommitted epoch %d in coldIdxAborted after crash recovery, got %+v", uncommittedEp, abortedOnRestart)
	}

	// Run bounded MaintainCold ticks until the cursor-resumable scrub pass completes.
	totalScrubbed := 0
	totalPasses := 0
	ticks := 0
	for ticks < 100 && totalPasses == 0 {
		mStats, mErr := tbl2.MaintainCold(ctx, clk.NowMS(), 0, 0)
		if mErr != nil {
			t.Fatalf("MaintainCold tick %d: %v", ticks, mErr)
		}
		ticks++
		totalScrubbed += mStats.ColdIdxScrubbedKeys
		totalPasses += mStats.ColdIdxScrubPasses
		if mStats.ColdIdxScrubPasses == 0 {
			if tbl2.unscrubbedDropLSN.Load() == 0 {
				t.Fatalf("unscrubbedDropLSN cleared prematurely on tick %d before scrub pass completed", ticks)
			}
		}
	}
	if totalPasses != 1 {
		t.Fatalf("expected exactly 1 completed scrub pass, got %d (ticks=%d)", totalPasses, ticks)
	}
	if ticks < 2 || coldIdx2.scrubCalls.Load() < 2 {
		t.Fatalf("expected multi-tick bounded cursor scrub, got ticks=%d scrubCalls=%d", ticks, coldIdx2.scrubCalls.Load())
	}
	if totalScrubbed == 0 {
		t.Fatalf("expected ScrubStep to physically delete dead pointer 1/P_bulk keys, got totalScrubbed=0")
	}

	// unscrubbedDropLSN MUST be cleared to 0 while pointer 2 is STILL LIVE in cold!
	if got := tbl2.unscrubbedDropLSN.Load(); got != 0 {
		t.Fatalf("expected unscrubbedDropLSN == 0 after scrub pass, got %d", got)
	}
	if tbl2.Stats().ColdItemCount == 0 || cold2.Stats().LiveItems == 0 {
		t.Fatalf("expected pointer 2 to remain LIVE in cold when unscrubbedDropLSN cleared: tbl=%d cold=%d",
			tbl2.Stats().ColdItemCount, cold2.Stats().LiveItems)
	}
	// Aborted range [uncommittedEp, uncommittedEp] is > committedSpillEpoch at ckpt2,
	// so it MUST remain protected in coldIdxAborted until a newer checkpoint commits.
	if _, abortedAfterPass1 := tbl2.coldIdxReadState(); !IsEpochAborted(uncommittedEp, abortedAfterPass1) {
		t.Fatalf("aborted epoch %d (> coldScrubMaxEpoch) was prematurely pruned: got %+v", uncommittedEp, abortedAfterPass1)
	}

	// direct raw Pebble scan MUST find ZERO 'i' or 'g' keys for pointer 1 or P_bulk,
	// and live 'i' and 'g' keys for pointer 2!
	countRawKeys := func(pidx *PebbleColdIndex) (p1I, p1G, pBulkI, pBulkG, p2I, p2G int) {
		pidx.mu.RLock()
		defer pidx.mu.RUnlock()
		it, err := pidx.db.NewIter(nil)
		if err != nil {
			t.Fatalf("raw pebble NewIter: %v", err)
		}
		defer func() { _ = it.Close() }()
		for ok := it.First(); ok; ok = it.Next() {
			pk := it.Key()
			switch pk[0] {
			case coldIdxPrefixItem:
				var ik queue.ItemKey
				copy(ik[:], pk[1:17])
				if _, hit := p1Set[ik]; hit {
					p1I++
				} else if _, hit := pBulkSet[ik]; hit {
					pBulkI++
				} else if _, hit := p2BatchASet[ik]; hit {
					p2I++
				}
			case coldIdxPrefixGroup:
				var ik queue.ItemKey
				copy(ik[:], pk[17:33])
				if _, hit := p1Set[ik]; hit {
					p1G++
				} else if _, hit := pBulkSet[ik]; hit {
					pBulkG++
				} else if _, hit := p2BatchASet[ik]; hit {
					p2G++
				}
			}
		}
		if err := it.Error(); err != nil {
			t.Fatalf("raw pebble iter err: %v", err)
		}
		return p1I, p1G, pBulkI, pBulkG, p2I, p2G
	}
	p1I, p1G, pBulkI, pBulkG, p2I, p2G := countRawKeys(coldIdx2Raw)
	if p1I != 0 || p1G != 0 || pBulkI != 0 || pBulkG != 0 {
		t.Fatalf("raw Pebble still contains dead canceled keys after scrub: p1=(i:%d,g:%d) pBulk=(i:%d,g:%d)",
			p1I, p1G, pBulkI, pBulkG)
	}
	if p2I == 0 || p2G == 0 || p2I != p2G {
		t.Fatalf("expected intact pointer 2 keys in raw Pebble after scrub, got p2=(i:%d,g:%d)", p2I, p2G)
	}

	// enqueue + spill pointer 2 batch B (LSN > cancelDoneLSN) and drain pointer 2 batch A so
	// cold is NEVER empty while MinLiveSegmentLSN advances past cancelDoneLSN.
	const batchBCount = 14
	p2BatchBWant := make(map[string]struct{}, batchBCount)
	for i := range batchBCount {
		id := fmt.Sprintf("p2-b-item-%02d", i)
		p2BatchBWant[id] = struct{}{}
		if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			GroupID: gid2,
			ItemID:  []byte(id),
			AtMS:    nowMS + 3_000 + int64(i+1),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue ptr2 batch B [%d]: %v", i, err)
		}
	}
	if _, wrote, err := tbl2.SpillAndCheckpoint(ctx, log2.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(batchB): wrote=%v err=%v", wrote, err)
	}

	// drain only pointer 2 batch A items (AtMS < nowMS + 1000); batch B stays live in cold!
	clk.Advance(2 * time.Second)
	drainedA := 0
	for drainedA < perPtr {
		resp, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 8, LeaseTTLMS: 30_000})
		if err != nil {
			t.Fatalf("ClaimBatch(ptr2 batch A): %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease(ptr2 batch A): %v", err)
			}
			drainedA++
		}
	}
	if drainedA != perPtr {
		t.Fatalf("expected to drain %d pointer 2 batch A items, drained %d", perPtr, drainedA)
	}

	// Checkpoint so deferred ColdIndex deletes for batch A drain and cold segment
	// retirement advances MinLiveSegmentLSN past cancelDoneLSN while batch B stays LIVE!
	if _, wrote, err := tbl2.SpillAndCheckpoint(ctx, log2.LastLSN()); err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(after drainA): wrote=%v err=%v", wrote, err)
	}
	if tbl2.Stats().ColdItemCount == 0 || cold2.Stats().LiveItems == 0 {
		t.Fatalf("expected pointer 2 batch B to remain LIVE in cold: tbl=%d cold=%d",
			tbl2.Stats().ColdItemCount, cold2.Stats().LiveItems)
	}

	// Advance WAL retention past cancelDoneLSN and run MaintainCold + GCTombstones.
	// Now that committedSpillEpoch > uncommittedEp, MaintainCold also scrubs the
	// pre-crash aborted epoch keys and prunes coldIdxAborted to empty.
	walOldest := log2.LastLSN() + 10
	for range 40 {
		if _, err := tbl2.MaintainCold(ctx, clk.NowMS(), walOldest, 0); err != nil {
			t.Fatalf("MaintainCold(GC): %v", err)
		}
		_, _, pt, rl, _ := tbl2.tombstones.Counts()
		_, ab := tbl2.coldIdxReadState()
		if pt == 0 && rl == 0 && len(ab) == 0 {
			break
		}
	}
	_, _, ptrTombsAfterGC, rulesAfterGC, _ := tbl2.tombstones.Counts()
	if ptrTombsAfterGC != 0 || rulesAfterGC != 0 {
		t.Fatalf("expected PointerTombstone(pointer 1) and BulkCancelRule GC'd while pointer 2 stays live in cold: ptrTombs=%d rules=%d minLiveSeg=%d cancelLSN=%d unscrubbed=%d",
			ptrTombsAfterGC, rulesAfterGC, cold2.MinLiveSegmentLSN(vshard), cancelDoneLSN, tbl2.unscrubbedDropLSN.Load())
	}
	if _, ab := tbl2.coldIdxReadState(); len(ab) != 0 {
		t.Fatalf("expected abortedEpochs pruned to empty after scrubbing past uncommittedEp=%d, got %+v", uncommittedEp, ab)
	}
	if _, foundAborted, err := coldIdx2Raw.GetItem(abortedItem.ItemIDHash, tbl2.currentSpillEpoch.Load(), nil); err != nil || foundAborted {
		t.Fatalf("aborted pre-crash key was not physically deleted before pruning abortedEpochs: found=%v err=%v", foundAborted, err)
	}
	if tbl2.Stats().ColdItemCount == 0 || cold2.Stats().LiveItems == 0 {
		t.Fatalf("pointer 2 batch B must STILL be live in cold after tombstone GC: tbl=%d cold=%d",
			tbl2.Stats().ColdItemCount, cold2.Stats().LiveItems)
	}

	// Checkpoint post-GC state, simulate a SECOND crash + restart!
	ckpt3, wrote, err := tbl2.SpillAndCheckpoint(ctx, log2.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint(post-GC): wrote=%v err=%v", wrote, err)
	}
	coldFS.Crash(sim.PowerLossDropAll)
	_ = tbl2.Close()
	if err := coldIdx2Raw.Close(); err != nil {
		t.Fatalf("coldIdx2Raw.Close: %v", err)
	}

	cold3, err := coldqueue.Open(coldOpts)
	if err != nil {
		t.Fatalf("reopen cold3: %v", err)
	}
	defer func() { _ = cold3.Close() }()
	if err := cold3.Recover(ctx); err != nil {
		t.Fatalf("cold3.Recover: %v", err)
	}
	recCkpt3, ok := cold3.LatestCheckpoint(vshard)
	if !ok || recCkpt3.CheckpointLSN != ckpt3.CheckpointLSN {
		t.Fatalf("recovered ckpt3 mismatch: ok=%v got=%d want=%d", ok, recCkpt3.CheckpointLSN, ckpt3.CheckpointLSN)
	}
	coldIdx3, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		FS:            idxFS,
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	if err != nil {
		t.Fatalf("reopen coldIdx3: %v", err)
	}
	defer func() { _ = coldIdx3.Close() }()

	log3 := NewLocalLog()
	log3.AutoCommit = true
	log3.AutoPersist = true
	log3.SetBaseLSN(recCkpt3.CheckpointLSN)
	tbl3, err := NewTable(TableOptions{
		VShard:    vshard,
		Log:       log3,
		Clock:     clk,
		Cold:      cold3,
		ColdIndex: coldIdx3,
		MaxKHot:   2,
		MinKHot:   2,
	})
	if err != nil {
		t.Fatalf("NewTable(3): %v", err)
	}
	defer func() { _ = tbl3.Close() }()
	log3.BindTable(tbl3)
	if err := tbl3.RestoreFromCheckpoint(recCkpt3); err != nil {
		t.Fatalf("RestoreFromCheckpoint(3): %v", err)
	}

	// re-enqueue fresh items on pointer 1 and P_bulk (re-registering both pointers in ptrReg):
	// ZERO previously canceled items may resurrect!
	freshP1, err := tbl3.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr1,
		GroupID: gid1,
		ItemID:  []byte("p1-fresh-after-gc"),
		AtMS:    clk.NowMS(),
		Payload: []byte("fresh-p1"),
	})
	if err != nil {
		t.Fatalf("re-enqueue pointer 1: %v", err)
	}
	freshBulk, err := tbl3.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrBulk,
		GroupID: gidBulk,
		ItemID:  []byte("pbulk-fresh-after-gc"),
		AtMS:    clk.NowMS(),
		Payload: []byte("fresh-bulk"),
	})
	if err != nil {
		t.Fatalf("re-enqueue P_bulk: %v", err)
	}

	for _, k := range p1Keys {
		if _, err := tbl3.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("canceled pointer 1 item resurrected after restart+re-enqueue: err=%v", err)
		}
	}
	for _, k := range pBulkKeys {
		if _, err := tbl3.GetItem(ctx, k); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("bulk-canceled P_bulk item resurrected after restart+re-enqueue: err=%v", err)
		}
	}
	if grp1, err := tbl3.ItemsByGroup(ctx, gid1); err != nil || len(grp1.Items) != 1 || grp1.Items[0].ItemIDHash != freshP1.ItemIDHash {
		t.Fatalf("ItemsByGroup(gid1) resurrected old pointer 1 items: len=%d err=%v", len(grp1.Items), err)
	}
	if grpB, err := tbl3.ItemsByGroup(ctx, gidBulk); err != nil || len(grpB.Items) != 1 || grpB.Items[0].ItemIDHash != freshBulk.ItemIDHash {
		t.Fatalf("ItemsByGroup(gidBulk) resurrected old P_bulk items: len=%d err=%v", len(grpB.Items), err)
	}

	// drain all remaining pointer 2 batch B items and confirm 100% intact.
	clk.Advance(30 * time.Second)
	gotBatchB := make(map[string]struct{}, batchBCount)
	for {
		resp, err := tbl3.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 8, LeaseTTLMS: 30_000})
		if err != nil {
			t.Fatalf("ClaimBatch(ptr2 batch B): %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			id := string(it.ItemID)
			if _, ok := p2BatchBWant[id]; !ok {
				t.Fatalf("unexpected pointer 2 item drained: %q", id)
			}
			if _, dup := gotBatchB[id]; dup {
				t.Fatalf("duplicate pointer 2 item drained: %q", id)
			}
			if !bytes.Equal(it.Payload, payload) {
				t.Fatalf("corrupted payload for %q", id)
			}
			gotBatchB[id] = struct{}{}
			if err := tbl3.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease(ptr2 batch B): %v", err)
			}
		}
	}
	if len(gotBatchB) != len(p2BatchBWant) {
		t.Fatalf("pointer 2 batch B drained %d/%d items", len(gotBatchB), len(p2BatchBWant))
	}
}

// TestSim_AgeBasedDefragUnblocksTombstoneGCWithOldL3Wheel proves end-to-end
// that a 100%-live long-lived L3 wheel block (e.g. a 30-day sleep) does NOT
// pin MinLiveSegmentLSN forever: MaintainCold triggers age-based DefragStepItems
// rewrite stamping ScrubBarrierLSN, unblocking GCTombstones while keeping the
// surviving L3 wheel item's EnqueueLSN intact across checkpoint + crash recovery.
func TestSim_AgeBasedDefragUnblocksTombstoneGCWithOldL3Wheel(t *testing.T) {
	ctx := context.Background()
	sfs := sim.NewSimFS(sim.NewRand(77091))
	sfs.SetRequireAlignedIO(coldqueue.PageSize)
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:             sfs,
		Clock:          clk,
		SyncIO:         true,
		MaxOpenHandles: 32,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:                    1,
		Log:                       log,
		Clock:                     clk,
		Cold:                      cold,
		MaxKHot:                   4,
		MinKHot:                   2,
		DefragAgeRewriteLSNWindow: 20,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	l3AtMS := now + (30 * 24 * time.Hour).Milliseconds()
	l3Ptr := perfTestPtr(1, 1, 1, 1, 1)
	l3GID := [16]byte{0xA1}

	// Spill enough large far-future L3 items to seal a 0x12 wheel block at low LSN.
	bigPayload := bytes.Repeat([]byte("L"), 60*1024)
	const l3Count = 72 // > 4 MiB so at least one 0x12 wheel block seals cleanly
	for i := range l3Count {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: l3Ptr,
			GroupID: l3GID,
			ItemID:  []byte(fmt.Sprintf("l3-old-%03d", i)),
			AtMS:    l3AtMS + int64(i)*1000,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue L3 %d: %v", i, err)
		}
	}
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil || !wrote {
		t.Fatalf("initial SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	initialMinLSN := cold.MinLiveSegmentLSN(1)
	if initialMinLSN == 0 || initialMinLSN > uint64(l3Count) {
		t.Fatalf("expected initial MinLiveSegmentLSN in [1..%d], got %d", l3Count, initialMinLSN)
	}

	// Create 30 newer canceled items (advancing LSN past DefragAgeRewriteLSNWindow=20).
	hotPtr := perfTestPtr(1, 1, 1, 2, 1)
	hotGID := [16]byte{0xB2}
	for i := range 30 {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: hotPtr,
			GroupID: hotGID,
			ItemID:  []byte(fmt.Sprintf("short-%02d", i)),
			AtMS:    now + 1000 + int64(i),
			Payload: []byte("short"),
		})
		if err != nil {
			t.Fatalf("Enqueue short %d: %v", i, err)
		}
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			ItemIDHash: resp.ItemIDHash,
			GroupID:    hotGID,
			Pointer:    hotPtr,
		}); err != nil {
			t.Fatalf("CancelItem short %d: %v", i, err)
		}
	}
	persistedLSN := log.LastLSN()
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, persistedLSN); err != nil || !wrote {
		t.Fatalf("second SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	// Before MaintainCold age-rewrite, MinLiveSegmentLSN is still pinned by the old L3 block.
	if _, itCount, _, _, _ := tbl.tombstones.Counts(); itCount < 30 {
		t.Fatalf("expected >= 30 item tombstones before age-rewrite, got %d", itCount)
	}

	// Run MaintainCold passes with walOldestRetainedLSN = persistedLSN.
	// Age-based DefragStepItems rewrites the old sealed L3 block(s) with
	// ScrubBarrierLSN = persistedLSN, advancing MinLiveSegmentLSN and unblocking GCTombstones.
	for range 8 {
		if _, err := tbl.MaintainCold(ctx, clk.NowMS(), persistedLSN, 0); err != nil {
			t.Fatalf("MaintainCold: %v", err)
		}
	}
	// Checkpoint + one more MaintainCold so any newly unsealed/rewritten blocks flush & GC completes.
	if _, wrote, err := tbl.SpillAndCheckpoint(ctx, persistedLSN); err != nil || !wrote {
		t.Fatalf("post-rewrite SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), persistedLSN, 0); err != nil {
		t.Fatalf("post-checkpoint MaintainCold: %v", err)
	}

	afterMinLSN := cold.MinLiveSegmentLSN(1)
	if afterMinLSN != persistedLSN {
		t.Fatalf("expected age-based DefragStepItems to advance MinLiveSegmentLSN to persistedLSN=%d (from %d), got %d", persistedLSN, initialMinLSN, afterMinLSN)
	}
	// GCTombstones reclaims all tombstones strictly < safeLSN (= min(walOldestRetainedLSN, minLiveColdSegLSN) = persistedLSN),
	// so at least 29 of the 30 tombstones (all except the final cancel at LSN == persistedLSN) must be GC'd.
	if _, itCount, _, _, _ := tbl.tombstones.Counts(); itCount > 1 {
		t.Fatalf("expected GCTombstones to reclaim all tombstones < persistedLSN=%d, got %d remaining", persistedLSN, itCount)
	}

	// Crash + recover and verify MinLiveSegmentLSN stays advanced and all 72 L3 items survive!
	_ = tbl.Close()
	_ = cold.Close()
	sfs.Crash(sim.PowerLossDropAll)

	cold2, err := coldqueue.Open(coldqueue.Options{
		FS:             sfs,
		Clock:          clk,
		SyncIO:         true,
		MaxOpenHandles: 32,
	})
	if err != nil {
		t.Fatalf("coldqueue reopen: %v", err)
	}
	defer func() { _ = cold2.Close() }()
	if err := cold2.Recover(ctx); err != nil {
		t.Fatalf("cold2.Recover: %v", err)
	}
	if got := cold2.MinLiveSegmentLSN(1); got != afterMinLSN {
		t.Fatalf("recovered MinLiveSegmentLSN = %d, want %d", got, afterMinLSN)
	}
	if cs := cold2.Stats(); cs.LiveItems != l3Count {
		t.Fatalf("recovered cold LiveItems = %d, want %d", cs.LiveItems, l3Count)
	}
}

// TestSim_ColdIndexScrubPreservesPostCkptMutateAndClearsBulkCancelUnderLoad
// verifies two crash-safety and liveness invariants of ColdIndex.ScrubStep:
//   - Part A: ScrubStep MUST evaluate isDead at min(persistedLSN, ckptLSN) so a
//     post-checkpoint MutateItemByID on a cold item X is never stripped from
//     PebbleColdIndex before the next 0x13 checkpoint commits; on power loss
//     before C2, WAL replay of Mutate(X) finds X in Pebble and succeeds.
//   - Part B: After BulkCancel prunes pointer 1 and checkpoint C2 commits, continuous
//     foreground traffic on pointer 2 (appliedLSN > ckptLSN) must NOT livelock
//     ScrubStep: pointer 1's dead Pebble keys are deleted via ckptLiveColdPtrs and
//     unscrubbedDropLSN clears to 0 while pointer 2 stays live in cold.
func TestSim_ColdIndexScrubPreservesPostCkptMutateAndClearsBulkCancelUnderLoad(t *testing.T) {
	t.Run("PartA_PostCkptMutatePreservedAcrossScrubAndCrash", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(88101))
		coldFS := sim.NewSimFS(sim.NewRand(88102))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		idxFS := vfs.NewMem()
		const idxDir = "/sim-coldidx-scrub-postckpt-mutate"
		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()

		var (
			w       *wal.WAL
			cq      *coldqueue.ODirectFIFOWheelStore
			coldIdx *PebbleColdIndex
			sh      *Shard
		)
		closeStack := func() {
			if sh != nil {
				_ = sh.Close()
				sh = nil
			}
			if coldIdx != nil {
				_ = coldIdx.Close()
				coldIdx = nil
			}
			if cq != nil {
				_ = cq.Close()
				cq = nil
			}
			if w != nil {
				_ = w.Close()
				w = nil
			}
		}
		defer closeStack()

		openStack := func() {
			var err error
			w, err = wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				t.Fatalf("wal.Open: %v", err)
			}
			cq, err = coldqueue.Open(coldqueue.Options{
				FS:                    coldFS,
				Clock:                 clk,
				SyncIO:                true,
				PromoteThresholdBytes: 4096,
				MaxStagingBytes:       256 << 10,
			})
			if err != nil {
				t.Fatalf("coldqueue.Open: %v", err)
			}
			coldIdx, err = OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           idxDir,
				FS:            idxFS,
				Cache:         cache,
				MemTableBytes: 2 << 20,
			})
			if err != nil {
				t.Fatalf("OpenPebbleColdIndex: %v", err)
			}
			sh, err = OpenShard(ctx, ShardOptions{
				ShardID:     1,
				VShard:      1,
				WAL:         w,
				Cold:        cq,
				ColdIndex:   coldIdx,
				Clock:       clk,
				AutoPersist: true,
				MaxKHot:     2,
				MinKHot:     2,
			})
			if err != nil {
				t.Fatalf("OpenShard: %v", err)
			}
		}

		openStack()
		tbl := sh.Table()
		nowMS := clk.NowMS()
		ptrSeed := perfTestPtr(8, 1, 1, 1, 1)
		gidSeed := perfBenchULID(uint64(nowMS), 1)
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrSeed,
			GroupID: gidSeed,
			ItemID:  []byte("seed-item"),
			AtMS:    nowMS + 100,
			Payload: []byte("seed"),
		}); err != nil {
			t.Fatalf("Enqueue seed: %v", err)
		}
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint(C0): %v", err)
		}

		// Write an uncommitted PebbleColdIndex epoch and crash so reopen records
		// an aborted epoch range, ensuring ScrubStep runs after C1.
		uncommittedEp := tbl.currentSpillEpoch.Load()
		abortedEnt := makeTestColdEntry("aborted-before-c1", 700, 0xaaaa, nowMS+50, 1, 1, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
		if err := coldIdx.PutBatch(uncommittedEp, []ColdIndexEntry{abortedEnt}); err != nil {
			t.Fatalf("PutBatch uncommitted epoch %d: %v", uncommittedEp, err)
		}
		if err := coldIdx.Flush(ctx); err != nil {
			t.Fatalf("Flush uncommitted epoch %d: %v", uncommittedEp, err)
		}
		walFS.Crash(sim.PowerLossDropAll)
		coldFS.Crash(sim.PowerLossDropAll)
		closeStack()

		openStack()
		tbl = sh.Table()
		if _, ab := tbl.coldIdxReadState(); !IsEpochAborted(uncommittedEp, ab) {
			t.Fatalf("expected aborted epoch %d after reopen, got %+v", uncommittedEp, ab)
		}

		// Enqueue 4 items on ptrX so 2 stay hot and 2 spill to cold at C1.
		ptrX := perfTestPtr(8, 1, 1, 2, 1)
		gidX := perfBenchULID(uint64(nowMS+1_000), 2)
		payload := bytes.Repeat([]byte("x"), 256)
		var xKeys []queue.ItemKey
		for i := range 4 {
			r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrX,
				GroupID: gidX,
				ItemID:  []byte(fmt.Sprintf("item-x-%02d", i)),
				AtMS:    nowMS + 1_000 + int64(i)*100,
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue item-x-%02d: %v", i, err)
			}
			xKeys = append(xKeys, r.ItemIDHash)
		}
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint(C1): %v", err)
		}
		c1LSN := tbl.CheckpointLSN()
		xKey := xKeys[3]
		if gi, err := tbl.GetItem(ctx, xKey); err != nil || gi.Location != queue.ItemLocCold {
			t.Fatalf("expected X to be cold at C1, got loc=%v err=%v", gi.Location, err)
		}

		// Mutate X at LSN > C1 (marking its C1 cold copy superseded in DRAM).
		mutatedAtMS := nowMS + 500
		if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:   xKey,
			HasAtMS:      true,
			NewAtMS:      mutatedAtMS,
			UnleasedOnly: true,
		}); err != nil {
			t.Fatalf("MutateItemByID(X): %v", err)
		}
		if tbl.persistedCommitLSN.Load() <= c1LSN {
			t.Fatalf("expected persistedCommitLSN (%d) > C1 (%d)", tbl.persistedCommitLSN.Load(), c1LSN)
		}

		// Run MaintainCold BEFORE C2: ScrubStep MUST run (for the aborted epoch)
		// and flush Pebble, yet MUST preserve X's C1 Pebble key because X's
		// mutation LSN > ckptLSN (C1).
		mStats, err := sh.MaintainCold(ctx, clk.NowMS(), 0)
		if err != nil {
			t.Fatalf("MaintainCold: %v", err)
		}
		if mStats.ColdIdxScrubPasses != 1 {
			t.Fatalf("expected MaintainCold to complete 1 ColdIndex scrub pass for aborted epoch, got %d", mStats.ColdIdxScrubPasses)
		}
		if _, foundAborted, err := coldIdx.GetItem(abortedEnt.ItemIDHash, tbl.currentSpillEpoch.Load(), nil); err != nil || foundAborted {
			t.Fatalf("expected aborted pre-C1 key scrubbed, got found=%v err=%v", foundAborted, err)
		}

		// Crash BEFORE C2 and recover from C1 + WAL replay of Mutate(X).
		walFS.Crash(sim.PowerLossDropAll)
		coldFS.Crash(sim.PowerLossDropAll)
		closeStack()

		openStack()
		tbl = sh.Table()

		gi, err := tbl.GetItem(ctx, xKey)
		if err != nil {
			t.Fatalf("GetItem(X) after crash+replay failed (lost post-C1 mutation!): %v", err)
		}
		if gi.AtMS != mutatedAtMS {
			t.Fatalf("GetItem(X) AtMS after replay = %d, want %d", gi.AtMS, mutatedAtMS)
		}
		if !bytes.Equal(gi.Payload, payload) {
			t.Fatalf("GetItem(X) Payload mismatch after replay")
		}
		grp, err := tbl.ItemsByGroup(ctx, gidX)
		if err != nil {
			t.Fatalf("ItemsByGroup(gidX) after replay: %v", err)
		}
		if len(grp.Items) != 4 {
			t.Fatalf("ItemsByGroup(gidX) returned %d items after replay, want 4", len(grp.Items))
		}
		foundX := false
		for _, it := range grp.Items {
			if it.ItemIDHash == xKey {
				foundX = true
				if it.AtMS != mutatedAtMS {
					t.Fatalf("ItemsByGroup(gidX) X.AtMS = %d, want %d", it.AtMS, mutatedAtMS)
				}
			}
		}
		if !foundX {
			t.Fatalf("ItemsByGroup(gidX) missing mutated item X after crash+replay")
		}
	})

	t.Run("PartB_BulkCancelScrubClearsUnderContinuousLoad", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(88201))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)

		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4096,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		idxFS := vfs.NewMem()
		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()
		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/sim-coldidx-scrub-bulkcancel-load",
			FS:            idxFS,
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		defer func() { _ = rawIdx.Close() }()
		cappedIdx := &cappedScrubColdIndex{ColdIndex: rawIdx, maxKeys: 4}

		const vshard coldqueue.VShardID = 1
		ll := NewLocalLog()
		ll.AutoCommit = true
		ll.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:                 vshard,
			Log:                    ll,
			Clock:                  clk,
			Cold:                   cold,
			ColdIndex:              cappedIdx,
			MaxKHot:                2,
			MinKHot:                2,
			DisableShallowColdFIFO: true,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)

		ptr1 := perfTestPtr(9, 1, 1, 10, 1)
		ptr2 := perfTestPtr(9, 1, 1, 20, 1)
		nowMS := clk.NowMS()
		gid1 := perfBenchULID(uint64(nowMS-20_000), 1)
		gid2 := perfBenchULID(uint64(nowMS-5_000), 2)
		payload := bytes.Repeat([]byte("load-scrub-"), 24)

		const perPtr = 14
		p1Set := make(map[queue.ItemKey]struct{}, perPtr)
		p2Set := make(map[queue.ItemKey]struct{}, perPtr)
		for i := range perPtr {
			r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr1,
				GroupID: gid1,
				ItemID:  []byte(fmt.Sprintf("p1-load-%02d", i)),
				AtMS:    nowMS + int64(i+1),
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue pointer 1[%d]: %v", i, err)
			}
			p1Set[r1.ItemIDHash] = struct{}{}

			r2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr2,
				GroupID: gid2,
				ItemID:  []byte(fmt.Sprintf("p2-load-%02d", i)),
				AtMS:    nowMS + int64(i+1),
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue pointer 2[%d]: %v", i, err)
			}
			p2Set[r2.ItemIDHash] = struct{}{}
		}

		// C1 spills both pointer 1 and pointer 2 into cold + PebbleColdIndex.
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint(C1): wrote=%v err=%v", wrote, err)
		}

		// BulkCancel prunes pointer 1 from ptrReg and raises unscrubbedDropLSN.
		if err := tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: ptr1.Scope.L4,
			StartMS:    nowMS - 25_000,
			EndMS:      nowMS - 15_000,
		}); err != nil {
			t.Fatalf("BulkCancel(pointer 1): %v", err)
		}
		// C2 commits after BulkCancel so pointer 1 has 0 cold items at C2 while pointer 2 stays live.
		if _, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN()); err != nil || !wrote {
			t.Fatalf("SpillAndCheckpoint(C2): wrote=%v err=%v", wrote, err)
		}
		if _, registered := tbl.ptrReg.Lookup(ptr1.PointerHash()); registered {
			t.Fatalf("expected BulkCancel + C2 to prune pointer 1 from ptrReg")
		}
		if tbl.unscrubbedDropLSN.Load() == 0 {
			t.Fatalf("expected unscrubbedDropLSN > 0 after BulkCancel")
		}
		c2LSN := tbl.CheckpointLSN()

		// continuously enqueue new traffic on pointer 2 (appliedLSN > ckptLSN on every tick)
		// while running MaintainCold: ScrubStep must still delete pointer 1's dead Pebble
		// keys and clear unscrubbedDropLSN == 0 with zero livelock.
		totalPasses := 0
		totalDeleted := 0
		for tick := range 40 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr2,
				GroupID: gid2,
				ItemID:  []byte(fmt.Sprintf("copy-live-load-%02d", tick)),
				AtMS:    nowMS + 10_000 + int64(tick),
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue continuous pointer 2[%d]: %v", tick, err)
			}
			if tbl.appliedLSN.Load() <= c2LSN {
				t.Fatalf("expected appliedLSN (%d) > C2 (%d) under continuous load", tbl.appliedLSN.Load(), c2LSN)
			}
			st, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			if err != nil {
				t.Fatalf("MaintainCold tick %d: %v", tick, err)
			}
			totalDeleted += st.ColdIdxScrubbedKeys
			totalPasses += st.ColdIdxScrubPasses
			if totalPasses > 0 {
				break
			}
		}

		if totalPasses != 1 {
			t.Fatalf("expected 1 completed scrub pass under continuous load, got %d", totalPasses)
		}
		if totalDeleted == 0 {
			t.Fatalf("expected ScrubStep to delete pointer 1's dead Pebble keys, got 0")
		}
		if got := tbl.unscrubbedDropLSN.Load(); got != 0 {
			t.Fatalf("expected unscrubbedDropLSN == 0 under continuous load, got %d", got)
		}
		if tbl.appliedLSN.Load() <= c2LSN {
			t.Fatalf("expected appliedLSN (%d) > ckptLSN (%d) throughout scrub", tbl.appliedLSN.Load(), c2LSN)
		}
		if tbl.Stats().ColdItemCount == 0 {
			t.Fatalf("expected pointer 2 to remain live in cold after scrubbing pointer 1")
		}

		// verify via raw Pebble scan that ZERO pointer 1 'i' or 'g' keys remain while pointer 2's remain intact.
		rawIdx.mu.RLock()
		it, err := rawIdx.db.NewIter(nil)
		if err != nil {
			rawIdx.mu.RUnlock()
			t.Fatalf("raw pebble NewIter: %v", err)
		}
		var p1I, p1G, p2I, p2G int
		for ok := it.First(); ok; ok = it.Next() {
			pk := it.Key()
			switch pk[0] {
			case coldIdxPrefixItem:
				var ik queue.ItemKey
				copy(ik[:], pk[1:17])
				if _, hit := p1Set[ik]; hit {
					p1I++
				} else if _, hit := p2Set[ik]; hit {
					p2I++
				}
			case coldIdxPrefixGroup:
				var ik queue.ItemKey
				copy(ik[:], pk[17:33])
				if _, hit := p1Set[ik]; hit {
					p1G++
				} else if _, hit := p2Set[ik]; hit {
					p2G++
				}
			}
		}
		iterErr := it.Error()
		_ = it.Close()
		rawIdx.mu.RUnlock()
		if iterErr != nil {
			t.Fatalf("raw pebble iter error: %v", iterErr)
		}
		if p1I != 0 || p1G != 0 {
			t.Fatalf("raw Pebble still contains dead BulkCanceled pointer 1 keys under continuous load: i=%d g=%d", p1I, p1G)
		}
		if p2I == 0 || p2G == 0 || p2I != p2G {
			t.Fatalf("expected pointer 2 cold keys intact in raw Pebble, got i=%d g=%d", p2I, p2G)
		}
	})
}
