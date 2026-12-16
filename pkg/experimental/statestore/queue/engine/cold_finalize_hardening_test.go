package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type injectablePendingFinColdIndex struct {
	ColdIndex
	mu         sync.Mutex
	err        error
	remaining  int // <0: always fail, 0: disabled, >0: fail next N calls
	listCalls  atomic.Int64
	scopeCalls atomic.Int64
	scopePhys  atomic.Int64
}

func (w *injectablePendingFinColdIndex) setListErr(err error, remaining int) {
	w.mu.Lock()
	w.err = err
	w.remaining = remaining
	w.mu.Unlock()
}

func (w *injectablePendingFinColdIndex) nextListErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil || w.remaining == 0 {
		return nil
	}
	if w.remaining > 0 {
		w.remaining--
	}
	return w.err
}

func (w *injectablePendingFinColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	w.listCalls.Add(1)
	if err := w.nextListErr(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	return w.ColdIndex.ListColdPendingFinalizes(opts, maxValid, aborted)
}

func (w *injectablePendingFinColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	w.scopeCalls.Add(1)
	if err := w.nextListErr(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	res, err := w.ColdIndex.ListColdPendingFinalizesByScope(opts, maxValid, aborted)
	w.scopePhys.Add(int64(res.PhysicalKeysExamined))
	return res, err
}

// TestColdRunEviction_ColdFinalizeFairnessUnderSustainedResidentArrivals verifies
// that an older cold pending finalize restored from a checkpoint in Pebble 'f'
// is materialized and claimed within a bounded number of acks under sustained
// resident finalize arrivals into a 1-slot finalize pool.
func TestColdRunEviction_ColdFinalizeFairnessUnderSustainedResidentArrivals(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(8101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cq.Close() })

	ll1 := NewLocalLog()
	pebIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "/coldidx-fairness",
		FS:  vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pebIdx.Close() })

	slotBytes := finalizeArenaAllocBytes()
	tbl1, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  ll1,
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            pebIdx,
		FinalizePoolMaxBytes: 1 * slotBytes,
	})
	require.NoError(t, err)
	ll1.BindTable(tbl1)
	t.Cleanup(func() { _ = tbl1.Close() })

	nowMS := clk.NowMS()
	pinPtr := makeColdRunPtr(8101, 1)
	coldPtr := makeColdRunPtr(8101, 2)
	resPtr := makeColdRunPtr(8101, 3)
	finPtr := queue.FinalizePointer(pinPtr.Scope)

	pinGID := makeColdRunGID(nowMS, 1)
	coldGID := makeColdRunGID(nowMS, 2)
	enqueueAndArmFOERun(t, ctx, tbl1, pinPtr, "pin-job", pinGID, nowMS, nowMS+60_000, false, [16]byte{})
	require.NoError(t, tbl1.CancelPointer(ctx, pinPtr))
	enqueueAndArmFOERun(t, ctx, tbl1, coldPtr, "cold-job", coldGID, nowMS, nowMS+60_000, false, [16]byte{})
	require.NoError(t, tbl1.CancelPointer(ctx, coldPtr))

	// Spill coldGID to ColdIndex 'f' and capture a durable checkpoint.
	tbl1.coldGateMu.Lock()
	spilled, err := tbl1.spillPendingFinalizesUnderColdGateLocked(0)
	tbl1.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, 1, spilled)
	require.Equal(t, int64(1), tbl1.evictedPendingFinCount.Load())

	ckptLSN := tbl1.Stats().CommittedLSN
	ckpt, wrote, err := tbl1.SpillAndCheckpoint(ctx, ckptLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.NoError(t, tbl1.Close())

	// Restore into a fresh Table with a 1-slot finalize pool and ReadyHub observer.
	hub := NewReadyHub(clk, 64, 4)
	t.Cleanup(hub.Close)
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  ll1,
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            pebIdx,
		FinalizePoolMaxBytes: 1 * slotBytes,
		Observer:             hub,
	})
	require.NoError(t, err)
	ll1.BindTable(tbl2)
	t.Cleanup(func() { _ = tbl2.Close() })
	require.NoError(t, tbl2.RestoreFromCheckpoint(ckpt))
	require.Equal(t, int64(1), tbl2.evictedPendingFinCount.Load())

	// Run 32 consecutive resident finalize arrivals + claims + acks into the
	// 1-slot finalize pool without pausing arrivals. The older cold finalize
	// must materialize and claim within a bounded number of acks.
	coldClaimedAt := -1
	for i := 0; i < 32; i++ {
		resGID := makeColdRunGID(nowMS, uint64(100+i))
		enqueueAndArmFOERun(t, ctx, tbl2, resPtr, fmt.Sprintf("res-%d", i), resGID, nowMS, nowMS, false, [16]byte{})
		// Complete the normal job via Claim+Ack so a resident finalize job arrives continuously.
		normCl, nErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    resPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "norm-worker",
		})
		require.NoError(t, nErr)
		require.Len(t, normCl.Items, 1)
		require.NoError(t, tbl2.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: normCl.Items[0].ItemIDHash,
			LeaseToken: normCl.Items[0].LeaseToken,
			ClientID:   "norm-worker",
		}))

		cl, cErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "fin-worker",
		})
		require.NoError(t, cErr)
		require.Len(t, cl.Items, 1)
		if cl.Items[0].GroupID == coldGID {
			coldClaimedAt = i
		}
		require.NoError(t, tbl2.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			ClientID:   "fin-worker",
		}))
		if coldClaimedAt >= 0 {
			break
		}
	}
	require.GreaterOrEqual(t, coldClaimedAt, 0, "older cold pending finalize starved across 32 resident arrivals")
	require.LessOrEqual(t, coldClaimedAt, maxDRAMFinStreakWhenColdPending+2, "cold pending finalize must materialize within fairness streak bound")
	require.Zero(t, tbl2.evictedPendingFinCount.Load())
	require.NoError(t, tbl2.VerifyRunTrackerInvariants())
}

// TestColdRunEviction_ColdIndexCorruptionSurfacedOnFinalizeClaimAndMaint verifies
// that ErrColdIndexCorrupt is propagated from ClaimBatch, RunClaimWork, and
// MaintainCold, latched into Table.LastColdFatalError / Shard.UnhealthyError,
// and that transient ErrColdIndexDraining is bounded without latching fatal health.
func TestColdRunEviction_ColdIndexCorruptionSurfacedOnFinalizeClaimAndMaint(t *testing.T) {
	ctx := context.Background()

	setupShardWithOneColdFinalize := func(t *testing.T) (*Shard, *Table, *ReadyHub, *injectablePendingFinColdIndex, *sim.SimClock, queue.PointerKey, [16]byte) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC))
		dir := t.TempDir()
		walFS := sim.NewSimFS(sim.NewRand(8201))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir: filepath.Join(dir, "coldidx"),
			FS:  vfs.Default,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawIdx.Close() })
		inj := &injectablePendingFinColdIndex{ColdIndex: rawIdx}
		hub := NewReadyHub(clk, 64, 4)
		t.Cleanup(hub.Close)

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:              1,
			VShard:               1,
			WAL:                  w,
			Clock:                clk,
			ColdIndex:            inj,
			Observer:             hub,
			FinalizePoolMaxBytes: 1 * finalizeArenaAllocBytes(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sh.Close() })

		tbl := sh.Table()
		nowMS := clk.NowMS()
		pinPtr := makeColdRunPtr(8201, 1)
		coldPtr := makeColdRunPtr(8201, 2)
		finPtr := queue.FinalizePointer(pinPtr.Scope)
		pinGID := makeColdRunGID(nowMS, 1)
		coldGID := makeColdRunGID(nowMS, 2)

		enqueueAndArmFOERun(t, ctx, tbl, pinPtr, "pin", pinGID, nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, pinPtr))
		enqueueAndArmFOERun(t, ctx, tbl, coldPtr, "cold", coldGID, nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, coldPtr))

		tbl.coldGateMu.Lock()
		spilled, sErr := tbl.spillPendingFinalizesUnderColdGateLocked(0)
		tbl.coldGateMu.Unlock()
		require.NoError(t, sErr)
		require.Equal(t, 1, spilled)
		require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())

		// Claim and ack the pinned hot slot so the single due finalize lives only on disk.
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "setup",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.Equal(t, pinGID, cl.Items[0].GroupID)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			ClientID:   "setup",
		}))
		require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())
		require.True(t, tbl.HasMaterializablePendingFinalizes())
		return sh, tbl, hub, inj, clk, finPtr, coldGID
	}

	t.Run("permanent_corrupt_error_surfaces_and_latches_health", func(t *testing.T) {
		sh, tbl, hub, inj, clk, finPtr, coldGID := setupShardWithOneColdFinalize(t)
		deps := ClaimWorkDeps{
			Clock:                             clk,
			Hub:                               hub,
			WithTable:                         sh.WithTable,
			HasMaterializablePendingFinalizes: sh.HasMaterializablePendingFinalizes,
			FenceCh:                           sh.FenceCh(),
		}

		corruptErr := fmt.Errorf("%w: injected pending-finalize corruption", ErrColdIndexCorrupt)
		inj.setListErr(corruptErr, -1)

		// 1. ClaimBatch MUST return ErrColdIndexCorrupt (never empty nil).
		cbResp, cbErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c1",
		})
		require.ErrorIs(t, cbErr, ErrColdIndexCorrupt)
		require.Empty(t, cbResp.Items)

		// 2. RunClaimWork MUST return ErrColdIndexCorrupt (never empty nil).
		cwResp, cwErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    50 * time.Millisecond,
			ClientID:   "w1",
		})
		require.ErrorIs(t, cwErr, ErrColdIndexCorrupt)
		require.Empty(t, cwResp.Items)

		// 3. MaintainCold MUST return ErrColdIndexCorrupt and latch fatal health.
		_, mErr := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.ErrorIs(t, mErr, ErrColdIndexCorrupt)
		require.ErrorIs(t, tbl.LastColdFatalError(), ErrColdIndexCorrupt)
		require.ErrorIs(t, tbl.LastColdIdxFatalError(), ErrColdIndexCorrupt)
		require.ErrorIs(t, sh.UnhealthyError(), ErrColdIndexCorrupt)

		// 4. Fatal storage corruption permanently latches UnhealthyError until
		// snapshot install: clearing the injected fault must NOT silently
		// unlatch health or allow new mutations, while the pending finalize
		// record itself remains intact in cold storage.
		inj.setListErr(nil, 0)
		require.ErrorIs(t, sh.UnhealthyError(), ErrColdIndexCorrupt)
		require.True(t, tbl.HasMaterializablePendingFinalizes())
		_, latchedErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c2",
		})
		require.ErrorIs(t, latchedErr, ErrColdIndexCorrupt)

		// Verify on a clean shard with a transient non-corrupt fault that
		// clearing the fault allows ClaimBatch to return the exact 1 item.
		_, tbl2, _, inj2, _, finPtr2, coldGID2 := setupShardWithOneColdFinalize(t)
		inj2.setListErr(ErrColdIndexDraining, 1)
		_, drErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr2,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c2-draining",
		})
		require.ErrorIs(t, drErr, ErrColdIndexDraining)
		okResp, okErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr2,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c2-ok",
		})
		require.NoError(t, okErr)
		require.Len(t, okResp.Items, 1)
		require.Equal(t, coldGID2, okResp.Items[0].GroupID)
		_ = coldGID
	})

	t.Run("transient_draining_retries_and_bounds_failures_without_fatal_health", func(t *testing.T) {
		// Short burst of ErrColdIndexDraining (< bound) recovers in RunClaimWork.
		sh1, tbl1, hub1, inj1, clk1, _, coldGID1 := setupShardWithOneColdFinalize(t)
		deps1 := ClaimWorkDeps{
			Clock:                             clk1,
			Hub:                               hub1,
			WithTable:                         sh1.WithTable,
			HasMaterializablePendingFinalizes: sh1.HasMaterializablePendingFinalizes,
			FenceCh:                           sh1.FenceCh(),
		}
		inj1.setListErr(ErrColdIndexDraining, 2)

		doneAdv := make(chan struct{})
		go func() {
			for {
				select {
				case <-doneAdv:
					return
				case <-time.After(2 * time.Millisecond):
					clk1.Advance(15 * time.Millisecond)
				}
			}
		}()
		cwResp, cwErr := RunClaimWork(ctx, deps1, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    500 * time.Millisecond,
			ClientID:   "w-retry",
		})
		close(doneAdv)
		require.NoError(t, cwErr)
		require.Len(t, cwResp.Items, 1)
		require.Equal(t, coldGID1, cwResp.Items[0].GroupID)
		require.NoError(t, tbl1.LastColdFatalError())
		require.NoError(t, sh1.UnhealthyError())

		// Persistent ErrColdIndexDraining is bounded cleanly in both ClaimBatch and RunClaimWork.
		sh2, tbl2, hub2, inj2, clk2, finPtr2, _ := setupShardWithOneColdFinalize(t)
		deps2 := ClaimWorkDeps{
			Clock:                             clk2,
			Hub:                               hub2,
			WithTable:                         sh2.WithTable,
			HasMaterializablePendingFinalizes: sh2.HasMaterializablePendingFinalizes,
			FenceCh:                           sh2.FenceCh(),
		}
		inj2.setListErr(ErrColdIndexDraining, -1)

		_, cbErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr2,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "c-drain",
		})
		require.ErrorIs(t, cbErr, ErrColdIndexDraining)
		require.NoError(t, tbl2.LastColdFatalError())
		require.NoError(t, sh2.UnhealthyError())

		doneAdv2 := make(chan struct{})
		go func() {
			for {
				select {
				case <-doneAdv2:
					return
				case <-time.After(2 * time.Millisecond):
					clk2.Advance(15 * time.Millisecond)
				}
			}
		}()
		beforeCalls := inj2.listCalls.Load()
		_, cwErr2 := RunClaimWork(ctx, deps2, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    5 * time.Second,
			ClientID:   "w-drain",
		})
		close(doneAdv2)
		require.ErrorIs(t, cwErr2, ErrColdIndexDraining)
		require.LessOrEqual(t, inj2.listCalls.Load()-beforeCalls, int64(8), "persistent transient errors must terminate after bounded retries")
		require.NoError(t, tbl2.LastColdFatalError())
		require.NoError(t, sh2.UnhealthyError())
	})
}

// TestColdRunEviction_MidKeyScanExactKeyInvalidation verifies that concurrent
// unrelated 'f' spills and retirements do not reset a mid-key epoch cursor on
// a deep aborted stack, while mutating the unfinished key itself rewinds cleanly
// without skipping or resurrecting it.
func TestColdRunEviction_MidKeyScanExactKeyInvalidation(t *testing.T) {
	ctx := context.Background()

	stackAbortedOnKey := func(t *testing.T, tbl *Table, k ColdPendingFinalize, count uint64) {
		t.Helper()
		pebIdx := tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex.(*PebbleColdIndex)
		tbl.coldGateMu.Lock()
		startEp := tbl.maxStagedEpoch + 1
		endEp := startEp + count - 1
		tbl.maxStagedEpoch = endEp
		b := pebIdx.db.NewBatch()
		var keyBuf [coldIdxPendingFinKeyLen]byte
		var valBuf [coldIdxPendingFinLiveValLen]byte
		delVal := encodeColdIdxPendingFinVal(&valBuf, nil, true)
		for ep := startEp; ep <= endEp; ep++ {
			encodeColdIdxPendingFinKey(&keyBuf, k.EnqueueLSN, k.GroupID, ep)
			require.NoError(t, b.Set(keyBuf[:], delVal, nil))
		}
		err := b.Commit(pebble.NoSync)
		_ = b.Close()
		if err != nil {
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
		}
		tbl.coldIdxMetaMu.Lock()
		nextAb := append(append([]EpochRange(nil), tbl.rawColdIdxAborted...), EpochRange{From: startEp, To: endEp})
		tbl.rawColdIdxAborted = coalesceEpochRanges(nextAb)
		tbl.rebuildColdIdxViewLocked()
		tbl.coldIdxMetaMu.Unlock()
		tbl.coldGateMu.Unlock()
	}

	t.Run("unrelated_f_spills_and_retirements_preserve_mid_key_cursor", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
			o.FinalizePoolMaxBytes = 2 * finalizeArenaAllocBytes()
		})
		nowMS := clk.NowMS()
		ptr1 := makeColdRunPtr(8301, 1)
		ptr2 := makeColdRunPtr(8302, 1)
		finPtr1 := queue.FinalizePointer(ptr1.Scope)

		for i := 0; i < 4; i++ {
			enqueueAndArmFOERun(t, ctx, tbl, ptr1, fmt.Sprintf("j-%d", i), makeColdRunGID(nowMS, uint64(i+1)), nowMS, nowMS+60_000, false, [16]byte{})
		}
		require.NoError(t, tbl.CancelPointer(ctx, ptr1))
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
		require.Equal(t, int64(2), tbl.evictedPendingFinCount.Load())

		tbl.coldGateMu.Lock()
		view := tbl.coldRunWriteViewLocked()
		listRes, err := tbl.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, view.MaxValidEpoch, view.Aborted)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.Len(t, listRes.Entries, 2)
		k1 := listRes.Entries[0]
		k2 := listRes.Entries[1]

		stackAbortedOnKey(t, tbl, k1, MaxColdFinalizeScanPhysicalKeys+500)

		// Free 1 finalize slot.
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr1, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "c"})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "c"}))

		// Call 1 stops mid-key on k1.
		n1, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
		require.NoError(t, err)
		require.Equal(t, 0, n1)
		require.True(t, tbl.coldPendingFinCursor.hasEpochCursor)
		require.Equal(t, k1.GroupID, tbl.coldPendingFinCursor.afterGroupID)

		// Interleave an unrelated pending-finalize spill (k3) AND an unrelated
		// retirement (hydrating k2) between call 1 and call 2.
		for i := 0; i < 2; i++ {
			enqueueAndArmFOERun(t, ctx, tbl, ptr2, fmt.Sprintf("u-%d", i), makeColdRunGID(nowMS, uint64(100+i)), nowMS, nowMS+60_000, false, [16]byte{})
		}
		require.NoError(t, tbl.CancelPointer(ctx, ptr2))
		tbl.coldGateMu.Lock()
		spilled, sErr := tbl.spillPendingFinalizesUnderColdGateLocked(0)
		tbl.coldGateMu.Unlock()
		require.NoError(t, sErr)
		require.GreaterOrEqual(t, spilled, 1)

		tbl.coldGateMu.Lock()
		hyd, hErr := tbl.hydrateColdRunsUnderColdGateLocked(nil, []queue.ItemKey{queue.FinalizeItemKey(k2.GroupID)})
		tbl.coldGateMu.Unlock()
		require.NoError(t, hErr)
		require.GreaterOrEqual(t, hyd, 1)

		// Mid-key cursor on k1 must NOT be marked mutated.
		tbl.coldGateMu.Lock()
		require.False(t, tbl.coldPendingFinCursor.currentKeyMutated)
		tbl.coldGateMu.Unlock()

		// Ensure at least one finalize pool slot is free after the interleaved
		// ptr2 cancel and k2 hydration (which may have occupied the freed slot).
		for tbl.arena.FinalizeAvailableBytes() < finalizeArenaAllocBytes() {
			for _, fp := range []queue.PointerKey{queue.FinalizePointer(ptr2.Scope), finPtr1} {
				clFree, fErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: fp, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "c"})
				require.NoError(t, fErr)
				if len(clFree.Items) > 0 {
					require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clFree.Items[0].ItemIDHash, LeaseToken: clFree.Items[0].LeaseToken, ClientID: "c"}))
					break
				}
			}
		}

		// Call 2 must finish k1 in exactly 2 total calls!
		n2, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
		require.NoError(t, err)
		require.Equal(t, 1, n2)

		maxV, ab := tbl.coldIdxReadState()
		_, k1StillCold, err := tbl.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(k1.GroupID), maxV, ab)
		require.NoError(t, err)
		require.False(t, k1StillCold, "k1 must materialize in call 2 despite interleaved unrelated 'f' writes/retirements")
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})

	t.Run("target_key_mutation_rewinds_cleanly_without_skip_or_resurrection", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
			o.FinalizePoolMaxBytes = 2 * finalizeArenaAllocBytes()
		})
		nowMS := clk.NowMS()
		ptr1 := makeColdRunPtr(8305, 1)
		finPtr1 := queue.FinalizePointer(ptr1.Scope)

		for i := 0; i < 4; i++ {
			enqueueAndArmFOERun(t, ctx, tbl, ptr1, fmt.Sprintf("t-%d", i), makeColdRunGID(nowMS, uint64(i+1)), nowMS, nowMS+60_000, false, [16]byte{})
		}
		require.NoError(t, tbl.CancelPointer(ctx, ptr1))
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
		require.Equal(t, int64(2), tbl.evictedPendingFinCount.Load())

		tbl.coldGateMu.Lock()
		view := tbl.coldRunWriteViewLocked()
		listRes, err := tbl.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{Limit: 10}, view.MaxValidEpoch, view.Aborted)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.Len(t, listRes.Entries, 2)
		k1 := listRes.Entries[0]
		k2 := listRes.Entries[1]

		stackAbortedOnKey(t, tbl, k1, MaxColdFinalizeScanPhysicalKeys+500)

		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr1, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "c"})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "c"}))

		n1, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
		require.NoError(t, err)
		require.Equal(t, 0, n1)
		require.True(t, tbl.coldPendingFinCursor.hasEpochCursor)
		require.Equal(t, k1.GroupID, tbl.coldPendingFinCursor.afterGroupID)

		// Mutate k1 itself by hydrating/retiring k1 while mid-key.
		tbl.coldGateMu.Lock()
		hyd, hErr := tbl.hydrateColdRunsUnderColdGateLocked(nil, []queue.ItemKey{queue.FinalizeItemKey(k1.GroupID)})
		require.NoError(t, hErr)
		require.GreaterOrEqual(t, hyd, 1)
		require.True(t, tbl.coldPendingFinCursor.currentKeyMutated)
		tbl.coldGateMu.Unlock()

		// Subsequent call rewinds cleanly: k1's retirement tombstone is respected
		// (not resurrected) and k2 materializes cleanly.
		n2, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
		require.NoError(t, err)
		require.Equal(t, 1, n2)

		maxV, ab := tbl.coldIdxReadState()
		_, k1StillCold, err := tbl.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(k1.GroupID), maxV, ab)
		require.NoError(t, err)
		require.False(t, k1StillCold)
		_, k2StillCold, err := tbl.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(k2.GroupID), maxV, ab)
		require.NoError(t, err)
		require.False(t, k2StillCold)
		require.True(t, tbl.pendingFinalizes.Has(k1.GroupID), "k1 must remain hydrated in DRAM pendingFinalizes")
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// TestColdRunEviction_ScopeIndexedFinalizePeekBoundsScanAcrossBackends verifies
// that PeekPointer(FinalizePointer(scope), MaxItems: 1) uses the scope-indexed
// 'x' key family with O(1) physical key reads for both unrelated and matching
// scopes across MemColdIndex, PebbleMemFS, and PebbleDisk, including scrub and
// snapshot install/restore.
func TestColdRunEviction_ScopeIndexedFinalizePeekBoundsScanAcrossBackends(t *testing.T) {
	ctx := context.Background()
	backends := []struct {
		name string
		kind coldRunTestBackend
	}{
		{"MemColdIndex", coldRunBackendMem},
		{"PebbleMemFS", coldRunBackendPebbleMemFS},
		{"PebbleDisk", coldRunBackendPebbleDisk},
	}

	for _, bc := range backends {
		t.Run(bc.name, func(t *testing.T) {
			tbl, _, clk, _, _ := newColdRunTestTable(t, bc.kind, func(o *TableOptions) {
				o.FinalizePoolMaxBytes = 1 * finalizeArenaAllocBytes()
			})
			rawIdx := tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex
			probe := &injectablePendingFinColdIndex{ColdIndex: rawIdx}
			tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex = probe

			nowMS := clk.NowMS()
			matchingScope := makeTestRunScope(10, 20, 30, 1)
			unrelatedScope := makeTestRunScope(10, 20, 30, 9999)
			// Same L4 as matchingScope but different L3 to verify L1..L3 filtering!
			sameL4OtherL3 := queue.ScopePath{L1: matchingScope.L1, L2: matchingScope.L2, L3: makeColdRunGID(nowMS, 77777), L4: matchingScope.L4}

			// Seed 4,096 cold pending finalizes across 64 other scopes + 1 in matchingScope
			// + 1 in sameL4OtherL3 using valid WriteSpillBatch batches so Pebble SSTs + Bloom
			// filters are populated realistically.
			const numOther = 4096
			const batchSize = 256
			var ep uint64 = 1
			var lsn uint64 = 100

			writeBatch := func(runs []ColdRunMeta, pfs []ColdPendingFinalize) {
				tbl.coldGateMu.Lock()
				view := tbl.coldRunWriteViewLocked()
				ep = tbl.allocStagedEpochLocked()
				require.NoError(t, rawIdx.WriteSpillBatch(ep, ColdSpillBatch{
					RunView:          view,
					Runs:             runs,
					PendingFinalizes: pfs,
				}))
				tbl.publishStagedEpochLocked(ep)
				tbl.evictedRunCount.Add(int64(len(runs)))
				tbl.evictedPendingFinCount.Add(int64(len(pfs)))
				tbl.coldGateMu.Unlock()
			}

			for base := 0; base < numOther; base += batchSize {
				n := min(batchSize, numOther-base)
				runs := make([]ColdRunMeta, n)
				pfs := make([]ColdPendingFinalize, n)
				for i := 0; i < n; i++ {
					idx := base + i
					sc := makeTestRunScope(10, 20, 30, uint64(100+(idx%64)))
					gid := makeColdRunGID(nowMS, uint64(10_000+idx))
					lsn++
					runs[i] = ColdRunMeta{
						GroupID:         gid,
						Scope:           sc,
						FinalizeOnEmpty: true,
						Finalizing:      true,
						PendingFinalize: true,
						PendingFinLSN:   lsn,
					}
					pfs[i] = ColdPendingFinalize{
						EnqueueLSN: lsn,
						GroupID:    gid,
						Scope:      sc,
						AtMS:       nowMS + int64(idx),
					}
				}
				writeBatch(runs, pfs)
			}

			// Add 1 entry in sameL4OtherL3 (earlier LSN) and 1 entry in matchingScope.
			lsn++
			otherL3GID := makeColdRunGID(nowMS, 500_001)
			lsn++
			matchGID := makeColdRunGID(nowMS, 500_002)
			writeBatch(
				[]ColdRunMeta{
					{GroupID: otherL3GID, Scope: sameL4OtherL3, FinalizeOnEmpty: true, Finalizing: true, PendingFinalize: true, PendingFinLSN: lsn - 1},
					{GroupID: matchGID, Scope: matchingScope, FinalizeOnEmpty: true, Finalizing: true, PendingFinalize: true, PendingFinLSN: lsn},
				},
				[]ColdPendingFinalize{
					{EnqueueLSN: lsn - 1, GroupID: otherL3GID, Scope: sameL4OtherL3, AtMS: nowMS + 10},
					{EnqueueLSN: lsn, GroupID: matchGID, Scope: matchingScope, AtMS: nowMS + 20},
				},
			)
			require.NoError(t, rawIdx.Flush(ctx))

			// 1. Unrelated scope peek MUST examine 0 physical keys and NEVER call shard-wide ListColdPendingFinalizes.
			probe.listCalls.Store(0)
			probe.scopeCalls.Store(0)
			probe.scopePhys.Store(0)
			unrelatedItems, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
				Pointer:  queue.FinalizePointer(unrelatedScope),
				MaxItems: 1,
			})
			require.NoError(t, err)
			require.Empty(t, unrelatedItems)
			require.Zero(t, probe.listCalls.Load(), "PeekPointer(FinalizePointer) must not fall back to shard-wide 'f' scan")
			require.Equal(t, int64(1), probe.scopeCalls.Load())
			require.Zero(t, probe.scopePhys.Load(), "unrelated scope peek must examine 0 physical keys via 'x' prefix Bloom filter")

			// 2. Matching scope peek MUST return exact matchGID while examining <= 4 physical keys (even with same-L4 different-L3 entry).
			probe.listCalls.Store(0)
			probe.scopeCalls.Store(0)
			probe.scopePhys.Store(0)
			matchItems, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
				Pointer:  queue.FinalizePointer(matchingScope),
				MaxItems: 1,
			})
			require.NoError(t, err)
			require.Len(t, matchItems, 1)
			require.Equal(t, matchGID, matchItems[0].GroupID)
			require.Equal(t, queue.FinalizeItemKey(matchGID), matchItems[0].ItemIDHash)
			require.Zero(t, probe.listCalls.Load())
			require.LessOrEqual(t, probe.scopePhys.Load(), int64(4))

			// 3. Even when matchingScope itself has 4,096 entries, MaxItems: 1 examines <= 4 physical keys.
			bulkScope := makeTestRunScope(10, 20, 30, 555)
			var firstBulkGID [16]byte
			for base := 0; base < numOther; base += batchSize {
				n := min(batchSize, numOther-base)
				runs := make([]ColdRunMeta, n)
				pfs := make([]ColdPendingFinalize, n)
				for i := 0; i < n; i++ {
					idx := base + i
					gid := makeColdRunGID(nowMS, uint64(900_000+idx))
					if idx == 0 {
						firstBulkGID = gid
					}
					lsn++
					runs[i] = ColdRunMeta{
						GroupID:         gid,
						Scope:           bulkScope,
						FinalizeOnEmpty: true,
						Finalizing:      true,
						PendingFinalize: true,
						PendingFinLSN:   lsn,
					}
					pfs[i] = ColdPendingFinalize{
						EnqueueLSN: lsn,
						GroupID:    gid,
						Scope:      bulkScope,
						AtMS:       nowMS + int64(idx),
					}
				}
				writeBatch(runs, pfs)
			}
			require.NoError(t, rawIdx.Flush(ctx))

			probe.listCalls.Store(0)
			probe.scopeCalls.Store(0)
			probe.scopePhys.Store(0)
			bulkItems, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
				Pointer:  queue.FinalizePointer(bulkScope),
				MaxItems: 1,
			})
			require.NoError(t, err)
			require.Len(t, bulkItems, 1)
			require.Equal(t, firstBulkGID, bulkItems[0].GroupID)
			require.Zero(t, probe.listCalls.Load())
			require.LessOrEqual(t, probe.scopePhys.Load(), int64(4))

			// 4. Verify snapshot pin -> install preserves 'x' index and scrub reclaims retired 'x' entries.
			pinID, files, unpin, err := rawIdx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer unpin()

			var dstIdx ColdIndex
			switch bc.kind {
			case coldRunBackendMem:
				dstIdx = NewMemColdIndex()
			case coldRunBackendPebbleMemFS:
				d, oErr := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/dst-memfs", FS: vfs.NewMem()})
				require.NoError(t, oErr)
				dstIdx = d
			case coldRunBackendPebbleDisk:
				d, oErr := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: filepath.Join(t.TempDir(), "dst-disk"), FS: vfs.Default})
				require.NoError(t, oErr)
				dstIdx = d
			}
			t.Cleanup(func() { _ = dstIdx.Close() })

			require.NoError(t, dstIdx.WipeForInstall())
			buf := make([]byte, 64<<10)
			for _, f := range files {
				var off int64
				for off < f.Size {
					n, rErr := rawIdx.ReadSnapshotChunkForPin(pinID, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, dstIdx.WriteSnapshotChunk(f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) || n == 0 {
						break
					}
				}
				require.NoError(t, dstIdx.FinalizeSnapshotFile(f.Name, f.Checksum))
			}
			require.NoError(t, dstIdx.CommitSnapshotInstall())

			maxV, ab := tbl.coldIdxReadState()
			snapRes, err := dstIdx.ListColdPendingFinalizesByScope(ColdPendingFinalizeScopeListOptions{
				Scope: matchingScope,
				Limit: 10,
			}, maxV, ab)
			require.NoError(t, err)
			require.Len(t, snapRes.Entries, 1)
			require.Equal(t, matchGID, snapRes.Entries[0].GroupID)

			// Retire both matchGID and otherL3GID (under matchingScope.L4) in dstIdx
			// and run ScrubStepWithPtrMeta to completion.
			retEp := maxV + 1
			matchRun, ok, err := dstIdx.GetColdRun(matchGID, maxV, ab)
			require.NoError(t, err)
			require.True(t, ok)
			otherL3Run, ok, err := dstIdx.GetColdRun(otherL3GID, maxV, ab)
			require.NoError(t, err)
			require.True(t, ok)
			otherL3Res, err := dstIdx.ListColdPendingFinalizesByScope(ColdPendingFinalizeScopeListOptions{
				Scope: sameL4OtherL3,
				Limit: 10,
			}, maxV, ab)
			require.NoError(t, err)
			require.Len(t, otherL3Res.Entries, 1)
			require.NoError(t, dstIdx.WriteSpillBatch(retEp, ColdSpillBatch{
				RunView:    ColdMVCCView{MaxValidEpoch: maxV, Aborted: ab},
				RetireRuns: []ColdRunMeta{matchRun, otherL3Run},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{
					{
						EnqueueLSN: snapRes.Entries[0].EnqueueLSN,
						GroupID:    matchGID,
						ScopeL4:    matchingScope.L4,
					},
					{
						EnqueueLSN: otherL3Res.Entries[0].EnqueueLSN,
						GroupID:    otherL3GID,
						ScopeL4:    sameL4OtherL3.L4,
					},
				},
			}))
			afterRet, err := dstIdx.ListColdPendingFinalizesByScope(ColdPendingFinalizeScopeListOptions{
				Scope: matchingScope,
				Limit: 10,
			}, retEp, ab)
			require.NoError(t, err)
			require.Empty(t, afterRet.Entries)

			var scrubCur ColdIndexScrubCursor
			for steps := 0; steps < 2000; steps++ {
				st, sErr := dstIdx.ScrubStepWithPtrMeta(ctx, &scrubCur, 512, retEp, ab, func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool {
					return false
				})
				require.NoError(t, sErr)
				if st.Done {
					break
				}
			}
			afterScrub, err := dstIdx.ListColdPendingFinalizesByScope(ColdPendingFinalizeScopeListOptions{
				Scope: matchingScope,
				Limit: 10,
			}, retEp, ab)
			require.NoError(t, err)
			require.Empty(t, afterScrub.Entries)
			require.Zero(t, afterScrub.PhysicalKeysExamined, "scrub must physically delete retired 'x' versions")
		})
	}
}

// the checkpoint sweep over 50,000 ineligible runs never keeps
// runs.mu read-locked for more than coldRunSampleMaxSlotsPerLock slots per lock
// acquisition while still traversing all 50,000 slots and evicting eligible runs.
func TestColdRunEviction_CheckpointEvictionBoundsRunTrackerRLockChunks(t *testing.T) {
	tbl, _, clk, _, _ := newColdRunTestTable(t, coldRunBackendMem, func(o *TableOptions) {
		o.ColdRunEvictBatchSize = 256
	})
	nowMS := clk.NowMS()
	ptr := makeColdRunPtr(8501, 1)
	ptrHash := ptr.PointerHash()

	const numIneligible = 50_000
	const numEligible = 8

	// Populate 50,000 ineligible runs (finalizing runs are skipped by sampleEvictableRunRefs)
	// followed by 8 eligible cold-only runs at the tail of the slab.
	for i := 0; i < numIneligible; i++ {
		gid := makeColdRunGID(nowMS, uint64(i+1))
		itemKey := queue.HashItemID([]byte(fmt.Sprintf("inelig-%d", i)))
		tbl.runs.OnConfirmFinalizeOnEmpty(gid, ptr.Scope, ptrHash, itemKey)
		toFin := tbl.runs.OnItemRemoved(itemKey)
		require.Len(t, toFin, 1)
	}
	for i := 0; i < numEligible; i++ {
		gid := makeColdRunGID(nowMS, uint64(numIneligible+i+1))
		itemKey := queue.HashItemID([]byte(fmt.Sprintf("elig-%d", i)))
		tbl.runs.OnConfirmFinalizeOnEmpty(gid, ptr.Scope, ptrHash, itemKey)
	}
	require.Equal(t, uint32(numIneligible+numEligible), tbl.runs.runActive)

	var (
		chunkCount      int
		maxChunkScanned int
		totalScanned    int
	)
	tbl.runs.evictSampleChunkHook = func(scanned int) {
		chunkCount++
		totalScanned += scanned
		if scanned > maxChunkScanned {
			maxChunkScanned = scanned
		}
	}
	defer func() { tbl.runs.evictSampleChunkHook = nil }()

	tbl.coldGateMu.Lock()
	evicted, err := tbl.evictEligibleColdRunsUnderColdGateLocked(0)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, numEligible, evicted, "checkpoint sweep must traverse past 50,000 ineligible runs and evict eligible tail runs")
	require.LessOrEqual(t, maxChunkScanned, coldRunSampleMaxSlotsPerLock, "no single runs.mu.RLock() acquisition may scan more than coldRunSampleMaxSlotsPerLock slots")
	require.GreaterOrEqual(t, chunkCount, numIneligible/coldRunSampleMaxSlotsPerLock)
	require.GreaterOrEqual(t, totalScanned, numIneligible+numEligible)
	require.NoError(t, tbl.runs.VerifyInvariants())
}

func setupColdFinalizeShard(t *testing.T, poolSlots int64, numCold int, coldAtDeltaMS int64) (*Shard, *Table, *ReadyHub, *injectablePendingFinColdIndex, *sim.SimClock, queue.PointerKey, [][16]byte) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC))
	dir := t.TempDir()
	walFS := sim.NewSimFS(sim.NewRand(8601))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: filepath.Join(dir, "coldidx"),
		FS:  vfs.Default,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawIdx.Close() })
	inj := &injectablePendingFinColdIndex{ColdIndex: rawIdx}
	hub := NewReadyHub(clk, 64, 4)
	t.Cleanup(hub.Close)

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:              1,
		VShard:               1,
		WAL:                  w,
		Clock:                clk,
		ColdIndex:            inj,
		Observer:             hub,
		FinalizePoolMaxBytes: poolSlots * finalizeArenaAllocBytes(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })

	tbl := sh.Table()
	nowMS := clk.NowMS()
	scopePtr := makeColdRunPtr(8601, 1)
	finPtr := queue.FinalizePointer(scopePtr.Scope)

	pinPtr := makeColdRunPtr(8601, 2)
	for i := int64(0); i < poolSlots; i++ {
		pinGID := makeColdRunGID(nowMS, uint64(1+i))
		enqueueAndArmFOERun(t, ctx, tbl, pinPtr, fmt.Sprintf("pin-%d", i), pinGID, nowMS, nowMS+60_000, false, [16]byte{})
	}
	require.NoError(t, tbl.CancelPointer(ctx, pinPtr))

	coldGIDs := make([][16]byte, numCold)
	for i := 0; i < numCold; i++ {
		gid := makeColdRunGID(nowMS, uint64(1000+i))
		coldGIDs[i] = gid
		p := makeColdRunPtr(8601, uint64(10+i))
		enqueueAndArmFOERun(t, ctx, tbl, p, fmt.Sprintf("cold-%d", i), gid, nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, p))
	}

	if coldAtDeltaMS != 0 {
		tbl.cmu.Lock()
		tbl.pendingFinalizes.mu.Lock()
		for n := tbl.pendingFinalizes.head; n != nil; n = n.next {
			n.entry.AtMS = nowMS + coldAtDeltaMS
		}
		tbl.pendingFinalizes.mu.Unlock()
		tbl.cmu.Unlock()
	}

	tbl.coldGateMu.Lock()
	spilled, sErr := tbl.spillPendingFinalizesUnderColdGateLocked(0)
	tbl.coldGateMu.Unlock()
	require.NoError(t, sErr)
	require.Equal(t, numCold, spilled)
	require.Equal(t, int64(numCold), tbl.evictedPendingFinCount.Load())

	cl, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    finPtr,
		MaxItems:   int(poolSlots),
		LeaseTTLMS: 10_000,
		ClientID:   "setup",
	})
	require.NoError(t, cErr)
	require.Len(t, cl.Items, int(poolSlots))
	for _, it := range cl.Items {
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			ClientID:   "setup",
		}))
	}
	require.Equal(t, int64(numCold), tbl.evictedPendingFinCount.Load())
	require.Equal(t, poolSlots*finalizeArenaAllocBytes(), tbl.arena.FinalizeAvailableBytes())
	return sh, tbl, hub, inj, clk, finPtr, coldGIDs
}

// TestColdRunEviction_ScopeIndexedFinalizePeekPaginationAndOrderAcrossBackends
// verifies that 'x' orders pending finalizes by (ScopeL4, AtMS, FinalizeItemKey,
// EnqueueLSN) so paginated PeekPointer over same-AtMS and out-of-order-AtMS cold
// finalizes returns complete, strictly ordered pages with direct cursor seeks
// across MemColdIndex, PebbleMemFS, and PebbleDisk.
func TestColdRunEviction_ScopeIndexedFinalizePeekPaginationAndOrderAcrossBackends(t *testing.T) {
	ctx := context.Background()
	backends := []struct {
		name string
		kind coldRunTestBackend
	}{
		{"MemColdIndex", coldRunBackendMem},
		{"PebbleMemFS", coldRunBackendPebbleMemFS},
		{"PebbleDisk", coldRunBackendPebbleDisk},
	}

	for _, bc := range backends {
		t.Run(bc.name, func(t *testing.T) {
			tbl, _, clk, _, _ := newColdRunTestTable(t, bc.kind, func(o *TableOptions) {
				o.FinalizePoolMaxBytes = 1 * finalizeArenaAllocBytes()
			})
			rawIdx := tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex
			probe := &injectablePendingFinColdIndex{ColdIndex: rawIdx}
			tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex = probe

			nowMS := clk.NowMS()
			sc := makeTestRunScope(11, 22, 33, 44)
			finPtr := queue.FinalizePointer(sc)

			// Seed 20 cold pending finalizes at identical AtMS with monotonic EnqueueLSN.
			const numSameAtMS = 20
			runs := make([]ColdRunMeta, numSameAtMS)
			pfs := make([]ColdPendingFinalize, numSameAtMS)
			for i := 0; i < numSameAtMS; i++ {
				gid := makeColdRunGID(nowMS, uint64(500+i))
				lsn := uint64(100 + i)
				runs[i] = ColdRunMeta{
					GroupID:         gid,
					Scope:           sc,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   lsn,
				}
				pfs[i] = ColdPendingFinalize{
					EnqueueLSN: lsn,
					GroupID:    gid,
					Scope:      sc,
					AtMS:       nowMS + 1000,
				}
			}
			tbl.coldGateMu.Lock()
			view := tbl.coldRunWriteViewLocked()
			ep1 := tbl.allocStagedEpochLocked()
			require.NoError(t, rawIdx.WriteSpillBatch(ep1, ColdSpillBatch{
				RunView:          view,
				Runs:             runs,
				PendingFinalizes: pfs,
			}))
			tbl.publishStagedEpochLocked(ep1)
			tbl.evictedRunCount.Add(int64(len(runs)))
			tbl.evictedPendingFinCount.Add(int64(len(pfs)))
			tbl.coldGateMu.Unlock()

			// Paginate in pages of 3 using (AfterAtMS, AfterItemIDHash) cursor.
			seen := make(map[[16]byte]bool, numSameAtMS)
			var (
				hasCursor bool
				afterAtMS int64
				afterHash queue.ItemKey
			)
			for page := 0; page < 20; page++ {
				probe.scopePhys.Store(0)
				items, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
					Pointer:         finPtr,
					MaxItems:        3,
					HasAfterCursor:  hasCursor,
					AfterAtMS:       afterAtMS,
					AfterItemIDHash: afterHash,
				})
				require.NoError(t, err)
				if len(items) == 0 {
					break
				}
				// Direct cursor seek bounds per-page physical key reads to O(pageSize).
				require.LessOrEqual(t, probe.scopePhys.Load(), int64(6))
				for i, it := range items {
					require.False(t, seen[it.GroupID], "duplicate item returned across pages")
					seen[it.GroupID] = true
					if i > 0 {
						prev := items[i-1]
						require.True(t, prev.AtMS < it.AtMS || (prev.AtMS == it.AtMS && prev.ItemIDHash.Less(it.ItemIDHash)))
					}
				}
				last := items[len(items)-1]
				hasCursor = true
				afterAtMS = last.AtMS
				afterHash = last.ItemIDHash
			}
			require.Len(t, seen, numSameAtMS, "paginated PeekPointer must return all same-AtMS cold pending finalizes")

			// Add an entry with a LATER EnqueueLSN but EARLIER AtMS than the 20 entries above.
			earlyGID := makeColdRunGID(nowMS, 9999)
			earlyLSN := uint64(500)
			tbl.coldGateMu.Lock()
			view2 := tbl.coldRunWriteViewLocked()
			ep2 := tbl.allocStagedEpochLocked()
			require.NoError(t, rawIdx.WriteSpillBatch(ep2, ColdSpillBatch{
				RunView: view2,
				Runs: []ColdRunMeta{{
					GroupID:         earlyGID,
					Scope:           sc,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   earlyLSN,
				}},
				PendingFinalizes: []ColdPendingFinalize{{
					EnqueueLSN: earlyLSN,
					GroupID:    earlyGID,
					Scope:      sc,
					AtMS:       nowMS + 100,
				}},
			}))
			tbl.publishStagedEpochLocked(ep2)
			tbl.evictedRunCount.Add(1)
			tbl.evictedPendingFinCount.Add(1)
			tbl.coldGateMu.Unlock()

			probe.scopePhys.Store(0)
			first, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
				Pointer:  finPtr,
				MaxItems: 1,
			})
			require.NoError(t, err)
			require.Len(t, first, 1)
			require.Equal(t, earlyGID, first[0].GroupID)
			require.Equal(t, nowMS+100, first[0].AtMS)
			require.LessOrEqual(t, probe.scopePhys.Load(), int64(4))

			// Retire and DeleteRunKeys with omitted ScopeL4/AtMS (derived from 'k') must purge 'x'.
			tbl.coldGateMu.Lock()
			view3 := tbl.coldRunWriteViewLocked()
			earlyRun, ok, gErr := rawIdx.GetColdRun(earlyGID, view3.MaxValidEpoch, view3.Aborted)
			require.NoError(t, gErr)
			require.True(t, ok)
			ep3 := tbl.allocStagedEpochLocked()
			require.NoError(t, rawIdx.WriteSpillBatch(ep3, ColdSpillBatch{
				RunView:                view3,
				RetireRuns:             []ColdRunMeta{earlyRun},
				RetirePendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: earlyLSN, GroupID: earlyGID}},
			}))
			tbl.publishStagedEpochLocked(ep3)
			tbl.evictedRunCount.Add(-1)
			tbl.evictedPendingFinCount.Add(-1)
			require.NoError(t, rawIdx.DeleteRunKeys(ep3, ColdRunDeleteKeys{
				Runs:             [][16]byte{earlyGID},
				PendingFinalizes: []ColdPendingFinalizeKey{{EnqueueLSN: earlyLSN, GroupID: earlyGID}},
			}))
			tbl.coldGateMu.Unlock()

			afterPurge, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
				Pointer:  finPtr,
				MaxItems: 1,
			})
			require.NoError(t, err)
			require.Len(t, afterPurge, 1)
			require.Equal(t, nowMS+1000, afterPurge[0].AtMS)
		})
	}
}

// TestColdRunEviction_CancelPointerAndBulkCancelRespectReservedColdFinalizeSlot
// verifies that CancelPointer and BulkCancel honor the reserved 1-slot finalize
// pool for cold pending finalizes even while partialApplyLSN is active, preventing
// sustained cancel arrivals from starving cold pending finalizes.
func TestColdRunEviction_CancelPointerAndBulkCancelRespectReservedColdFinalizeSlot(t *testing.T) {
	ctx := context.Background()
	slotBytes := finalizeArenaAllocBytes()

	t.Run("CancelPointer_preserves_reserved_slot", func(t *testing.T) {
		_, tbl, _, _, clk, _, _ := setupColdFinalizeShard(t, 1, 1, 0)
		nowMS := clk.NowMS()
		tbl.dramFinMaterializeStreak.Store(maxDRAMFinStreakWhenColdPending)
		require.True(t, tbl.shouldReserveFinalizeSlotForCold())

		p := makeColdRunPtr(8601, 201)
		gid := makeColdRunGID(nowMS, 2001)
		enqueueAndArmFOERun(t, ctx, tbl, p, "cancel-res", gid, nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, p))
		require.Equal(t, slotBytes, tbl.arena.FinalizeAvailableBytes())
		require.True(t, tbl.pendingFinalizes.Has(gid))
		require.Zero(t, tbl.hotFinCount.Load())
	})

	t.Run("BulkCancel_preserves_reserved_slot", func(t *testing.T) {
		_, tbl, _, _, clk, _, _ := setupColdFinalizeShard(t, 1, 1, 0)
		nowMS := clk.NowMS()
		tbl.dramFinMaterializeStreak.Store(maxDRAMFinStreakWhenColdPending)
		require.True(t, tbl.shouldReserveFinalizeSlotForCold())

		p := makeColdRunPtr(8601, 202)
		gid := makeColdRunGID(nowMS, 2002)
		enqueueAndArmFOERun(t, ctx, tbl, p, "bulk-res", gid, nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: p.Scope.L4,
			StartMS:    0,
			EndMS:      nowMS + 120_000,
		}))
		require.Equal(t, slotBytes, tbl.arena.FinalizeAvailableBytes())
		require.True(t, tbl.pendingFinalizes.Has(gid))
		require.Zero(t, tbl.hotFinCount.Load())
	})

	t.Run("Sustained_CancelPointer_drains_cold_finalize", func(t *testing.T) {
		_, tbl, _, _, clk, finPtr, coldGIDs := setupColdFinalizeShard(t, 1, 1, 0)
		nowMS := clk.NowMS()
		coldClaimed := 0
		for i := 0; i < 32; i++ {
			p := makeColdRunPtr(8601, uint64(300+i))
			gid := makeColdRunGID(nowMS, uint64(3000+i))
			enqueueAndArmFOERun(t, ctx, tbl, p, fmt.Sprintf("sc-%d", i), gid, nowMS, nowMS+60_000, false, [16]byte{})
			require.NoError(t, tbl.CancelPointer(ctx, p))

			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    finPtr,
				MaxItems:   1,
				LeaseTTLMS: 10_000,
				ClientID:   "fw",
			})
			require.NoError(t, err)
			require.Len(t, cl.Items, 1)
			if cl.Items[0].GroupID == coldGIDs[0] {
				coldClaimed++
			}
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
				ClientID:   "fw",
			}))
		}
		require.Equal(t, 1, coldClaimed)
		require.Zero(t, tbl.evictedPendingFinCount.Load())
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// TestColdRunEviction_AntiStarvationTriggersAfterFutureColdFillsPool verifies
// that when a future-scheduled cold pending finalize fills the last finalize
// pool slot during MaterializePendingFinalizes, anti-starvation still runs and
// materializes a waiting due DRAM pending finalize immediately.
func TestColdRunEviction_AntiStarvationTriggersAfterFutureColdFillsPool(t *testing.T) {
	ctx := context.Background()

	enqueueDueDRAM := func(t *testing.T, tbl *Table, nowMS int64, seq uint64) [16]byte {
		t.Helper()
		tbl.dramFinMaterializeStreak.Store(maxDRAMFinStreakWhenColdPending)
		p := makeColdRunPtr(8601, 400+seq)
		gid := makeColdRunGID(nowMS, 4000+seq)
		enqueueAndArmFOERun(t, ctx, tbl, p, fmt.Sprintf("due-dram-%d", seq), gid, nowMS, nowMS, false, [16]byte{})
		ncl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    p,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "nw",
		})
		require.NoError(t, err)
		require.Len(t, ncl.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: ncl.Items[0].ItemIDHash,
			LeaseToken: ncl.Items[0].LeaseToken,
			ClientID:   "nw",
		}))
		require.True(t, tbl.pendingFinalizes.Has(gid))
		return gid
	}

	t.Run("RunClaimWork_MaxWait0_with_far_future_L0_cold_and_due_DRAM", func(t *testing.T) {
		sh, tbl, hub, _, clk, _, _ := setupColdFinalizeShard(t, 1, 2, 3_600_000)
		dueGID := enqueueDueDRAM(t, tbl, clk.NowMS(), 1)

		deps := ClaimWorkDeps{
			Clock:                             clk,
			Hub:                               hub,
			WithTable:                         sh.WithTable,
			HasMaterializablePendingFinalizes: sh.HasMaterializablePendingFinalizes,
			FenceCh:                           sh.FenceCh(),
		}
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    0,
			ClientID:   "fw",
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, dueGID, resp.Items[0].GroupID)
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})

	t.Run("ClaimBatch_with_near_future_hot_cold_and_due_DRAM", func(t *testing.T) {
		_, tbl, _, _, clk, finPtr, _ := setupColdFinalizeShard(t, 1, 1, 60_000)
		dueGID := enqueueDueDRAM(t, tbl, clk.NowMS(), 2)

		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			ClientID:   "fw",
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, dueGID, resp.Items[0].GroupID)
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// TestColdRunEviction_PeekPointerLatchesFatalColdIndexErrors verifies that
// fatal ColdIndex read errors during PeekPointer latch Table.LastColdFatalError,
// Table.LastColdIdxFatalError, and Shard.UnhealthyError, while transient
// ErrColdIndexDraining does not latch fatal shard health.
func TestColdRunEviction_PeekPointerLatchesFatalColdIndexErrors(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		err   error
		fatal bool
	}{
		{"ErrColdIndexCorrupt", fmt.Errorf("%w: injected", ErrColdIndexCorrupt), true},
		{"DiskIOError", errors.New("disk I/O error"), true},
		{"ErrColdIndexDraining", ErrColdIndexDraining, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh, tbl, _, inj, _, finPtr, _ := setupColdFinalizeShard(t, 1, 1, 0)
			inj.setListErr(tc.err, -1)
			_, pErr := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: finPtr, MaxItems: 10})
			require.ErrorIs(t, pErr, tc.err)
			if tc.fatal {
				require.ErrorIs(t, tbl.LastColdFatalError(), tc.err)
				require.ErrorIs(t, tbl.LastColdIdxFatalError(), tc.err)
				require.ErrorIs(t, sh.UnhealthyError(), tc.err)
			} else {
				require.NoError(t, tbl.LastColdFatalError())
				require.NoError(t, tbl.LastColdIdxFatalError())
				require.NoError(t, sh.UnhealthyError())
			}
		})
	}
}

// TestColdRunEviction_ClaimBatchSurfacesDrainingErrorWhenFutureFinalizePinsPool
// verifies that ClaimBatch(FinalizePointer) surfaces transient ErrColdIndexDraining
// when a future finalize pins the pool (backlog > 0, due == 0) and a cold pending
// finalize cannot be checked for anti-starvation.
func TestColdRunEviction_ClaimBatchSurfacesDrainingErrorWhenFutureFinalizePinsPool(t *testing.T) {
	ctx := context.Background()
	sh, tbl, _, inj, clk, finPtr, _ := setupColdFinalizeShard(t, 1, 1, 0)
	nowMS := clk.NowMS()

	pFut := makeColdRunPtr(8601, 501)
	futGID := makeColdRunGID(nowMS, 5001)
	enqueueAndArmFOERun(t, ctx, tbl, pFut, "fut-pin", futGID, nowMS, nowMS+60_000, false, [16]byte{})
	require.NoError(t, tbl.CancelPointer(ctx, pFut))
	require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: queue.FinalizeItemKey(futGID),
		HasAtMS:    true,
		NewAtMS:    nowMS + 3_600_000,
	}))
	require.Equal(t, int64(1), tbl.l0FinCount.Load())

	inj.setListErr(ErrColdIndexDraining, -1)
	_, cbErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    finPtr,
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "c",
	})
	require.ErrorIs(t, cbErr, ErrColdIndexDraining)
	require.NoError(t, tbl.LastColdFatalError())
	require.NoError(t, sh.UnhealthyError())
}

// TestColdRunEviction_EvictSweepClampsBudgetOnMidSweepCompactShrink verifies
// that evictEligibleColdRunsUnderColdGateLocked clamps its remaining slot scan
// budget when CompactIfSparse shrinks the run slab mid-sweep.
func TestColdRunEviction_EvictSweepClampsBudgetOnMidSweepCompactShrink(t *testing.T) {
	for _, batchSize := range []int{0, 256} {
		for _, keepRemaining := range []int{0, 1, 10} {
			t.Run(fmt.Sprintf("batch=%d/keep=%d", batchSize, keepRemaining), func(t *testing.T) {
				tbl, _, clk, _, _ := newColdRunTestTable(t, coldRunBackendMem, func(o *TableOptions) {
					o.ColdRunEvictBatchSize = 256
				})
				nowMS := clk.NowMS()
				ptr := makeColdRunPtr(8602, 1)
				ptrHash := ptr.PointerHash()

				const totalRuns = 50_000
				gids := make([][16]byte, totalRuns)
				for i := 0; i < totalRuns; i++ {
					gid := makeColdRunGID(nowMS, uint64(i+1))
					gids[i] = gid
					ik := queue.HashItemID([]byte(fmt.Sprintf("shrink-%d", i)))
					tbl.runs.OnConfirmFinalizeOnEmpty(gid, ptr.Scope, ptrHash, ik)
					_ = tbl.runs.OnItemRemoved(ik)
				}

				var chunks int
				var shrunk bool
				tbl.runs.evictSampleChunkHook = func(int) {
					chunks++
					if !shrunk {
						shrunk = true
						for i := keepRemaining; i < totalRuns; i++ {
							tbl.runs.OnFinalizeAcked(gids[i])
						}
						tbl.runs.CompactIfSparse()
					}
				}
				defer func() { tbl.runs.evictSampleChunkHook = nil }()

				tbl.coldGateMu.Lock()
				evicted, err := tbl.evictEligibleColdRunsUnderColdGateLocked(batchSize)
				tbl.coldGateMu.Unlock()
				require.NoError(t, err)
				require.Zero(t, evicted)
				if keepRemaining == 0 {
					require.LessOrEqual(t, chunks, 1)
				} else {
					require.LessOrEqual(t, chunks, 2)
				}
				require.NoError(t, tbl.runs.VerifyInvariants())
			})
		}
	}
}

type faultAllMethodsColdIndex struct {
	ColdIndex
	mu        sync.Mutex
	globalErr error
}

func (w *faultAllMethodsColdIndex) setGlobalErr(err error) {
	w.mu.Lock()
	w.globalErr = err
	w.mu.Unlock()
}

func (w *faultAllMethodsColdIndex) checkErr() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.globalErr
}

func (w *faultAllMethodsColdIndex) GetColdRun(groupID [16]byte, maxValid uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	if err := w.checkErr(); err != nil {
		return ColdRunMeta{}, false, err
	}
	return w.ColdIndex.GetColdRun(groupID, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValid uint64, aborted []EpochRange) ([16]byte, bool, error) {
	if err := w.checkErr(); err != nil {
		return [16]byte{}, false, err
	}
	return w.ColdIndex.GetColdSingletonLock(scopeL4, keyHash, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetColdRunByItem(itemKey queue.ItemKey, maxValid uint64, aborted []EpochRange) ([16]byte, bool, error) {
	if err := w.checkErr(); err != nil {
		return [16]byte{}, false, err
	}
	return w.ColdIndex.GetColdRunByItem(itemKey, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	if err := w.checkErr(); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	return w.ColdIndex.GetColdPendingFinalizeByItemKey(itemKey, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValid uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	if err := w.checkErr(); err != nil {
		return ColdRunListAllResult{}, err
	}
	return w.ColdIndex.ListColdRunsAll(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := w.checkErr(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	return w.ColdIndex.ListColdPendingFinalizes(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValid uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := w.checkErr(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	return w.ColdIndex.ListColdPendingFinalizesByScope(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ItemsByGroup(groupID [16]byte, maxValid uint64, aborted []EpochRange) ([]ColdIndexEntry, error) {
	if err := w.checkErr(); err != nil {
		return nil, err
	}
	return w.ColdIndex.ItemsByGroup(groupID, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetItem(itemIDHash queue.ItemKey, maxValid uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	if err := w.checkErr(); err != nil {
		return ColdIndexEntry{}, false, err
	}
	return w.ColdIndex.GetItem(itemIDHash, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValid uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	if err := w.checkErr(); err != nil {
		return nil, err
	}
	return w.ColdIndex.GetItemsBatch(itemKeys, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) GetPointerMeta(scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValid uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	if err := w.checkErr(); err != nil {
		return ColdPointerMeta{}, false, err
	}
	return w.ColdIndex.GetPointerMeta(scopeL4, ptrHash, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ListPointerMetaByScope(opts ColdPointerListOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := w.checkErr(); err != nil {
		return nil, false, err
	}
	return w.ColdIndex.ListPointerMetaByScope(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ListPointerMetaAll(opts ColdPointerListAllOptions, maxValid uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := w.checkErr(); err != nil {
		return nil, false, err
	}
	return w.ColdIndex.ListPointerMetaAll(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValid uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	if err := w.checkErr(); err != nil {
		return ColdReadyScanResult{}, err
	}
	return w.ColdIndex.ScanReadyCandidates(opts, maxValid, aborted)
}

func (w *faultAllMethodsColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	if err := w.checkErr(); err != nil {
		return err
	}
	return w.ColdIndex.DeleteRunKeys(maxSpillEpoch, keys)
}

type restoreBarrierColdIndex struct {
	ColdIndex
	mu           sync.Mutex
	onMaxWritten func()
}

func (b *restoreBarrierColdIndex) setMaxWrittenHook(fn func()) {
	b.mu.Lock()
	b.onMaxWritten = fn
	b.mu.Unlock()
}

func (b *restoreBarrierColdIndex) MaxWrittenEpoch() uint64 {
	b.mu.Lock()
	fn := b.onMaxWritten
	b.mu.Unlock()
	if fn != nil {
		fn()
	}
	return b.ColdIndex.MaxWrittenEpoch()
}

// TestColdRunEviction_PeekZeroL4FinalizeDoesNotPoisonHealth verifies that
// invalid-argument errors are never treated as fatal storage failures and that
// PeekPointer(FinalizePointer(zero L4)) serves DRAM pending finalizes cleanly
// without calling ColdIndex or latching fatal shard health.
func TestColdRunEviction_PeekZeroL4FinalizeDoesNotPoisonHealth(t *testing.T) {
	require.False(t, isFatalColdStorageErr(ErrColdIndexInvalidArg))
	require.False(t, isFatalColdStorageErr(fmt.Errorf("wrapped: %w", ErrColdIndexInvalidArg)))
	require.False(t, isFatalColdStorageErr(queue.ErrInvalidArg))

	ctx := context.Background()
	sh, tbl, _, _, _, _, _ := setupColdFinalizeShard(t, 1, 2, 0)
	require.Greater(t, tbl.evictedPendingFinCount.Load(), int64(0))

	items, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{
		Pointer:  queue.FinalizePointer(queue.ScopePath{}),
		MaxItems: 10,
	})
	require.NoError(t, err)
	require.Empty(t, items)
	require.NoError(t, tbl.LastColdFatalError())
	require.NoError(t, tbl.LastColdIdxFatalError())
	require.NoError(t, sh.UnhealthyError())
}

// TestColdRunEviction_FatalColdIndexErrorsSurfaceAndLatchAcrossAllPaths verifies
// that permanent ColdIndex failures (ErrColdIndexCorrupt, EIO) are never masked
// as transient read errors and latch Table.LastColdFatalError /
// Table.LastColdIdxFatalError / Shard.UnhealthyError across all read,
// diagnostic, WAL apply, and delete paths, while ErrColdIndexDraining does not.
func TestColdRunEviction_FatalColdIndexErrorsSurfaceAndLatchAcrossAllPaths(t *testing.T) {
	ctx := context.Background()

	setupShard := func(t *testing.T) (*Shard, *Table, *faultAllMethodsColdIndex, *sim.SimClock, queue.PointerKey, queue.PointerKey, [16]byte, [16]byte, [16]byte, queue.ItemKey) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
		dir := t.TempDir()
		walFS := sim.NewSimFS(sim.NewRand(8701))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		coldFS := sim.NewSimFS(sim.NewRand(8702))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cq.Close() })

		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir: filepath.Join(dir, "coldidx"),
			FS:  vfs.Default,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawIdx.Close() })
		faultIdx := &faultAllMethodsColdIndex{ColdIndex: rawIdx}
		hub := NewReadyHub(clk, 64, 4)
		t.Cleanup(hub.Close)

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:              1,
			VShard:               1,
			WAL:                  w,
			Clock:                clk,
			Cold:                 cq,
			ColdIndex:            faultIdx,
			Observer:             hub,
			FinalizePoolMaxBytes: 1 * finalizeArenaAllocBytes(),
			MaxKHot:              1,
			MinKHot:              0,
			AllowZeroMinKHot:     true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sh.Close() })

		tbl := sh.Table()
		nowMS := clk.NowMS()

		runPtr := makeColdRunPtr(8701, 1)
		coldRunGID := makeColdRunGID(nowMS, 10)
		var sglKey [16]byte
		sglKey[0] = 0xAA
		coldItemKey := enqueueAndArmFOERun(t, ctx, tbl, runPtr, "cold-sgl-job", coldRunGID, nowMS, nowMS+5_000, true, sglKey)

		pinPtr := makeColdRunPtr(8701, 2)
		pinGID := makeColdRunGID(nowMS, 11)
		enqueueAndArmFOERun(t, ctx, tbl, pinPtr, "pin-job", pinGID, nowMS, nowMS+5_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, pinPtr))

		finSrcPtr := makeColdRunPtr(8701, 3)
		coldFinGID := makeColdRunGID(nowMS, 12)
		enqueueAndArmFOERun(t, ctx, tbl, finSrcPtr, "fin-src", coldFinGID, nowMS, nowMS+5_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, finSrcPtr))

		lsn := tbl.Stats().CommittedLSN
		tbl.SetPersistedCommitLSN(lsn)
		require.NoError(t, tbl.spillPointerUpTo(runPtr, 0, lsn))
		require.NoError(t, tbl.spillFutureUpTo(lsn))
		tbl.coldGateMu.Lock()
		_, evErr := tbl.evictEligibleColdRunsUnderColdGateLocked(0)
		_, spErr := tbl.spillPendingFinalizesUnderColdGateLocked(0)
		_, ptrErr := tbl.evictEligibleColdPointersUnderColdGateLocked(0)
		tbl.coldGateMu.Unlock()
		require.NoError(t, evErr)
		require.NoError(t, spErr)
		require.NoError(t, ptrErr)

		finPtr := queue.FinalizePointer(runPtr.Scope)
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "s"})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "s"}))

		return sh, tbl, faultIdx, clk, runPtr, finPtr, coldRunGID, coldFinGID, sglKey, coldItemKey
	}

	cases := []struct {
		label     string
		err       error
		wantFatal bool
	}{
		{"ErrColdIndexCorrupt", fmt.Errorf("%w: injected", ErrColdIndexCorrupt), true},
		{"EIO", fmt.Errorf("disk read: %w", syscall.EIO), true},
		{"ErrColdIndexDraining", ErrColdIndexDraining, false},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			checks := []struct {
				name      string
				expectErr bool
				fn        func(tbl *Table, clk *sim.SimClock, runPtr, finPtr queue.PointerKey, coldRunGID, coldFinGID, sglKey [16]byte, coldItemKey queue.ItemKey) error
			}{
				{
					"GetSingletonRunID", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, sglKey [16]byte, _ queue.ItemKey) error {
						_, _, err := tbl.GetSingletonRunID(runPtr.Scope.L4, sglKey)
						return err
					},
				},
				{
					"InspectRunErr", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, coldRunGID, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.InspectRunErr(runPtr.Scope.L4, coldRunGID)
						return err
					},
				},
				{
					"InspectRun", false,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, coldRunGID, _, _ [16]byte, _ queue.ItemKey) error {
						_ = tbl.InspectRun(runPtr.Scope.L4, coldRunGID)
						return nil
					},
				},
				{
					"InspectTrackedRun", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, coldRunGID, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.InspectTrackedRun(runPtr.Scope.L4, coldRunGID)
						return err
					},
				},
				{
					"SingletonSnapshotErr", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.SingletonSnapshotErr()
						return err
					},
				},
				{
					"SingletonSnapshot", false,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_ = tbl.SingletonSnapshot()
						return nil
					},
				},
				{
					"RunTrackerSnapshotErr", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.RunTrackerSnapshotErr()
						return err
					},
				},
				{
					"RunTrackerSnapshot", false,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_ = tbl.RunTrackerSnapshot()
						return nil
					},
				},
				{
					"VerifyRunTrackerInvariants", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						return tbl.VerifyRunTrackerInvariants()
					},
				},
				{
					"GetItem_coldPendingFin", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, coldFinGID, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.GetItem(ctx, queue.FinalizeItemKey(coldFinGID))
						return err
					},
				},
				{
					"GetItem_coldNormalItem", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, coldItemKey queue.ItemKey) error {
						_, err := tbl.GetItem(ctx, coldItemKey)
						return err
					},
				},
				{
					"InspectBucketErr", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, _, err := tbl.InspectBucketErr(runPtr)
						return err
					},
				},
				{
					"InspectBucket", false,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, _ = tbl.InspectBucket(runPtr)
						return nil
					},
				},
				{
					"ItemsByGroup_coldRun", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, coldRunGID, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.ItemsByGroup(ctx, coldRunGID)
						return err
					},
				},
				{
					"ItemsByGroup_coldFin", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, coldFinGID, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.ItemsByGroup(ctx, coldFinGID)
						return err
					},
				},
				{
					"ScopeStatsErr", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.ScopeStatsErr(runPtr.Scope, 4)
						return err
					},
				},
				{
					"ListPointersErr", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.ListPointersErr(runPtr.Scope, 4)
						return err
					},
				},
				{
					"ReadyPointersErr", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						_, err := tbl.ReadyPointersErr()
						return err
					},
				},
				{
					"Enqueue", true,
					func(tbl *Table, clk *sim.SimClock, runPtr, _ queue.PointerKey, _, _, sglKey [16]byte, _ queue.ItemKey) error {
						_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
							Pointer:          runPtr,
							ItemID:           []byte("sgl-probe"),
							GroupID:          makeColdRunGID(clk.NowMS(), 999),
							AtMS:             clk.NowMS(),
							Payload:          []byte("p"),
							HasSingletonKey:  true,
							TrackSingleton:   true,
							SingletonKeyHash: sglKey,
						})
						return err
					},
				},
				{
					"ValidateCommitLeaseWithCold", true,
					func(tbl *Table, clk *sim.SimClock, runPtr, _ queue.PointerKey, _, _, sglKey [16]byte, _ queue.ItemKey) error {
						return tbl.validateCommitLeaseWithCold(queue.HashItemID([]byte("ack-x")), [16]byte{}, []Mutation{{
							Op:               OpEnqueue,
							Pointer:          runPtr,
							GroupID:          makeColdRunGID(clk.NowMS(), 888),
							HasSingletonKey:  true,
							TrackSingleton:   true,
							SingletonKeyHash: sglKey,
						}})
					},
				},
				{
					"CancelPointer_WideCancel", true,
					func(tbl *Table, _ *sim.SimClock, runPtr, _ queue.PointerKey, _, _, _ [16]byte, _ queue.ItemKey) error {
						return tbl.CancelPointer(ctx, runPtr)
					},
				},
				{
					"DrainPendingRunIdxDeletes", true,
					func(tbl *Table, _ *sim.SimClock, _, _ queue.PointerKey, coldRunGID, _, _ [16]byte, _ queue.ItemKey) error {
						tbl.coldGateMu.Lock()
						tbl.recordPendingRunIdxDeletesLocked(1, ColdRunDeleteKeys{Runs: [][16]byte{coldRunGID}})
						tbl.drainPendingRunIdxDeletesUpToLocked(100)
						tbl.coldGateMu.Unlock()
						return tbl.LastColdIdxError()
					},
				},
			}

			for _, ch := range checks {
				t.Run(ch.name, func(t *testing.T) {
					sh, tbl, faultIdx, clk, runPtr, finPtr, coldRunGID, coldFinGID, sglKey, coldItemKey := setupShard(t)
					faultIdx.setGlobalErr(tc.err)
					err := ch.fn(tbl, clk, runPtr, finPtr, coldRunGID, coldFinGID, sglKey, coldItemKey)
					if ch.expectErr {
						require.ErrorIs(t, err, tc.err)
					}
					if tc.wantFatal {
						require.False(t, errors.Is(err, errTransientColdIdxRead), "fatal error must not be wrapped as transient")
						require.ErrorIs(t, tbl.LastColdFatalError(), tc.err)
						require.ErrorIs(t, tbl.LastColdIdxFatalError(), tc.err)
						require.ErrorIs(t, sh.UnhealthyError(), tc.err)
					} else {
						require.NoError(t, tbl.LastColdFatalError())
						require.NoError(t, tbl.LastColdIdxFatalError())
						require.NoError(t, sh.UnhealthyError())
					}
				})
			}
		})
	}
}

// TestColdRunEviction_RestoreFromCheckpointFencesAllReaders verifies that
// RestoreFromCheckpoint keeps ptrOwnerSeq and runOwnerSeq odd across the full
// DRAM clear-and-reinstall window so concurrent readers block until restore
// finishes rather than observing cleared state.
func TestColdRunEviction_RestoreFromCheckpointFencesAllReaders(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(8703))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer cq.Close()

	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/restore-fence", FS: vfs.NewMem()})
	require.NoError(t, err)
	defer rawIdx.Close()
	bIdx := &restoreBarrierColdIndex{ColdIndex: rawIdx}

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  ll,
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            bIdx,
		FinalizePoolMaxBytes: 1 * finalizeArenaAllocBytes(),
		MaxKHot:              4,
		MinKHot:              0,
		AllowZeroMinKHot:     true,
	})
	require.NoError(t, err)
	ll.BindTable(tbl)
	defer tbl.Close()

	nowMS := clk.NowMS()
	hotPtr := makeColdRunPtr(8703, 1)
	coldPtr := makeColdRunPtr(8703, 2)
	pinPtr := makeColdRunPtr(8703, 3)
	coldFinSrcPtr := makeColdRunPtr(8703, 4)

	hotGID := makeColdRunGID(nowMS, 1)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         hotPtr,
		ItemID:          []byte("hot-item"),
		GroupID:         hotGID,
		AtMS:            nowMS,
		Payload:         []byte("hot"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)

	coldGID := makeColdRunGID(nowMS, 2)
	enqueueAndArmFOERun(t, ctx, tbl, coldPtr, "cold-item", coldGID, nowMS, nowMS+5_000, false, [16]byte{})

	pinGID := makeColdRunGID(nowMS, 3)
	enqueueAndArmFOERun(t, ctx, tbl, pinPtr, "pin", pinGID, nowMS, nowMS+5_000, false, [16]byte{})
	require.NoError(t, tbl.CancelPointer(ctx, pinPtr))

	coldFinGID := makeColdRunGID(nowMS, 4)
	enqueueAndArmFOERun(t, ctx, tbl, coldFinSrcPtr, "cold-fin", coldFinGID, nowMS, nowMS+5_000, false, [16]byte{})
	require.NoError(t, tbl.CancelPointer(ctx, coldFinSrcPtr))

	lsn := max(ll.LastLSN(), tbl.lastLSN.Load())
	tbl.SetPersistedCommitLSN(lsn)
	require.NoError(t, tbl.spillPointerUpTo(coldPtr, 0, lsn))
	require.NoError(t, tbl.spillFutureUpTo(lsn))
	tbl.coldGateMu.Lock()
	_, err = tbl.evictEligibleColdRunsUnderColdGateLocked(0)
	require.NoError(t, err)
	_, err = tbl.spillPendingFinalizesUnderColdGateLocked(0)
	require.NoError(t, err)
	tbl.coldGateMu.Unlock()

	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)

	paused := make(chan struct{})
	release := make(chan struct{})
	var fired atomic.Bool
	bIdx.setMaxWrittenHook(func() {
		if fired.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	})

	restoreDone := make(chan error, 1)
	go func() {
		restoreDone <- tbl.RestoreFromCheckpoint(ckpt)
	}()
	<-paused

	type readerCheck struct {
		name string
		fn   func() error
	}
	readers := []readerCheck{
		{
			"PeekPointer_normal",
			func() error {
				items, rErr := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: hotPtr, MaxItems: 10})
				if rErr != nil || len(items) != 1 {
					return fmt.Errorf("len=%d err=%v", len(items), rErr)
				}
				return nil
			},
		},
		{
			"InspectBucket",
			func() error {
				b, ok := tbl.InspectBucket(hotPtr)
				if !ok || b.Depth == 0 {
					return fmt.Errorf("ok=%v depth=%d", ok, b.Depth)
				}
				return nil
			},
		},
		{
			"InspectBucketErr",
			func() error {
				b, ok, rErr := tbl.InspectBucketErr(hotPtr)
				if rErr != nil || !ok || b.Depth == 0 {
					return fmt.Errorf("ok=%v depth=%d err=%v", ok, b.Depth, rErr)
				}
				return nil
			},
		},
		{
			"ScopeStatsErr",
			func() error {
				s, rErr := tbl.ScopeStatsErr(hotPtr.Scope, 4)
				if rErr != nil || s.PointerCount == 0 {
					return fmt.Errorf("ptrs=%d err=%v", s.PointerCount, rErr)
				}
				return nil
			},
		},
		{
			"ListPointersErr",
			func() error {
				ps, rErr := tbl.ListPointersErr(hotPtr.Scope, 4)
				if rErr != nil || len(ps) == 0 {
					return fmt.Errorf("len=%d err=%v", len(ps), rErr)
				}
				return nil
			},
		},
		{
			"ReadyPointersErr",
			func() error {
				rp, rErr := tbl.ReadyPointersErr()
				if rErr != nil || len(rp) == 0 {
					return fmt.Errorf("len=%d err=%v", len(rp), rErr)
				}
				return nil
			},
		},
		{
			"PendingFinalizeCount",
			func() error {
				if c := tbl.PendingFinalizeCount(); c == 0 {
					return fmt.Errorf("count=%d", c)
				}
				return nil
			},
		},
		{
			"ColdRunCounts",
			func() error {
				er, ef := tbl.ColdRunCounts()
				if er == 0 || ef == 0 {
					return fmt.Errorf("evRuns=%d evPendFin=%d", er, ef)
				}
				return nil
			},
		},
	}

	type doneMsg struct {
		name string
		err  error
	}
	doneCh := make(chan doneMsg, len(readers))
	for _, rc := range readers {
		rc := rc
		go func() {
			doneCh <- doneMsg{name: rc.name, err: rc.fn()}
		}()
	}

	// While restore is paused, no reader may return early with torn state.
	select {
	case msg := <-doneCh:
		close(release)
		<-restoreDone
		t.Fatalf("reader %s returned early mid-restore (err=%v)", msg.name, msg.err)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-restoreDone)
	bIdx.setMaxWrittenHook(nil)

	for range readers {
		msg := <-doneCh
		require.NoError(t, msg.err, "reader %s observed torn state", msg.name)
	}
}

// TestColdRunEviction_SingletonSnapshotNilWhenEmptyWithEvictedRuns verifies
// that SingletonSnapshotErr returns nil (not a non-nil empty slice) when
// evicted runs exist in ColdIndex without any active singleton locks, matching
// the hot-only representation.
func TestColdRunEviction_SingletonSnapshotNilWhenEmptyWithEvictedRuns(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	nowMS := clk.NowMS()
	ptr := makeColdRunPtr(8704, 1)
	gid := makeColdRunGID(nowMS, 1)
	enqueueAndArmFOERun(t, ctx, tbl, ptr, "foe-no-sgl", gid, nowMS, nowMS+5_000, false, [16]byte{})
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load())

	ss, err := tbl.SingletonSnapshotErr()
	require.NoError(t, err)
	require.Nil(t, ss)
}
