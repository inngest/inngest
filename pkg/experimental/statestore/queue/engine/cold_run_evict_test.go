package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

type coldRunTestBackend string

const (
	coldRunBackendPebbleDisk  coldRunTestBackend = "PebbleDisk"
	coldRunBackendPebbleMemFS coldRunTestBackend = "PebbleMemFS"
	coldRunBackendMem         coldRunTestBackend = "MemColdIndex"
)

func openColdRunTestIndex(t *testing.T, backend coldRunTestBackend) ColdIndex {
	t.Helper()
	switch backend {
	case coldRunBackendPebbleDisk:
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           filepath.Join(t.TempDir(), "coldidx"),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	case coldRunBackendPebbleMemFS:
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "coldidx-mem",
			FS:            vfs.NewMem(),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	case coldRunBackendMem:
		idx := NewMemColdIndex()
		t.Cleanup(func() { _ = idx.Close() })
		return idx
	default:
		t.Fatalf("unknown backend %q", backend)
		return nil
	}
}

func newColdRunTestTable(
	t *testing.T,
	backend coldRunTestBackend,
	mutOpts func(*TableOptions),
) (*Table, *LocalLog, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore, *lockAssertingColdIndex) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(777))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cq.Close() })

	rawIdx := openColdRunTestIndex(t, backend)
	wrappedIdx := &lockAssertingColdIndex{ColdIndex: rawIdx}
	ll := NewLocalLog()
	opts := TableOptions{
		VShard:           1,
		Log:              ll,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        wrappedIdx,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
		PoisonOnFree:     true,
	}
	if mutOpts != nil {
		mutOpts(&opts)
	}
	tbl, err := NewTable(opts)
	require.NoError(t, err)
	ll.BindTable(tbl)
	wrappedIdx.tbl = tbl
	wrappedIdx.armed.Store(true)
	t.Cleanup(func() {
		wrappedIdx.armed.Store(false)
		_ = tbl.Close()
		wrappedIdx.mu.Lock()
		errs := append([]string(nil), wrappedIdx.errs...)
		wrappedIdx.mu.Unlock()
		if len(errs) > 0 {
			t.Errorf("lockAssertingColdIndex violations (%d): %v", len(errs), errs[0])
		}
	})
	return tbl, ll, clk, cq, wrappedIdx
}

func makeColdRunGID(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	binary.BigEndian.PutUint64(g[0:8], uint64(tsMS)<<16)
	binary.BigEndian.PutUint64(g[8:16], seq)
	return g
}

func makeColdRunPtr(scopeSeed uint64, ptrID uint64) queue.PointerKey {
	sc := makeFullScope(scopeSeed, 1, 1, scopeSeed+100)
	return makeRunTestPtr(sc, ptrID)
}

func forceSpillAndEvictAllRuns(t *testing.T, tbl *Table, ll *LocalLog, ptrs ...queue.PointerKey) {
	t.Helper()
	lsn := max(ll.LastLSN(), tbl.lastLSN.Load())
	tbl.SetPersistedCommitLSN(lsn)
	for _, p := range ptrs {
		require.NoError(t, tbl.spillPointerUpTo(p, 0, lsn))
	}
	require.NoError(t, tbl.spillFutureUpTo(lsn))
	tbl.coldGateMu.Lock()
	_, err := tbl.evictEligibleColdRunsUnderColdGateLocked(0)
	require.NoError(t, err)
	_, err = tbl.spillPendingFinalizesUnderColdGateLocked(0)
	require.NoError(t, err)
	tbl.coldGateMu.Unlock()
}

// enqueueAndArmFOERun enqueues a FinalizeOnEmpty run (optionally with a
// singleton key), claims it non-provisionally to arm FinalizeOnEmpty in
// runTracker, and requeues it back into ptr so its job can spill to cold.
func enqueueAndArmFOERun(
	t *testing.T,
	ctx context.Context,
	tbl *Table,
	ptr queue.PointerKey,
	itemID string,
	gid [16]byte,
	nowMS int64,
	requeueAtMS int64,
	hasSgl bool,
	sglKey [16]byte,
) queue.ItemKey {
	t.Helper()
	res, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte(itemID),
		GroupID:          gid,
		AtMS:             nowMS,
		Payload:          []byte("p"),
		SingletonKeyHash: sglKey,
		HasSingletonKey:  hasSgl,
		TrackSingleton:   hasSgl,
		FinalizeOnEmpty:  true,
	})
	require.NoError(t, err)
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 5000,
		ClientID:   "arm-foe",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, res.ItemIDHash, cl.Items[0].ItemIDHash)
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: res.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		NewAtMS:    requeueAtMS,
		ClientID:   "arm-foe",
	}))
	return res.ItemIDHash
}

// ============================================================================
// 1. Single-staged-epoch wide-cancel fence under concurrent pointer hydration
//    across PebbleDisk, PebbleMemFS, and MemColdIndex (+ abort & replay).
// ============================================================================

func TestColdRunEviction_WideCancelStagedEpochFenceAcrossBackends(t *testing.T) {
	ctx := context.Background()
	backends := []coldRunTestBackend{
		coldRunBackendPebbleDisk,
		coldRunBackendPebbleMemFS,
		coldRunBackendMem,
	}

	for _, backend := range backends {
		t.Run(string(backend), func(t *testing.T) {
			tbl, ll, clk, _, _ := newColdRunTestTable(t, backend, func(o *TableOptions) {
				o.FinalizePoolMaxBytes = 256
			})

			ptrCancel := makeColdRunPtr(1, 10)
			ptrOther := makeColdRunPtr(2, 20)
			const numRuns = MaxColdCancelBatch + 64

			runGIDs := make([][16]byte, numRuns)
			sglKeys := make([][16]byte, numRuns)
			for i := 0; i < numRuns; i++ {
				gid := makeColdRunGID(clk.NowMS(), uint64(i+1))
				sk := queue.HashSingletonKey(fmt.Sprintf("fence-sgl-%d", i))
				runGIDs[i] = gid
				sglKeys[i] = sk
				enqueueAndArmFOERun(t, ctx, tbl, ptrCancel, fmt.Sprintf("item-%d", i), gid, clk.NowMS(), clk.NowMS()+5000, true, sk)
			}

			// Put an unrelated far-future item on ptrOther so spillFutureUpTo spills
			// it to Cold Wheel and evictEligibleColdPointersUnderColdGateLocked evicts
			// ptrOther; hydrating ptrOther mid-wide-cancel then publishes ep2 > stageEp.
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrOther,
				ItemID:  []byte("other-item"),
				GroupID: makeColdRunGID(clk.NowMS(), 99999),
				AtMS:    clk.NowMS() + 2*3600*1000,
				Payload: []byte("other"),
			})
			require.NoError(t, err)

			forceSpillAndEvictAllRuns(t, tbl, ll, ptrCancel, ptrOther)
			_, wrote, ckErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.NoError(t, ckErr)
			require.True(t, wrote)
			require.GreaterOrEqual(t, tbl.coldEvictedPtrCount.Load(), int64(1), "ptrOther must be evicted to ColdIndex before wide cancel")
			require.Equal(t, int64(numRuns), tbl.evictedRunCount.Load())

			var hookCalls atomic.Int32
			var observedEpochBump atomic.Bool
			var tornErr error
			tbl.wideCancelBetweenChunksHook = func() {
				if hookCalls.Add(1) != 1 {
					return
				}
				epBefore := tbl.currentSpillEpoch.Load()
				stagedEp := tbl.stagedRunCancelEpochLoad()
				if stagedEp == 0 {
					tornErr = fmt.Errorf("expected non-zero stagedRunCancelEpoch between chunks")
					return
				}
				// Unrelated pointer hydration publishes ep2 > stageEp while stageEp is active!
				tbl.coldGateMu.Lock()
				_, hErr := tbl.hydratePointerUnderColdGateLocked(ptrOther)
				tbl.coldGateMu.Unlock()
				if hErr != nil {
					tornErr = fmt.Errorf("unrelated pointer hydration failed: %w", hErr)
					return
				}
				epAfter := tbl.currentSpillEpoch.Load()
				if epAfter <= stagedEp || epAfter <= epBefore {
					tornErr = fmt.Errorf("expected unrelated hydration to publish epAfter > stageEp (before=%d staged=%d after=%d)", epBefore, stagedEp, epAfter)
					return
				}
				observedEpochBump.Store(true)

				// Every run (including chunk 1's already-written runs) MUST still look
				// 100% pre-cancel: singleton held, NormalJobs==1, Finalizing==false!
				for _, idx := range []int{0, 1, MaxColdCancelBatch / 2, numRuns - 1} {
					owner, held, gErr := tbl.GetSingletonRunID(ptrCancel.Scope.L4, sglKeys[idx])
					if gErr != nil || !held || owner != runGIDs[idx] {
						tornErr = fmt.Errorf("torn singleton on run[%d]: held=%v owner=%x err=%v", idx, held, owner, gErr)
						return
					}
					ins, iErr := tbl.InspectRunErr(ptrCancel.Scope.L4, runGIDs[idx])
					if iErr != nil || !ins.Tracked || ins.Finalizing || ins.NormalJobs != 1 || !ins.HasSingleton {
						tornErr = fmt.Errorf("torn InspectRun on run[%d]: %+v err=%v", idx, ins, iErr)
						return
					}
				}
				// MaterializePendingFinalizes MUST NOT see chunk 1's unpublished 'f' entries!
				if mat, mErr := tbl.MaterializePendingFinalizes(16); mErr != nil || mat != 0 {
					tornErr = fmt.Errorf("MaterializePendingFinalizes exposed unpublished wide-cancel chunk: mat=%d err=%v", mat, mErr)
					return
				}
			}

			require.NoError(t, tbl.CancelPointer(ctx, ptrCancel))
			tbl.wideCancelBetweenChunksHook = nil
			require.NoError(t, tornErr)
			require.GreaterOrEqual(t, hookCalls.Load(), int32(1))
			require.True(t, observedEpochBump.Load(), "unrelated pointer hydration must have bumped epoch past stageEp")
			require.Equal(t, uint64(0), tbl.stagedRunCancelEpochLoad())

			// After commit, ALL runs must be Finalizing with singletons released and
			// pending finalizes spilled to ColdIndex ('f'/'k').
			for i := 0; i < numRuns; i++ {
				_, held, gErr := tbl.GetSingletonRunID(ptrCancel.Scope.L4, sglKeys[i])
				require.NoError(t, gErr)
				require.False(t, held, "run[%d] singleton must be released", i)
				ins, iErr := tbl.InspectRunErr(ptrCancel.Scope.L4, runGIDs[i])
				require.NoError(t, iErr)
				require.True(t, ins.Tracked && ins.Finalizing && ins.NormalJobs == 0 && !ins.HasSingleton)
			}
			require.Equal(t, int64(numRuns), tbl.evictedPendingFinCount.Load())
			require.NoError(t, tbl.VerifyRunTrackerInvariants())
		})
	}
}

// ============================================================================
// 2. MaintainCold Step 4 drop clearance with 0 ordinary cold items and live
//    evicted Finalizing runs + spilled pending finalizes.
// ============================================================================

func TestColdRunEviction_MaintainColdDropClearancePreservesColdRuns(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, cq, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 64 // 1 slot so remaining F jobs stay pending
	})

	ptr := makeColdRunPtr(3, 30)
	const numRuns = 12
	gids := make([][16]byte, numRuns)
	for i := 0; i < numRuns; i++ {
		gids[i] = makeColdRunGID(clk.NowMS(), uint64(100+i))
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("maint-item-%d", i), gids[i], clk.NowMS(), clk.NowMS()+1000, false, [16]byte{})
	}

	// CancelPointer moves all 12 runs to Finalizing (1 materialized, 11 pending in DRAM).
	// Spill all 11 pending finalizes + finalizing runs to ColdIndex while keeping
	// ordinary cold item count at ZERO!
	require.NoError(t, tbl.CancelPointer(ctx, ptr))
	tbl.SetPersistedCommitLSN(ll.LastLSN())
	tbl.coldGateMu.Lock()
	spilled, err := tbl.spillPendingFinalizesUnderColdGateLocked(0)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, numRuns-1, spilled)
	require.Equal(t, int64(0), tbl.coldItemCount.Load())
	require.Equal(t, int64(0), cq.Stats().LiveItems)
	require.Equal(t, int64(numRuns-1), tbl.evictedPendingFinCount.Load())

	// Simulate an unscrubbed drop LSN <= checkpointLSN so Step 4 would fire if
	// it did not guard on evictedRunCount / evictedPendingFinCount / ckptEvicted*.
	tbl.raiseUnscrubbedDropLSN(1)
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	require.Equal(t, int64(numRuns-1), tbl.evictedPendingFinCount.Load())
	require.NoError(t, tbl.VerifyRunTrackerInvariants())

	// Now cut a 0x13 checkpoint (with 0 ordinary cold items and 11 evicted
	// finalizing runs) and run MaintainCold again!
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.Greater(t, ckpt.CheckpointLSN, uint64(0))
	tbl.raiseUnscrubbedDropLSN(ckpt.CheckpointLSN)

	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	require.Equal(t, int64(numRuns-1), tbl.evictedPendingFinCount.Load())
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
	for _, gid := range gids {
		ins, iErr := tbl.InspectRunErr(ptr.Scope.L4, gid)
		require.NoError(t, iErr)
		require.True(t, ins.Tracked && ins.Finalizing, "MaintainCold must preserve live evicted Finalizing run %x", gid)
	}

	// Drain all 12 finalize jobs to completion and verify zero loss.
	fPtr := queue.FinalizePointer(ptr.Scope)
	acked := 0
	for acked < numRuns {
		_, _ = tbl.MaterializePendingFinalizes(16)
		cl, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    fPtr,
			MaxItems:   4,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		})
		require.NoError(t, cErr)
		require.NotEmpty(t, cl.Items)
		for _, it := range cl.Items {
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "w1",
			}))
			acked++
		}
	}
	require.Equal(t, int64(0), tbl.evictedRunCount.Load())
	require.Equal(t, int64(0), tbl.evictedPendingFinCount.Load())
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
}

// ============================================================================
// 3. Bounded RestoreFromCheckpoint and Close latency mid-wide-cancel via
//    applyQuiesceWaitersAtomic.
// ============================================================================

func TestColdRunEviction_WideCancelQuiesceBoundedLatency(t *testing.T) {
	ctx := context.Background()

	setupWide := func(t *testing.T) (*Table, *LocalLog, queue.PointerKey, coldqueue.CheckpointData) {
		t.Helper()
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, nil)
		ptr := makeColdRunPtr(4, 40)
		const numRuns = MaxColdCancelBatch*3 + 10
		for i := 0; i < numRuns; i++ {
			gid := makeColdRunGID(clk.NowMS(), uint64(1000+i))
			sk := queue.HashSingletonKey(fmt.Sprintf("q-sgl-%d", i))
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:          ptr,
				ItemID:           []byte(fmt.Sprintf("q-item-%d", i)),
				GroupID:          gid,
				AtMS:             clk.NowMS() + 5000,
				Payload:          []byte("p"),
				SingletonKeyHash: sk,
				HasSingletonKey:  true,
				TrackSingleton:   true,
			})
			require.NoError(t, err)
		}
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
		require.NoError(t, err)
		require.True(t, wrote)
		require.Equal(t, int64(numRuns), tbl.evictedRunCount.Load())
		return tbl, ll, ptr, ckpt
	}

	t.Run("RestoreFromCheckpoint_preempts_after_one_chunk", func(t *testing.T) {
		tbl, _, ptr, ckpt := setupWide(t)
		var chunksSeen atomic.Int32
		restoreDone := make(chan error, 1)

		tbl.wideCancelBetweenChunksHook = func() {
			n := chunksSeen.Add(1)
			if n == 1 {
				go func() {
					restoreDone <- tbl.RestoreFromCheckpoint(ckpt)
				}()
				// Wait until RestoreFromCheckpoint registers applyQuiesceWaitersAtomic > 0.
				deadline := time.Now().Add(2 * time.Second)
				for tbl.applyQuiesceWaitersAtomic.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
		}

		// CancelPointer will quiesce after chunk 1, abort stageEp, and allow
		// RestoreFromCheckpoint to complete cleanly within 1 chunk!
		cancelDone := make(chan error, 1)
		go func() {
			cancelDone <- tbl.CancelPointer(ctx, ptr)
		}()

		select {
		case rErr := <-restoreDone:
			require.NoError(t, rErr)
		case <-time.After(5 * time.Second):
			t.Fatal("RestoreFromCheckpoint stalled waiting on multi-chunk wide cancel")
		}
		select {
		case <-cancelDone:
		case <-time.After(5 * time.Second):
			t.Fatal("CancelPointer did not finish after RestoreFromCheckpoint")
		}
		tbl.wideCancelBetweenChunksHook = nil
		require.Equal(t, int32(1), chunksSeen.Load(), "wide cancel must abort after 1 chunk on RestoreFromCheckpoint")
		require.Equal(t, uint64(0), tbl.stagedRunCancelEpochLoad())
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})

	t.Run("Close_preempts_after_one_chunk", func(t *testing.T) {
		tbl, _, ptr, _ := setupWide(t)
		var chunksSeen atomic.Int32
		closeDone := make(chan error, 1)

		tbl.wideCancelBetweenChunksHook = func() {
			if chunksSeen.Add(1) == 1 {
				go func() {
					closeDone <- tbl.Close()
				}()
				deadline := time.Now().Add(2 * time.Second)
				for !tbl.closed.Load() && tbl.applyQuiesceWaitersAtomic.Load() == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
		}

		err := tbl.CancelPointer(ctx, ptr)
		require.Error(t, err)
		select {
		case cErr := <-closeDone:
			require.NoError(t, cErr)
		case <-time.After(5 * time.Second):
			t.Fatal("Close stalled waiting on multi-chunk wide cancel")
		}
		require.Equal(t, int32(1), chunksSeen.Load(), "wide cancel must abort after 1 chunk on Close")
	})
}

// ============================================================================
// 4. Wide BulkCancel & CancelPointer > MaxColdCancelBatch under tight
//    FinalizePoolMaxBytes (64 B & 64 KiB) + aborted-version MaxPhysicalKeys
//    pagination + anti-starvation progress slot.
// ============================================================================

func TestColdRunEviction_WideCancelsAndBoundedPhysicalKeys(t *testing.T) {
	ctx := context.Background()
	for _, poolCap := range []int64{64, 64 * 16} {
		t.Run(fmt.Sprintf("pool_%dB", poolCap), func(t *testing.T) {
			tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
				o.FinalizePoolMaxBytes = poolCap
			})
			ptr := makeColdRunPtr(5, 50)
			baseMS := clk.NowMS()
			const totalRuns = MaxColdCancelBatch + 80

			for i := 0; i < totalRuns; i++ {
				gid := makeColdRunGID(baseMS+int64(i), uint64(2000+i))
				sk := queue.HashSingletonKey(fmt.Sprintf("bc-sgl-%d", i))
				enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("bc-item-%d", i), gid, baseMS, baseMS+5000, true, sk)
			}
			forceSpillAndEvictAllRuns(t, tbl, ll, ptr)

			// Inject enough aborted 'w' keys (> MaxColdCancelPhysicalKeys) at baseMS so
			// ListColdRunsByScopeTS genuinely exhausts MaxPhysicalKeys and exercises
			// multi-chunk cursor progression alongside finalize-pool overflow.
			tbl.coldGateMu.Lock()
			baseView := tbl.coldRunWriteViewLocked()
			abEp := tbl.allocStagedEpochLocked()
			const noiseCount = MaxColdCancelPhysicalKeys + 128
			for off := 0; off < noiseCount; off += MaxColdCancelBatch {
				b := ColdSpillBatch{RunView: baseView}
				end := min(off+MaxColdCancelBatch, noiseCount)
				for k := off; k < end; k++ {
					b.Runs = append(b.Runs, ColdRunMeta{
						GroupID:    makeColdRunGID(baseMS, uint64(90000+k)),
						Scope:      ptr.Scope,
						NormalJobs: 1,
						Items:      []ColdRunItem{{ItemIDHash: queue.HashItemID([]byte(fmt.Sprintf("noise-%d", k))), PointerHash: ptr.PointerHash()}},
					})
				}
				require.NoError(t, tbl.coldIdx.WriteSpillBatch(abEp, b))
			}
			tbl.abortStagedEpochLocked(abEp)
			tbl.coldGateMu.Unlock()

			probeIdx := &coldRunScanProbeIndex{ColdIndex: tbl.coldIdx}
			tbl.coldIdx = probeIdx

			// BulkCancel all totalRuns evicted runs!
			require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    baseMS - 1000,
				EndMS:      baseMS + int64(totalRuns) + 1000,
			}))
			require.GreaterOrEqual(t, probeIdx.scopeBudgetHits.Load(), int64(1), "wide BulkCancel must hit MaxPhysicalKeys budget on aborted prefix")
			require.GreaterOrEqual(t, probeIdx.scopeListCalls.Load(), int64(3), "wide BulkCancel must advance cursor across multiple chunks")
			require.Equal(t, int64(totalRuns), tbl.evictedPendingFinCount.Load())
			require.NoError(t, tbl.VerifyRunTrackerInvariants())

			// Test 1-slot anti-starvation for spilled 'f' when poolCap == 64 B:
			// materialize 1 F, claim it, requeue it far into the future so the 64B pool
			// is 100% pinned by a sleeping retry, then verify MaterializePendingFinalizes
			// STILL makes 1-slot progress for the due front cold 'f'!
			fPtr := queue.FinalizePointer(ptr.Scope)
			if poolCap == 64 {
				mat, mErr := tbl.MaterializePendingFinalizes(4)
				require.NoError(t, mErr)
				require.Equal(t, 1, mat)
				cl, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    fPtr,
					MaxItems:   1,
					LeaseTTLMS: 5000,
					ClientID:   "w-sleep",
				})
				require.NoError(t, cErr)
				require.Len(t, cl.Items, 1)
				require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
					ItemIDHash: cl.Items[0].ItemIDHash,
					LeaseToken: cl.Items[0].LeaseToken,
					NewAtMS:    clk.NowMS() + 60_000,
					ClientID:   "w-sleep",
				}))
				require.True(t, tbl.HasMaterializablePendingFinalizes(), "anti-starvation must report materializable cold pending finalize")
				forced, fErr := tbl.MaterializePendingFinalizes(4)
				require.NoError(t, fErr)
				require.Equal(t, 1, forced, "anti-starvation must materialize 1 due cold 'f' entry")
			}

			// Advance clock past sleeping retry and drain all totalRuns finalize jobs.
			clk.Advance(120 * time.Second)
			_, _ = tbl.PromoteDue(ctx, clk.NowMS())
			acked := 0
			for acked < totalRuns {
				_, _ = tbl.MaterializePendingFinalizes(64)
				_, _ = tbl.PromoteDue(ctx, clk.NowMS())
				cl, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    fPtr,
					MaxItems:   32,
					LeaseTTLMS: 5000,
					ClientID:   "w-drain",
				})
				require.NoError(t, cErr)
				if len(cl.Items) == 0 {
					t.Fatalf("stalled draining finalize jobs at %d/%d (pending=%d)", acked, totalRuns, tbl.PendingFinalizeCount())
				}
				for _, it := range cl.Items {
					require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "w-drain",
					}))
					acked++
				}
			}
			require.Equal(t, int64(0), tbl.evictedRunCount.Load())
			require.Equal(t, int64(0), tbl.evictedPendingFinCount.Load())
			require.NoError(t, tbl.VerifyRunTrackerInvariants())
		})
	}
}

// ============================================================================
// 5. 100% evicted runs + compactIfEmptyLocked() + CompactIfSparse() +
//    OpTrackerDigest parity (primary evicted vs follower resident).
// ============================================================================

func TestColdRunEviction_CompactionAndTrackerDigestParity(t *testing.T) {
	primary, llP, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
	// Follower has cold run eviction disabled so 100% of runs stay resident in DRAM.
	follower, _, _, _, _ := newColdRunTestTable(t, coldRunBackendMem, func(o *TableOptions) {
		o.DisableColdRunEviction = true
		o.Clock = clk
	})

	ptr := makeColdRunPtr(6, 60)
	const numRuns = 1200 // > 1024 so compactIfEmptyLocked() actually resets resident slabs!

	var curLSN uint64
	applyBoth := func(muts []Mutation) {
		t.Helper()
		payload := AppendMutations(nil, muts)
		curLSN++
		lsn := curLSN
		require.NoError(t, primary.AddReplicated(lsn, payload))
		require.NoError(t, follower.AddReplicated(lsn, payload))
		primary.AdvanceCommit(lsn)
		follower.AdvanceCommit(lsn)
		require.NoError(t, primary.Apply(lsn))
		require.NoError(t, follower.Apply(lsn))
	}

	gids := make([][16]byte, numRuns)
	for i := 0; i < numRuns; i++ {
		gid := makeColdRunGID(clk.NowMS(), uint64(3000+i))
		gids[i] = gid
		id := []byte(fmt.Sprintf("dig-item-%d", i))
		applyBoth([]Mutation{{
			Op:               OpEnqueue,
			Pointer:          ptr,
			GroupID:          gid,
			ItemID:           id,
			ItemIDHash:       queue.HashItemID(id),
			AtMS:             clk.NowMS() + 5000,
			NowMS:            clk.NowMS(),
			Flags:            queue.ItemFlagFinalizeOnEmpty,
			SingletonKeyHash: queue.HashSingletonKey(fmt.Sprintf("dig-sgl-%d", i)),
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}})
	}
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())

	// Spill & evict 100% of primary's 1200 runs into Pebble!
	forceSpillAndEvictAllRuns(t, primary, llP, ptr)
	require.Equal(t, int64(numRuns), primary.evictedRunCount.Load())
	require.Equal(t, int64(0), follower.evictedRunCount.Load())

	// Force compactIfEmptyLocked() AND CompactIfSparse() on primary while 100% evicted!
	primary.runs.mu.Lock()
	require.Equal(t, uint32(0), primary.runs.runActive)
	primary.runs.compactIfEmptyLocked()
	primary.runs.mu.Unlock()
	primary.runs.CompactIfSparse()

	// Total digest MUST still match follower bit-for-bit!
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())

	// Stage and replicate 3 OpTrackerDigest records -> digestChecks > 0, digestMismatches == 0!
	for round := 0; round < 3; round++ {
		primary.runs.mu.RLock()
		prevLSN, prevDig := primary.runs.digestLSN, primary.runs.digestAt
		primary.runs.mu.RUnlock()
		m := Mutation{
			Op:         OpTrackerDigest,
			EnqueueLSN: prevLSN,
		}
		binary.LittleEndian.PutUint64(m.GroupID[0:8], prevDig[0])
		binary.LittleEndian.PutUint64(m.GroupID[8:16], prevDig[1])
		applyBoth([]Mutation{m})
	}
	stP := primary.RunTrackerStats()
	stF := follower.RunTrackerStats()
	require.GreaterOrEqual(t, stP.DigestChecks, uint64(2))
	require.Equal(t, uint64(0), stP.DigestMismatches)
	require.Equal(t, stP.DigestChecks, stF.DigestChecks)
	require.Equal(t, uint64(0), stF.DigestMismatches)
	require.Equal(t, stP.TrackedRuns, stF.TrackedRuns)
	require.Equal(t, stP.FinalizeOnEmptyRuns, stF.FinalizeOnEmptyRuns)
	require.Equal(t, stP.CountedJobs, stF.CountedJobs)
	require.True(t, RunTrackerSnapshotsEqual(primary.RunTrackerSnapshot(), follower.RunTrackerSnapshot()))
	require.True(t, SingletonSnapshotsEqual(primary.SingletonSnapshot(), follower.SingletonSnapshot()))
	require.NoError(t, primary.VerifyRunTrackerInvariants())
	require.NoError(t, follower.VerifyRunTrackerInvariants())
}

// ============================================================================
// 6. All WAL opcodes & foreground reads against evicted runs and spilled
//    'f'/'k' pending finalizes (with lockAssertingColdIndex armed).
// ============================================================================

func TestColdRunEviction_AllWALOpcodesAgainstEvictedState(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 64 // 1 slot so spilled 'f'/'k' stay in Pebble
	})

	ptr1 := makeColdRunPtr(7, 70)
	ptr2 := makeColdRunPtr(7, 71)
	otherL4Ptr := makeColdRunPtr(8, 80)

	// (a) OpExtendLease(Confirm) on an evicted singleton-only run (absent from 'u').
	//     Enqueue both the singleton-tracked item (ptr1) and the provisional FOE
	//     item (ptr2) before spilling & evicting runConfirm so that runConfirm
	//     stays evicted before AND after provisional ClaimBatch and right before
	//     ConfirmLease, forcing OpExtendLease(Confirm) to hydrate via 't'.
	runConfirm := makeColdRunGID(clk.NowMS(), 4001)
	sglConfirm := queue.HashSingletonKey("sgl-confirm")
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("confirm-sgl-cold"),
		GroupID:          runConfirm,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("c1"),
		SingletonKeyHash: sglConfirm,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	provResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr2,
		ItemID:          []byte("confirm-prov"),
		GroupID:         runConfirm,
		AtMS:            clk.NowMS(),
		Payload:         []byte("prov"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1, ptr2)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load(), "runConfirm must be evicted before provisional ClaimBatch")

	clProv, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr2,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		ClientID:    "w-prov",
	})
	require.NoError(t, err)
	require.Len(t, clProv.Items, 1)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load(), "runConfirm must remain evicted after provisional ClaimBatch and before ConfirmLease")
	require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: provResp.ItemIDHash,
		LeaseToken: clProv.Items[0].LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "w-prov",
	}))
	require.Equal(t, int64(0), tbl.evictedRunCount.Load(), "ConfirmLease must hydrate runConfirm from ColdIndex")
	insConfirm, err := tbl.InspectRunErr(ptr1.Scope.L4, runConfirm)
	require.NoError(t, err)
	require.True(t, insConfirm.Tracked && insConfirm.HasSingleton && insConfirm.NormalJobs == 2)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: provResp.ItemIDHash,
		LeaseToken: clProv.Items[0].LeaseToken,
		ClientID:   "w-prov",
	}))

	// (b) OpEnqueue fast-fail & apply conflict against evicted singleton ('l'),
	//     and mismatched Scope.L4 rejection against evicted run ('t').
	runSgl := makeColdRunGID(clk.NowMS(), 4002)
	sglKey := queue.HashSingletonKey("sgl-evicted")
	enqSgl, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("ev-sgl-item"),
		GroupID:          runSgl,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("sgl"),
		SingletonKeyHash: sglKey,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)

	// Another run trying to acquire sglKey must fail with ErrSingletonExists.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("conflict-item"),
		GroupID:          makeColdRunGID(clk.NowMS(), 4099),
		AtMS:             clk.NowMS(),
		Payload:          []byte("x"),
		SingletonKeyHash: sglKey,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.ErrorIs(t, err, queue.ErrSingletonExists)

	// Same run with mismatched Scope.L4 must fail with ErrInvalidArg.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          otherL4Ptr,
		ItemID:           []byte("bad-l4-item"),
		GroupID:          runSgl,
		AtMS:             clk.NowMS(),
		Payload:          []byte("x"),
		SingletonKeyHash: queue.HashSingletonKey("other-k"),
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.ErrorIs(t, err, queue.ErrInvalidArg)

	// (c) OpReleaseSingleton against evicted 'l'/'t'.
	prevGID, released, err := tbl.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{
		ScopeL4:         ptr1.Scope.L4,
		KeyHash:         sglKey,
		ExpectedGroupID: runSgl,
	})
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, runSgl, prevGID)
	_, held, err := tbl.GetSingletonRunID(ptr1.Scope.L4, sglKey)
	require.NoError(t, err)
	require.False(t, held)

	// (d) OpMutateItemByID (non-delete & delete) against evicted 'u'.
	runMut := makeColdRunGID(clk.NowMS(), 4003)
	sglMut := queue.HashSingletonKey("sgl-mut")
	enqMut, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("mut-cold-item"),
		GroupID:          runMut,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("v1"),
		SingletonKeyHash: sglMut,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
	require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: enqMut.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    clk.NowMS() + 55_000,
	}))
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
	require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: enqMut.ItemIDHash,
		Delete:     true,
	}))
	_, held, err = tbl.GetSingletonRunID(ptr1.Scope.L4, sglMut)
	require.NoError(t, err)
	require.False(t, held)

	// (e) OpCancelItem & OpCancelGroup against evicted 'u'/'t', plus spilled 'f'/'k'
	//     immunity for CancelItem and MutateItemByID(Delete), plus GetItem/ItemsByGroup/
	//     PeekPointer/Stats/InspectTrackedRun against spilled 'f'/'k'!
	runPin := makeColdRunGID(clk.NowMS(), 4004)
	runSpilledF := makeColdRunGID(clk.NowMS(), 4005)
	for _, gid := range [][16]byte{runPin, runSpilledF} {
		enqueueAndArmFOERun(t, ctx, tbl, ptr2, fmt.Sprintf("fin-src-%x", gid[14:16]), gid, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
	}
	require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runPin, GroupScope: ptr2.Scope.L4}))
	require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: runSpilledF, GroupScope: ptr2.Scope.L4}))
	// Spill runSpilledF's pending finalize + finalizing run to ColdIndex ('f'/'k').
	forceSpillAndEvictAllRuns(t, tbl, ll)
	require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())

	fKey := queue.FinalizeItemKey(runSpilledF)
	fPtr := queue.FinalizePointer(ptr2.Scope)

	// Foreground reads MUST see spilled 'f'/'k'!
	stItem, err := tbl.GetItem(ctx, fKey)
	require.NoError(t, err)
	require.Equal(t, runSpilledF, stItem.GroupID)
	require.True(t, stItem.Flags&queue.ItemFlagFinalize != 0)

	grpResp, err := tbl.ItemsByGroup(ctx, runSpilledF)
	require.NoError(t, err)
	require.Len(t, grpResp.Items, 1)
	require.Equal(t, fKey, grpResp.Items[0].ItemIDHash)

	peekItems, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: fPtr, MaxItems: 16})
	require.NoError(t, err)
	foundSpilled := false
	for _, it := range peekItems {
		if it.ItemIDHash == fKey {
			foundSpilled = true
		}
	}
	require.True(t, foundSpilled, "PeekPointer(FinalizePointer) must include spilled 'f' entries")

	qStats := tbl.Stats()
	require.GreaterOrEqual(t, qStats.PendingFinalizeCount, int64(1))

	// InspectTrackedRun on evicted Finalizing run must succeed cleanly.
	insSpilledF, err := tbl.InspectTrackedRun(ptr2.Scope.L4, runSpilledF)
	require.NoError(t, err)
	require.True(t, insSpilledF.Tracked && insSpilledF.Finalizing && insSpilledF.NormalJobs == 0)

	// CancelItem & MutateItemByID(Delete) MUST be immune on spilled 'f'/'k'!
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: fKey}))
	require.ErrorIs(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: fKey, Delete: true}), queue.ErrNotFound)
	_, err = tbl.GetItem(ctx, fKey)
	require.NoError(t, err, "spilled 'f'/'k' must survive CancelItem and MutateItemByID(Delete)")

	// (f) Follower-style OpClaim(F) directly targeting spilled 'f'/'k' hydrates & claims it!
	claimFMut := Mutation{
		Op:             OpClaim,
		Pointer:        fPtr,
		GroupID:        runSpilledF,
		ItemID:         queue.FinalizeItemID(runSpilledF),
		ItemIDHash:     fKey,
		Flags:          queue.ItemFlagFinalize,
		LeaseToken:     987654321,
		LeaseExpiresAt: clk.NowMS() + 5000,
		NowMS:          clk.NowMS(),
		ClientID:       []byte("follower-claim-f"),
	}
	fRec, err := tbl.prepareOverlayRec([]Mutation{claimFMut}, true)
	require.NoError(t, err)
	fStaged, err := tbl.stagePreparedLocked(fRec)
	require.NoError(t, err)
	require.NoError(t, tbl.log.Finish(ctx, fStaged))
	fOut := tbl.waitOverlayOutcome(fStaged.LSN, fRec)
	tbl.releaseOverlayRec(fRec)
	require.True(t, fOut == nil || fOut.err == nil, "follower OpClaim(F) failed: %+v", fOut)
	require.Equal(t, int64(0), tbl.evictedPendingFinCount.Load())
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: fKey,
		LeaseToken: 987654321,
		ClientID:   "follower-claim-f",
	}))

	// (g) OpUnclaim & OpRequeue(NewPointer) & OpCommitLease against evicted runs.
	runLease := makeColdRunGID(clk.NowMS(), 4006)
	enqL1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptr1,
		ItemID:          []byte("lease-1"),
		GroupID:         runLease,
		AtMS:            clk.NowMS(),
		Payload:         []byte("l1"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	clL1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-lease"})
	require.NoError(t, err)
	require.Len(t, clL1.Items, 1)
	require.NoError(t, tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr1,
		Items:   []queue.AckLeaseReq{{ItemIDHash: enqL1.ItemIDHash, LeaseToken: clL1.Items[0].LeaseToken}},
	}))
	clL1b, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-lease"})
	require.NoError(t, err)
	require.Len(t, clL1b.Items, 1)
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: enqL1.ItemIDHash,
		LeaseToken: clL1b.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS(),
		NewPointer: &ptr2,
		ClientID:   "w-lease",
	}))

	// Also verify CommitLease fast-fail against an evicted singleton lock!
	runBlock := makeColdRunGID(clk.NowMS(), 4007)
	sglBlock := queue.HashSingletonKey("sgl-block-commit")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("block-commit"),
		GroupID:          runBlock,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("b"),
		SingletonKeyHash: sglBlock,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)

	clL1c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w-lease"})
	require.NoError(t, err)
	require.Len(t, clL1c.Items, 1)
	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: enqL1.ItemIDHash, LeaseToken: clL1c.Items[0].LeaseToken, ClientID: "w-lease"},
		Next: []queue.EnqueueReq{{
			Pointer:          ptr2,
			ItemID:           []byte("succ-conflict"),
			GroupID:          runLease,
			AtMS:             clk.NowMS(),
			Payload:          []byte("s"),
			SingletonKeyHash: sglBlock,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}},
	})
	require.ErrorIs(t, err, queue.ErrSingletonExists)
	_ = enqSgl

	// (h) ReconcileRunTracker paginated cold 't' & 'f' scan + CheckRunTrackerAgainstTable.
	_, err = tbl.ReconcileRunTracker(ctx, ReconcileOptions{MaxRuns: 64, MaxItems: 256})
	require.NoError(t, err)
	require.NoError(t, tbl.CheckRunTrackerAgainstTable(ctx))
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
	require.Greater(t, idx.calls.Load(), int64(0), "lockAssertingColdIndex must have verified ColdIndex calls")
}

// ============================================================================
// 7. Cold-runs-only checkpoint (EvictedColdPtrCount == 0 && shallowPtrCount == 0)
//    enforcing CutBinding + EvictedRunDigest + live 't'/'f' sample presence.
// ============================================================================

func TestColdRunEviction_ColdRunsOnlyCheckpointAndCutBinding(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, cq, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.DisableColdPointerEviction = true
		o.DisableShallowColdFIFO = true
		o.FinalizePoolMaxBytes = 64
	})

	ptr := makeColdRunPtr(9, 90)
	for i := 0; i < 5; i++ {
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("ckpt-only-%d", i), makeColdRunGID(clk.NowMS(), uint64(5000+i)), clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
	}
	// Cancel all 5 -> 1 materialized F + 4 spilled pending finalizes + 4 evicted finalizing runs.
	// Zero evicted pointers and zero shallow pointers!
	require.NoError(t, tbl.CancelPointer(ctx, ptr))
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)

	snap, err := decodeCheckpointPayload(ckpt.Payload)
	require.NoError(t, err)
	require.Equal(t, int64(0), snap.EvictedColdPtrCount)
	require.Equal(t, int64(0), snap.EvictedShallowPtrCount)
	require.Equal(t, int64(4), snap.EvictedRunCount)
	require.Equal(t, int64(4), snap.EvictedPendingFinCount)
	require.NotEqual(t, [16]byte{}, snap.ColdIdxCutID, "cold-runs-only checkpoint MUST stamp non-zero ColdIdxCutID")
	require.NotEqual(t, [16]byte{}, snap.EvictedRunDigest)

	// 1. Restoring against matching Aux ColdIndex succeeds cleanly with exact digest parity.
	tblOK, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  NewLocalLog(),
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            idx.ColdIndex,
		FinalizePoolMaxBytes: 64,
		PoisonOnFree:         true,
	})
	require.NoError(t, err)
	defer func() { _ = tblOK.Close() }()
	require.NoError(t, tblOK.RestoreFromCheckpoint(ckpt))
	require.Equal(t, tbl.RunTrackerDigest(), tblOK.RunTrackerDigest())
	require.NoError(t, tblOK.VerifyRunTrackerInvariants())

	// 2. Restoring against nil ColdIndex MUST fail.
	tblNil, err := NewTable(TableOptions{
		VShard: 1,
		Log:    NewLocalLog(),
		Clock:  clk,
		Cold:   cq,
	})
	require.NoError(t, err)
	defer func() { _ = tblNil.Close() }()
	require.ErrorIs(t, tblNil.RestoreFromCheckpoint(ckpt), errBadCheckpoint)

	// 3. Restoring against an Aux ColdIndex with a tampered EvictedRunDigest MUST fail!
	tamperedIdx := NewMemColdIndex()
	defer func() { _ = tamperedIdx.Close() }()
	binding, found, err := idx.GetCheckpointCut(snap.ColdIdxCommittedEpoch)
	require.NoError(t, err)
	require.True(t, found)
	badBinding := binding
	badBinding.EvictedRunDigest[0] ^= 0xff
	require.NoError(t, tamperedIdx.RecordCheckpointCut(badBinding))

	tblTampered, err := NewTable(TableOptions{
		VShard:    1,
		Log:       NewLocalLog(),
		Clock:     clk,
		Cold:      cq,
		ColdIndex: tamperedIdx,
	})
	require.NoError(t, err)
	defer func() { _ = tblTampered.Close() }()
	require.ErrorIs(t, tblTampered.RestoreFromCheckpoint(ckpt), errBadCheckpoint)

	// 4. Restoring against an Aux ColdIndex that has a matching CutBinding but
	//    ZERO live 't'/'f' records MUST fail the sample check!
	emptyDataIdx := NewMemColdIndex()
	defer func() { _ = emptyDataIdx.Close() }()
	require.NoError(t, emptyDataIdx.RecordCheckpointCut(binding))
	tblEmpty, err := NewTable(TableOptions{
		VShard:    1,
		Log:       NewLocalLog(),
		Clock:     clk,
		Cold:      cq,
		ColdIndex: emptyDataIdx,
	})
	require.NoError(t, err)
	defer func() { _ = tblEmpty.Close() }()
	require.ErrorIs(t, tblEmpty.RestoreFromCheckpoint(ckpt), errBadCheckpoint)
}

// ============================================================================
// 8. Error-returning GetSingletonRunID surfaces ErrColdIndexDraining cleanly.
// ============================================================================

type failingSingletonColdIndex struct {
	ColdIndex
	failErr atomic.Pointer[error]
}

func (f *failingSingletonColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValid uint64, aborted []EpochRange) ([16]byte, bool, error) {
	if ep := f.failErr.Load(); ep != nil && *ep != nil {
		return [16]byte{}, false, *ep
	}
	return f.ColdIndex.GetColdSingletonLock(scopeL4, keyHash, maxValid, aborted)
}

func TestColdRunEviction_GetSingletonRunIDPropagatesColdIndexError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(888))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	baseIdx := NewMemColdIndex()
	defer func() { _ = baseIdx.Close() }()
	failIdx := &failingSingletonColdIndex{ColdIndex: baseIdx}
	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              ll,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        failIdx,
		MaxKHot:          1,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptr := makeColdRunPtr(10, 100)
	gid := makeColdRunGID(clk.NowMS(), 6001)
	sk := queue.HashSingletonKey("err-prop-sgl")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("err-sgl-1"),
		GroupID:          gid,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("p"),
		SingletonKeyHash: sk,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load())

	// Normal read succeeds via ColdIndex ('l').
	owner, held, err := tbl.GetSingletonRunID(ptr.Scope.L4, sk)
	require.NoError(t, err)
	require.True(t, held)
	require.Equal(t, gid, owner)

	// Injected ErrColdIndexDraining MUST be surfaced instead of returning (zero, false, nil)!
	drainErr := ErrColdIndexDraining
	failIdx.failErr.Store(&drainErr)
	_, _, err = tbl.GetSingletonRunID(ptr.Scope.L4, sk)
	require.ErrorIs(t, err, ErrColdIndexDraining)
}

// ============================================================================
// 9. 50,000+ evicted tracked-runs slim-checkpoint benchmark & parity check.
// ============================================================================

func TestColdRunEviction_ScaleAndSlimCheckpoint(t *testing.T) {
	ctx := context.Background()
	const numRuns = 50_000

	clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(999))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	pebIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "scale-coldidx"),
		MemTableBytes: 16 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebIdx.Close() }()

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              ll,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        pebIdx,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
		OverlayBytes:     64 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	const numPtrs = 16
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := range ptrs {
		ptrs[i] = makeColdRunPtr(uint64(20+i), uint64(1000+i))
	}

	// stage a total of 50,000 tracked runs (singleton + FOE) in batches of 500 mutations,
	// spilling to cold periodically so hot DRAM stays tiny.
	t0 := time.Now()
	const batchSize = 500
	var seq, curLSN uint64
	for base := 0; base < numRuns; base += batchSize {
		muts := make([]Mutation, 0, batchSize)
		for j := 0; j < batchSize && base+j < numRuns; j++ {
			idx := base + j
			seq++
			ptr := ptrs[idx%numPtrs]
			gid := makeColdRunGID(clk.NowMS(), seq)
			id := []byte(fmt.Sprintf("scale-%d", idx))
			muts = append(muts, Mutation{
				Op:               OpEnqueue,
				Pointer:          ptr,
				GroupID:          gid,
				ItemID:           id,
				ItemIDHash:       queue.HashItemID(id),
				AtMS:             clk.NowMS() + 1000,
				NowMS:            clk.NowMS(),
				Flags:            queue.ItemFlagFinalizeOnEmpty,
				SingletonKeyHash: queue.HashSingletonKey(fmt.Sprintf("scale-sgl-%d", idx)),
				HasSingletonKey:  true,
				TrackSingleton:   true,
			})
		}
		curLSN++
		lsn := curLSN
		require.NoError(t, tbl.AddReplicated(lsn, AppendMutations(nil, muts)))
		tbl.AdvanceCommit(lsn)
		require.NoError(t, tbl.Apply(lsn))
		if (base/batchSize)%20 == 19 {
			tbl.SetPersistedCommitLSN(lsn)
			for _, p := range ptrs {
				require.NoError(t, tbl.spillPointerUpTo(p, 0, lsn))
			}
		}
	}

	// Arm FinalizeOnEmpty on a dedicated cohort of runs under ptrFOE so the 50K
	// benchmark also exercises confirmed FOE eviction, wide BulkCancel, and O(N)
	// cold pending-finalize draining on the restored slim checkpoint!
	ptrFOE := makeColdRunPtr(99, 9999)
	const numConfirmedFOE = 128
	foeBaseMS := clk.NowMS()
	for i := 0; i < numConfirmedFOE; i++ {
		gid := makeColdRunGID(foeBaseMS, uint64(numRuns+1000+i))
		id := []byte(fmt.Sprintf("scale-foe-%d", i))
		h := queue.HashItemID(id)
		curLSN++
		require.NoError(t, tbl.AddReplicated(curLSN, AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    ptrFOE,
			GroupID:    gid,
			ItemID:     id,
			ItemIDHash: h,
			AtMS:       foeBaseMS,
			NowMS:      foeBaseMS,
			Flags:      queue.ItemFlagFinalizeOnEmpty,
		}})))
		tbl.AdvanceCommit(curLSN)
		require.NoError(t, tbl.Apply(curLSN))
		curLSN++
		tok := uint64(500000 + i)
		require.NoError(t, tbl.AddReplicated(curLSN, AppendMutations(nil, []Mutation{{
			Op:             OpClaim,
			Pointer:        ptrFOE,
			GroupID:        gid,
			ItemID:         id,
			ItemIDHash:     h,
			AtMS:           foeBaseMS,
			NowMS:          foeBaseMS,
			Flags:          queue.ItemFlagFinalizeOnEmpty,
			LeaseToken:     tok,
			LeaseExpiresAt: foeBaseMS + 10_000,
			ClientID:       []byte("scale-arm"),
		}})))
		tbl.AdvanceCommit(curLSN)
		require.NoError(t, tbl.Apply(curLSN))
		curLSN++
		require.NoError(t, tbl.AddReplicated(curLSN, AppendMutations(nil, []Mutation{{
			Op:         OpRequeue,
			ItemIDHash: h,
			LeaseToken: tok,
			AtMS:       foeBaseMS + 5000,
			NowMS:      foeBaseMS,
		}})))
		tbl.AdvanceCommit(curLSN)
		require.NoError(t, tbl.Apply(curLSN))
	}

	// Final spill + measure resident checkpoint size BEFORE evicting runs (by
	// temporarily toggling coldRunEvictionEnabled off for the baseline snapshot).
	finalLSN := curLSN
	tbl.SetPersistedCommitLSN(finalLSN)
	for _, p := range ptrs {
		require.NoError(t, tbl.spillPointerUpTo(p, 0, finalLSN))
	}
	require.NoError(t, tbl.spillPointerUpTo(ptrFOE, 0, finalLSN))

	tbl.coldRunEvictionEnabled = false
	baseCkpt, wroteBase, err := tbl.SpillAndCheckpoint(ctx, finalLSN)
	require.NoError(t, err)
	require.True(t, wroteBase)
	tbl.coldRunEvictionEnabled = true

	// Now evict all 50,000 + 128 runs into Pebble and cut the slim 0x13 checkpoint!
	tEvict := time.Now()
	slimCkpt, wroteSlim, err := tbl.SpillAndCheckpoint(ctx, finalLSN)
	require.NoError(t, err)
	require.True(t, wroteSlim)
	evictDur := time.Since(tEvict)

	// Force slab compaction so DRAM runTracker memory drops to 0.
	tbl.runs.mu.Lock()
	residentAfter := tbl.runs.runActive
	tbl.runs.compactIfEmptyLocked()
	capAfter := cap(tbl.runs.runs)
	tbl.runs.mu.Unlock()

	totalExpectedRuns := int64(numRuns + numConfirmedFOE)
	require.Equal(t, uint32(0), residentAfter)
	require.Equal(t, 0, capAfter)
	require.Equal(t, totalExpectedRuns, tbl.evictedRunCount.Load())

	// Restore slim checkpoint into a fresh Table and verify exact digest + spot checks.
	tRestore := time.Now()
	ll2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  ll2,
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            pebIdx,
		FinalizePoolMaxBytes: arenaFinalizeChunkSize,
	})
	require.NoError(t, err)
	defer func() { _ = tbl2.Close() }()
	ll2.BindTable(tbl2)
	require.NoError(t, tbl2.RestoreFromCheckpoint(slimCkpt))
	restoreDur := time.Since(tRestore)

	require.Equal(t, tbl.RunTrackerDigest(), tbl2.RunTrackerDigest())
	require.Equal(t, totalExpectedRuns, tbl2.evictedRunCount.Load())

	// Spot-check evicted singleton & run reads on restored table.
	for _, sample := range []int{0, 12345, 25000, numRuns - 1} {
		ptr := ptrs[sample%numPtrs]
		wantGID := makeColdRunGID(clk.NowMS(), uint64(sample+1))
		sk := queue.HashSingletonKey(fmt.Sprintf("scale-sgl-%d", sample))
		owner, held, gErr := tbl2.GetSingletonRunID(ptr.Scope.L4, sk)
		require.NoError(t, gErr)
		require.True(t, held)
		require.Equal(t, wantGID, owner)
	}

	// Execute wide BulkCancel on the 128 confirmed FOE runs and drain all 128
	// finalize jobs 1-by-1 while verifying O(N) physical key reads on 'f'.
	ll2.SetBaseLSN(finalLSN)
	probe2 := &coldRunScanProbeIndex{ColdIndex: tbl2.coldIdx}
	tbl2.coldIdx = probe2
	require.NoError(t, tbl2.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptrFOE.Scope.L4,
		StartMS:    foeBaseMS - 1000,
		EndMS:      foeBaseMS + 1000,
	}))
	require.Equal(t, int64(numConfirmedFOE), tbl2.evictedPendingFinCount.Load())

	fPtr := queue.FinalizePointer(ptrFOE.Scope)
	drained := 0
	for drained < numConfirmedFOE {
		mat, mErr := tbl2.MaterializePendingFinalizes(1)
		require.NoError(t, mErr)
		require.Equal(t, 1, mat)
		cl, cErr := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    fPtr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "scale-fin",
		})
		require.NoError(t, cErr)
		require.Len(t, cl.Items, 1)
		require.NoError(t, tbl2.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			ClientID:   "scale-fin",
		}))
		drained++
	}
	require.Equal(t, int64(0), tbl2.evictedPendingFinCount.Load())
	require.Equal(t, int64(numRuns), tbl2.evictedRunCount.Load())
	require.Less(t, probe2.pendingPhysKeys.Load(), int64(numConfirmedFOE*4),
		"draining %d cold pending finalizes 1-by-1 must stay O(N), scanned %d keys",
		numConfirmedFOE, probe2.pendingPhysKeys.Load())

	reduction := 100.0 * (1.0 - float64(len(slimCkpt.Payload))/float64(len(baseCkpt.Payload)))
	t.Logf("50K tracked-run scale benchmark: enqueue+spill=%v evict+ckpt=%v restore=%v | baseline_0x13=%d B slim_0x13=%d B (%.2f%% smaller) | residentRuns=%d residentCap=%d evictedRuns=%d | foeDrainKeys=%d",
		time.Since(t0), evictDur, restoreDur,
		len(baseCkpt.Payload), len(slimCkpt.Payload), reduction,
		residentAfter, capAfter, tbl2.evictedRunCount.Load(), probe2.pendingPhysKeys.Load())

	require.Less(t, len(slimCkpt.Payload), len(baseCkpt.Payload)/20, "slim 0x13 checkpoint must be >95% smaller than resident baseline")
}

// ============================================================================
// 10. Wide-cancel hydration guard against concurrent reconcileDropMissing and
//     reconcileAddMissing.
// ============================================================================

func TestColdRunEviction_WideCancelBlocksReconcileHydration(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 256
	})

	ptr := makeColdRunPtr(31, 310)
	const numRuns = MaxColdCancelBatch + 32
	runGIDs := make([][16]byte, numRuns)
	itemKeys := make([]queue.ItemKey, numRuns)
	for i := 0; i < numRuns; i++ {
		gid := makeColdRunGID(clk.NowMS(), uint64(7000+i))
		runGIDs[i] = gid
		itemKeys[i] = enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("wc-rec-%d", i), gid, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
	}
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
	require.Equal(t, int64(numRuns), tbl.evictedRunCount.Load())

	var (
		hookRan    atomic.Bool
		hydrateErr error
		dropErr    error
		addErr     error
	)
	tbl.wideCancelBetweenChunksHook = func() {
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		targetGID := runGIDs[0]
		targetKey := itemKeys[0]

		tbl.coldGateMu.Lock()
		_, hydrateErr = tbl.hydrateColdRunsUnderColdGateLocked([][16]byte{targetGID}, nil)
		tbl.coldGateMu.Unlock()

		view := reconcileRunView{
			GroupID:         targetGID,
			Scope:           ptr.Scope,
			FinalizeOnEmpty: true,
			NormalJobs:      1,
		}
		var stats ReconcileStats
		dropErr = tbl.reconcileDropMissing(ctx, &view, tbl.stripeOf(ptr), []queue.ItemKey{targetKey}, &stats)
		addErr = tbl.reconcileAddMissing(ctx, &view, tbl.stripeOf(ptr), []reconcileAdd{{
			Key:     targetKey,
			PtrHash: ptr.PointerHash(),
			Ptr:     ptr,
			HasPtr:  true,
		}}, &stats)
	}

	require.NoError(t, tbl.CancelPointer(ctx, ptr))
	tbl.wideCancelBetweenChunksHook = nil

	require.True(t, hookRan.Load(), "between-chunks hook must have fired")
	require.ErrorIs(t, hydrateErr, errColdRunWideCancelActive)
	require.NoError(t, dropErr)
	require.NoError(t, addErr)
	require.Equal(t, uint64(0), tbl.stagedRunCancelEpochLoad())
	require.Equal(t, int64(numRuns), tbl.evictedRunCount.Load())
	require.Equal(t, int64(numRuns), tbl.evictedPendingFinCount.Load())
	require.Equal(t, uint64(0), tbl.RunTrackerStats().Anomalies[RunTrackerAnomalyDuplicateFinalize])
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
	require.NoError(t, tbl.CheckRunTrackerAgainstTable(ctx))
}

// ============================================================================
// 11. Wide-cancel quiesce returns errApplyQuiesced and replays cleanly across
//     concurrent Truncate and failed RestoreFromCheckpoint.
// ============================================================================

func TestColdRunEviction_WideCancelQuiesceTruncateAndFailedRestore(t *testing.T) {
	ctx := context.Background()

	runScenario := func(t *testing.T, triggerQuiesce func(tbl *Table, wideLSN uint64) <-chan error) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
			o.FinalizePoolMaxBytes = 256
		})

		ptr := makeColdRunPtr(32, 320)
		const numRuns = MaxColdCancelBatch + 64
		for i := 0; i < numRuns; i++ {
			gid := makeColdRunGID(clk.NowMS(), uint64(8000+i))
			enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("wc-q-%d", i), gid, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
		}
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
		require.Equal(t, int64(numRuns), tbl.evictedRunCount.Load())

		baseLSN := tbl.AppliedLSN()
		wideLSN := baseLSN + 1
		payload := AppendMutations(nil, []Mutation{{
			Op:      OpCancelPointer,
			Pointer: ptr,
			NowMS:   clk.NowMS(),
		}})
		require.NoError(t, tbl.AddReplicated(wideLSN, payload))
		tbl.committed.Store(wideLSN)

		var (
			quiesceErrCh <-chan error
			hookCalls    atomic.Int32
		)
		tbl.wideCancelBetweenChunksHook = func() {
			if hookCalls.Add(1) != 1 {
				return
			}
			quiesceErrCh = triggerQuiesce(tbl, wideLSN)
			deadline := time.Now().Add(5 * time.Second)
			for tbl.applyQuiesceWaitersAtomic.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
		}

		require.NoError(t, tbl.Apply(wideLSN))
		tbl.wideCancelBetweenChunksHook = nil

		require.GreaterOrEqual(t, hookCalls.Load(), int32(2), "wide cancel must have quiesced on first attempt and retried to completion")
		require.NotNil(t, quiesceErrCh)
		<-quiesceErrCh

		require.Equal(t, wideLSN, tbl.AppliedLSN())
		require.Equal(t, uint64(0), tbl.stagedRunCancelEpochLoad())
		require.Equal(t, int64(numRuns), tbl.evictedPendingFinCount.Load())
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	}

	t.Run("concurrent_truncate", func(t *testing.T) {
		runScenario(t, func(tbl *Table, wideLSN uint64) <-chan error {
			ch := make(chan error, 1)
			go func() {
				tbl.Truncate(wideLSN)
				ch <- nil
			}()
			return ch
		})
	})

	t.Run("concurrent_failed_restore", func(t *testing.T) {
		var restoreErr atomic.Pointer[error]
		runScenario(t, func(tbl *Table, wideLSN uint64) <-chan error {
			ch := make(chan error, 1)
			// Build a checkpoint with a mismatched lease token prefix so
			// RestoreFromCheckpoint quiesces applyDraining, then fails pre-validation.
			badPayload := encodeCheckpointPayload(&ckptSnapshot{
				NextLeaseToken: (tbl.leaseTokenPrefix ^ (1 << 44)) | 1,
			})
			badCkpt := coldqueue.CheckpointData{
				CheckpointLSN: wideLSN,
				Payload:       badPayload,
			}
			go func() {
				err := tbl.RestoreFromCheckpoint(badCkpt)
				if err != nil {
					restoreErr.Store(&err)
				}
				ch <- err
			}()
			return ch
		})
		got := restoreErr.Load()
		require.NotNil(t, got)
		require.ErrorIs(t, *got, errBadCheckpoint)
	})

	t.Run("drainCommittedLocked_never_returns_nil_on_quiesce", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
			o.FinalizePoolMaxBytes = 256
		})
		ptr := makeColdRunPtr(33, 330)
		const numRuns = MaxColdCancelBatch + 32
		for i := 0; i < numRuns; i++ {
			gid := makeColdRunGID(clk.NowMS(), uint64(8500+i))
			enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("wc-dir-%d", i), gid, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
		}
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)

		baseLSN := tbl.AppliedLSN()
		wideLSN := baseLSN + 1
		payload := AppendMutations(nil, []Mutation{{
			Op:      OpCancelPointer,
			Pointer: ptr,
			NowMS:   clk.NowMS(),
		}})
		require.NoError(t, tbl.AddReplicated(wideLSN, payload))
		tbl.committed.Store(wideLSN)

		tbl.wideCancelBetweenChunksHook = func() {
			tbl.wideCancelBetweenChunksHook = nil
			tbl.applyQuiesceWaitersAtomic.Add(1)
		}
		tbl.cmu.Lock()
		dErr := tbl.drainCommittedLocked(wideLSN)
		tbl.cmu.Unlock()
		tbl.applyQuiesceWaitersAtomic.Add(-1)

		require.ErrorIs(t, dErr, errApplyQuiesced)
		require.Equal(t, baseLSN, tbl.AppliedLSN(), "appliedLSN must not advance on quiesced wide cancel")

		// Subsequent Apply retries and finishes cleanly.
		require.NoError(t, tbl.Apply(wideLSN))
		require.Equal(t, wideLSN, tbl.AppliedLSN())
		require.Equal(t, int64(numRuns), tbl.evictedPendingFinCount.Load())
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// ============================================================================
// 12. RestoreFromCheckpoint succeeds when > 2048 retired 't' and 'f' physical
//     keys precede the first live record.
// ============================================================================

func TestColdRunEviction_RestoreCheckpointPastRetiredRunAndFinalizeKeys(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, cq, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 64
	})

	ptr := makeColdRunPtr(34, 340)
	// Create 2 finalizing runs (1 materialized + 1 spilled 'f' + evicted 't')
	// with high GroupID / EnqueueLSN so our retired keys sort strictly BEFORE them.
	gidPin := makeColdRunGID(clk.NowMS()+1_000_000, 999_001)
	gidLive := makeColdRunGID(clk.NowMS()+1_000_000, 999_002)
	enqueueAndArmFOERun(t, ctx, tbl, ptr, "ret-pin", gidPin, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
	enqueueAndArmFOERun(t, ctx, tbl, ptr, "ret-live", gidLive, clk.NowMS(), clk.NowMS()+5000, false, [16]byte{})
	require.NoError(t, tbl.CancelPointer(ctx, ptr))

	// Write > 2048 retired 't' and 'f' entries with lexicographically smaller
	// GroupIDs and EnqueueLSNs into ColdIndex at two epochs before checkpointing.
	const retiredCount = MaxColdCancelPhysicalKeys + 256
	func() {
		tbl.coldGateMu.Lock()
		defer tbl.coldGateMu.Unlock()
		var retiredRuns []ColdRunMeta
		var retiredPFs []ColdPendingFinalize
		var retirePFKeys []ColdPendingFinalizeKey
		for i := 0; i < retiredCount; i++ {
			g := makeColdRunGID(1, uint64(i+1))
			retiredRuns = append(retiredRuns, ColdRunMeta{
				GroupID:         g,
				Scope:           ptr.Scope,
				FinalizeOnEmpty: true,
				Finalizing:      true,
				PendingFinalize: true,
				PendingFinLSN:   1,
			})
			retiredPFs = append(retiredPFs, ColdPendingFinalize{
				EnqueueLSN: 1,
				GroupID:    g,
				Scope:      ptr.Scope,
				AtMS:       clk.NowMS(),
			})
			retirePFKeys = append(retirePFKeys, ColdPendingFinalizeKey{
				EnqueueLSN: 1,
				GroupID:    g,
			})
		}
		baseView := tbl.coldRunWriteViewLocked()
		epWrite := tbl.allocStagedEpochLocked()
		require.NoError(t, tbl.coldIdx.WriteSpillBatch(epWrite, ColdSpillBatch{
			RunView:          baseView,
			Runs:             retiredRuns,
			PendingFinalizes: retiredPFs,
		}))
		tbl.publishStagedEpochLocked(epWrite)

		for i := range retiredRuns {
			retiredRuns[i].SpillEpoch = epWrite
		}
		retireView := tbl.coldRunWriteViewLocked()
		epRetire := tbl.allocStagedEpochLocked()
		require.NoError(t, tbl.coldIdx.WriteSpillBatch(epRetire, ColdSpillBatch{
			RunView:                retireView,
			RetireRuns:             retiredRuns,
			RetirePendingFinalizes: retirePFKeys,
		}))
		tbl.publishStagedEpochLocked(epRetire)
	}()

	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load())
	require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())

	// Restore onto a fresh table sharing the same ColdIndex: the live sample
	// check must scan past all > 2048 retired 't' and 'f' keys cleanly.
	tblRestored, err := NewTable(TableOptions{
		VShard:               1,
		Log:                  NewLocalLog(),
		Clock:                clk,
		Cold:                 cq,
		ColdIndex:            idx.ColdIndex,
		FinalizePoolMaxBytes: 64,
		PoisonOnFree:         true,
	})
	require.NoError(t, err)
	defer func() { _ = tblRestored.Close() }()
	require.NoError(t, tblRestored.RestoreFromCheckpoint(ckpt))
	require.Equal(t, tbl.RunTrackerDigest(), tblRestored.RunTrackerDigest())
	require.Equal(t, int64(1), tblRestored.evictedRunCount.Load())
	require.Equal(t, int64(1), tblRestored.evictedPendingFinCount.Load())
	require.NoError(t, tblRestored.VerifyRunTrackerInvariants())
}

// ============================================================================
// 13. Anti-starvation 1-slot progress scans past sleeping future 'f' entries
//     to materialize a due spilled 'f' entry.
// ============================================================================

func TestColdRunEviction_AntiStarvationScansPastFutureColdPendingFinalize(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 64 // 1 finalize slot
	})

	ptr := makeColdRunPtr(35, 350)
	fPtr := queue.FinalizePointer(ptr.Scope)
	now := clk.NowMS()

	// Enqueue & arm 1 pinned run + 70 sleeping future runs (spanning > 1 scan
	// page of 64) + 1 due run trailing behind them.
	const numFuture = 70
	gidPin := makeColdRunGID(now, 9000)
	enqueueAndArmFOERun(t, ctx, tbl, ptr, "as-pin", gidPin, now, now+5000, false, [16]byte{})

	futureGIDs := make([][16]byte, numFuture)
	for i := 0; i < numFuture; i++ {
		futureGIDs[i] = makeColdRunGID(now, uint64(9001+i))
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("as-fut-%d", i), futureGIDs[i], now, now+5000, false, [16]byte{})
	}
	gidDue := makeColdRunGID(now, 9999)
	enqueueAndArmFOERun(t, ctx, tbl, ptr, "as-due", gidDue, now, now+5000, false, [16]byte{})

	// Cancel gidPin first so it occupies the single materialized finalize slot,
	// then cancel the 70 future runs and finally gidDue (strictly highest EnqueueLSN).
	require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidPin, GroupScope: ptr.Scope.L4}))
	for _, fg := range futureGIDs {
		require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: fg, GroupScope: ptr.Scope.L4}))
	}
	require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gidDue, GroupScope: ptr.Scope.L4}))

	// Put the 1 materialized finalize job to sleep in the future so the finalize
	// pool is full with zero due hot F jobs.
	clPin, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    fPtr,
		MaxItems:   1,
		LeaseTTLMS: 5000,
		ClientID:   "w-as",
	})
	require.NoError(t, err)
	require.Len(t, clPin.Items, 1)
	require.Equal(t, gidPin, clPin.Items[0].GroupID)
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: clPin.Items[0].ItemIDHash,
		LeaseToken: clPin.Items[0].LeaseToken,
		NewAtMS:    now + 60_000,
		ClientID:   "w-as",
	}))

	// Stamp future AtMS on the 70 earlier-LSN pending finalizes, keeping gidDue due at now.
	dueEntry, ok := tbl.pendingFinalizes.PopByGroupID(gidDue)
	require.True(t, ok)
	for _, fg := range futureGIDs {
		pe, fOK := tbl.pendingFinalizes.PopByGroupID(fg)
		require.True(t, fOK)
		pe.AtMS = now + 60_000
		require.True(t, tbl.pendingFinalizes.PushBack(pe))
	}
	dueEntry.AtMS = now
	require.True(t, tbl.pendingFinalizes.PushBack(dueEntry))

	// Spill all 71 pending finalizes + finalizing runs into ColdIndex ('f'/'k').
	tbl.SetPersistedCommitLSN(ll.LastLSN())
	tbl.coldGateMu.Lock()
	spilled, err := tbl.spillPendingFinalizesUnderColdGateLocked(0)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, numFuture+1, spilled)
	require.Equal(t, 0, tbl.pendingFinalizes.Len())
	require.Equal(t, int64(numFuture+1), tbl.evictedPendingFinCount.Load())

	// Anti-starvation must scan across pages past all 70 sleeping future 'f'
	// entries and materialize gidDue into the 1 anti-starvation progress slot!
	mat, err := tbl.MaterializePendingFinalizes(1)
	require.NoError(t, err)
	require.Equal(t, 1, mat)
	require.Equal(t, int64(numFuture), tbl.evictedPendingFinCount.Load())

	clDue, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    fPtr,
		MaxItems:   1,
		LeaseTTLMS: 5000,
		ClientID:   "w-as",
	})
	require.NoError(t, err)
	require.Len(t, clDue.Items, 1)
	require.Equal(t, gidDue, clDue.Items[0].GroupID)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clDue.Items[0].ItemIDHash,
		LeaseToken: clDue.Items[0].LeaseToken,
		ClientID:   "w-as",
	}))
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
}

// ============================================================================
// 14. CommitLease singleton handoff and GroupID L4 reuse when the acked run
//     is still evicted in ColdIndex.
// ============================================================================

func TestColdRunEviction_CommitLeaseSingletonHandoffFromEvictedRun(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)

	ptr1 := makeColdRunPtr(36, 360)
	otherL4Ptr := makeColdRunPtr(37, 370)
	now := clk.NowMS()

	// Case 1: Provisional claim keeps acked singleton run evicted; CommitLease
	// hands off the same singleton key to a successor run.
	runAck1 := makeColdRunGID(now, 10001)
	runNext1 := makeColdRunGID(now, 10002)
	sgl1 := queue.HashSingletonKey("handoff-evicted-sgl-1")
	enq1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("handoff-ack-1"),
		GroupID:          runAck1,
		AtMS:             now,
		Payload:          []byte("a1"),
		SingletonKeyHash: sgl1,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load())

	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		ClientID:    "w-handoff",
	})
	require.NoError(t, err)
	require.Len(t, cl1.Items, 1)
	require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: enq1.ItemIDHash,
		LeaseToken: cl1.Items[0].LeaseToken,
		LeaseTTLMS: 5000,
		ClientID:   "w-handoff",
	}))
	require.Equal(t, int64(1), tbl.evictedRunCount.Load(), "acked run must still be evicted before CommitLease")

	resps1, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: enq1.ItemIDHash, LeaseToken: cl1.Items[0].LeaseToken, ClientID: "w-handoff"},
		Next: []queue.EnqueueReq{{
			Pointer:          ptr1,
			ItemID:           []byte("handoff-succ-1"),
			GroupID:          runNext1,
			AtMS:             now + 5000,
			Payload:          []byte("s1"),
			SingletonKeyHash: sgl1,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}},
	})
	require.NoError(t, err)
	require.Len(t, resps1, 1)
	owner1, held1, err := tbl.GetSingletonRunID(ptr1.Scope.L4, sgl1)
	require.NoError(t, err)
	require.True(t, held1)
	require.Equal(t, runNext1, owner1)

	// Case 2: Acking the sole job of a non-FOE evicted run frees its GroupID,
	// allowing CommitLease to reuse the same GroupID on a different Scope.L4.
	runAck2 := makeColdRunGID(now, 10003)
	sgl2a := queue.HashSingletonKey("handoff-evicted-sgl-2a")
	sgl2b := queue.HashSingletonKey("handoff-evicted-sgl-2b")
	enq2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("handoff-ack-2"),
		GroupID:          runAck2,
		AtMS:             now,
		Payload:          []byte("a2"),
		SingletonKeyHash: sgl2a,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
	require.Equal(t, int64(2), tbl.evictedRunCount.Load())

	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		ClientID:    "w-handoff",
	})
	require.NoError(t, err)
	require.Len(t, cl2.Items, 1)
	require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: enq2.ItemIDHash,
		LeaseToken: cl2.Items[0].LeaseToken,
		LeaseTTLMS: 5000,
		ClientID:   "w-handoff",
	}))
	require.Equal(t, int64(2), tbl.evictedRunCount.Load())

	resps2, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: enq2.ItemIDHash, LeaseToken: cl2.Items[0].LeaseToken, ClientID: "w-handoff"},
		Next: []queue.EnqueueReq{{
			Pointer:          otherL4Ptr,
			ItemID:           []byte("handoff-succ-2"),
			GroupID:          runAck2,
			AtMS:             now + 5000,
			Payload:          []byte("s2"),
			SingletonKeyHash: sgl2b,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}},
	})
	require.NoError(t, err)
	require.Len(t, resps2, 1)
	owner2, held2, err := tbl.GetSingletonRunID(otherL4Ptr.Scope.L4, sgl2b)
	require.NoError(t, err)
	require.True(t, held2)
	require.Equal(t, runAck2, owner2)

	// Case 3: When the evicted run has NormalJobs == 2, acking 1 item does NOT
	// release its lock and CommitLease must still reject with ErrSingletonExists.
	runAck3 := makeColdRunGID(now, 10004)
	sgl3 := queue.HashSingletonKey("handoff-evicted-sgl-3")
	enq3a, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("handoff-multi-3a"),
		GroupID:          runAck3,
		AtMS:             now,
		Payload:          []byte("3a"),
		SingletonKeyHash: sgl3,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr1,
		ItemID:           []byte("handoff-multi-3b"),
		GroupID:          runAck3,
		AtMS:             now + 5000,
		Payload:          []byte("3b"),
		SingletonKeyHash: sgl3,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)

	cl3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		ClientID:    "w-handoff",
	})
	require.NoError(t, err)
	require.Len(t, cl3.Items, 1)
	require.Equal(t, enq3a.ItemIDHash, cl3.Items[0].ItemIDHash)
	require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: enq3a.ItemIDHash,
		LeaseToken: cl3.Items[0].LeaseToken,
		LeaseTTLMS: 5000,
		ClientID:   "w-handoff",
	}))

	_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: enq3a.ItemIDHash, LeaseToken: cl3.Items[0].LeaseToken, ClientID: "w-handoff"},
		Next: []queue.EnqueueReq{{
			Pointer:          ptr1,
			ItemID:           []byte("handoff-conflict-3"),
			GroupID:          makeColdRunGID(now, 10005),
			AtMS:             now,
			Payload:          []byte("c3"),
			SingletonKeyHash: sgl3,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}},
	})
	require.ErrorIs(t, err, queue.ErrSingletonExists)
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
}

// ============================================================================
// 15. Checkpoint drains pendingRunIdxDeletes when pendingIdxDeletes is empty,
//     and preserves lastColdIdxRetryErr until pendingRunIdxDeletes is empty.
// ============================================================================

type failingDeleteRunKeysColdIndex struct {
	ColdIndex
	failErr atomic.Pointer[error]
}

func (f *failingDeleteRunKeysColdIndex) DeleteRunKeys(upToEpoch uint64, keys ColdRunDeleteKeys) error {
	if ep := f.failErr.Load(); ep != nil && *ep != nil {
		return *ep
	}
	return f.ColdIndex.DeleteRunKeys(upToEpoch, keys)
}

func TestColdRunEviction_CheckpointDrainsPendingRunIdxDeletesAlone(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(1212))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	baseIdx := openColdRunTestIndex(t, coldRunBackendPebbleDisk)
	wrapIdx := &failingDeleteRunKeysColdIndex{ColdIndex: baseIdx}
	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:                     1,
		Log:                        ll,
		Clock:                      clk,
		Cold:                       cq,
		ColdIndex:                  wrapIdx,
		MaxKHot:                    2,
		MinKHot:                    0,
		AllowZeroMinKHot:           true,
		DisableColdPointerEviction: true,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)

	ptr := makeColdRunPtr(38, 380)
	gid := makeColdRunGID(clk.NowMS(), 11001)
	sk := queue.HashSingletonKey("drain-run-del-sgl")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("drain-run-del-1"),
		GroupID:          gid,
		AtMS:             clk.NowMS() + 5000,
		Payload:          []byte("p"),
		SingletonKeyHash: sk,
		HasSingletonKey:  true,
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
	require.Equal(t, int64(1), tbl.evictedRunCount.Load())

	// Hydrate the run so pendingRunIdxDeletes is non-empty while pendingIdxDeletes is empty.
	tbl.coldGateMu.Lock()
	h, err := tbl.hydrateColdRunsUnderColdGateLocked([][16]byte{gid}, nil)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, 1, h)
	tbl.coldGateMu.Lock()
	require.Empty(t, tbl.pendingIdxDeletes)
	require.NotEmpty(t, tbl.pendingRunIdxDeletes)
	tbl.coldGateMu.Unlock()

	// Inject a retryable error on DeleteRunKeys during checkpoint 1.
	retryErr := fmt.Errorf("transient run key delete failure: %w", ErrColdIndexDraining)
	wrapIdx.failErr.Store(&retryErr)
	_, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	tbl.coldGateMu.Lock()
	require.NotEmpty(t, tbl.pendingRunIdxDeletes, "failed DeleteRunKeys must retain batch")
	tbl.coldGateMu.Unlock()
	require.ErrorIs(t, tbl.LastColdIdxError(), retryErr)

	// Advance LSN so a second checkpoint runs while DeleteRunKeys is still failing:
	// lastColdIdxRetryErr must NOT be cleared while pendingRunIdxDeletes is non-empty.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("drain-run-del-2"),
		GroupID: makeColdRunGID(clk.NowMS(), 11002),
		AtMS:    clk.NowMS() + 5000,
		Payload: []byte("payload-2"),
	})
	require.NoError(t, err)
	tbl.SetPersistedCommitLSN(ll.LastLSN())
	_, wrote, err = tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.ErrorIs(t, tbl.LastColdIdxError(), retryErr)

	// Clear injected error and cut checkpoint 3: pendingRunIdxDeletes must drain
	// even though pendingIdxDeletes is empty, and lastColdIdxRetryErr clears.
	wrapIdx.failErr.Store(nil)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("drain-run-del-3"),
		GroupID: makeColdRunGID(clk.NowMS(), 11003),
		AtMS:    clk.NowMS() + 5000,
		Payload: []byte("p3"),
	})
	require.NoError(t, err)
	tbl.SetPersistedCommitLSN(ll.LastLSN())
	_, wrote, err = tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)

	tbl.coldGateMu.Lock()
	require.Empty(t, tbl.pendingIdxDeletes)
	require.Empty(t, tbl.pendingRunIdxDeletes)
	tbl.coldGateMu.Unlock()
	require.NoError(t, tbl.LastColdIdxError())
}

// ============================================================================
// 16. reconcileFinalizeScan finds orphaned spilled 'f' when DRAM
//     pendingFinalizes is empty, reports oldestQueuedFinalizeAtMS, and rejects
//     stale TOCTOU after normal drain.
// ============================================================================

func TestColdRunEviction_ReconcileFinalizeScanSpilledOrphanAndTOCTOU(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 64
	})

	ptr := makeColdRunPtr(39, 390)
	now := clk.NowMS()
	gidPin := makeColdRunGID(now, 12001)
	gidOrphan := makeColdRunGID(now, 12002)
	gidHealthy := makeColdRunGID(now, 12003)
	for i, gid := range [][16]byte{gidPin, gidOrphan, gidHealthy} {
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("rec-fin-%d", i), gid, now, now+5000, false, [16]byte{})
	}
	require.NoError(t, tbl.CancelPointer(ctx, ptr))

	// Spill gidOrphan and gidHealthy to ColdIndex ('f'/'k' + 't') so DRAM
	// pendingFinalizes.Len() == 0!
	tbl.SetPersistedCommitLSN(ll.LastLSN())
	tbl.coldGateMu.Lock()
	spilled, err := tbl.spillPendingFinalizesUnderColdGateLocked(0)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, 2, spilled)
	require.Equal(t, 0, tbl.pendingFinalizes.Len())
	require.Equal(t, int64(2), tbl.evictedPendingFinCount.Load())

	// Corrupt ColdIndex by retiring ONLY gidOrphan's 't' record (leaving its
	// spilled 'f'/'k' record live with DRAM pendingFinalizes.Len() == 0).
	tbl.coldGateMu.Lock()
	view := tbl.coldRunWriteViewLocked()
	orphanMeta, ok, err := tbl.coldIdx.GetColdRun(gidOrphan, view.MaxValidEpoch, view.Aborted)
	require.NoError(t, err)
	require.True(t, ok)
	ep := tbl.allocStagedEpochLocked()
	require.NoError(t, tbl.coldIdx.WriteSpillBatch(ep, ColdSpillBatch{
		RunView:    view,
		RetireRuns: []ColdRunMeta{orphanMeta},
	}))
	tbl.publishStagedEpochLocked(ep)
	tbl.runs.applyColdRunCancelDelta(coldRunCancelDelta{
		DigestDelta: trackerDigest{-coldRunDigest(&orphanMeta)[0], -coldRunDigest(&orphanMeta)[1]},
		RunDelta:    -1,
		FOEDelta:    -1,
	})
	tbl.evictedRunCount.Store(tbl.runs.evictedRunCountVal())
	tbl.coldGateMu.Unlock()

	// CheckRunTrackerAgainstTable must detect the orphaned spilled 'f' entry.
	require.Error(t, tbl.CheckRunTrackerAgainstTable(ctx))

	// ReconcileRunTracker must reach the ColdIndex 'f' scan even though DRAM
	// pendingFinalizes.Len() == 0, retrack gidOrphan, and populate OldestQueuedFinalizeAtMS.
	stats, err := tbl.ReconcileRunTracker(ctx, ReconcileOptions{
		MaxRuns:        64,
		MaxItems:       256,
		StripesPerPass: queue.StripeCount,
	})
	require.NoError(t, err)
	require.Equal(t, 1, stats.Staged[ReconcileKindRetrackFinalize])
	require.Greater(t, tbl.RunTrackerStats().OldestQueuedFinalizeAtMS, int64(0))

	insOrphan, err := tbl.InspectRunErr(ptr.Scope.L4, gidOrphan)
	require.NoError(t, err)
	require.True(t, insOrphan.Tracked && insOrphan.Finalizing)
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
	require.NoError(t, tbl.CheckRunTrackerAgainstTable(ctx))

	// Drain all 3 finalize jobs cleanly and verify subsequent reconcile pass
	// reports zero spurious RetrackFinalize findings.
	fPtr := queue.FinalizePointer(ptr.Scope)
	acked := 0
	for acked < 3 {
		_, _ = tbl.MaterializePendingFinalizes(16)
		cl, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    fPtr,
			MaxItems:   4,
			LeaseTTLMS: 5000,
			ClientID:   "w-rec",
		})
		require.NoError(t, cErr)
		require.NotEmpty(t, cl.Items)
		for _, it := range cl.Items {
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "w-rec",
			}))
			acked++
		}
	}
	foundBefore := tbl.RunTrackerStats().Found[ReconcileKindRetrackFinalize]
	statsAfter, err := tbl.ReconcileRunTracker(ctx, ReconcileOptions{
		MaxRuns:        64,
		MaxItems:       256,
		StripesPerPass: queue.StripeCount,
	})
	require.NoError(t, err)
	require.Equal(t, 0, statsAfter.Staged[ReconcileKindRetrackFinalize])
	require.Equal(t, foundBefore, tbl.RunTrackerStats().Found[ReconcileKindRetrackFinalize])
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
}

// ============================================================================
// 17. ErrColdIndexDraining propagation on Enqueue & CommitLease, plus reverse
//     replica parity (resident leader vs evicted follower).
// ============================================================================

func TestColdRunEviction_DrainingErrorPropagationAndReverseReplicaParity(t *testing.T) {
	ctx := context.Background()

	t.Run("draining_error_on_enqueue_and_commit_lease", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(1313))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		baseIdx := NewMemColdIndex()
		defer func() { _ = baseIdx.Close() }()
		failIdx := &failingSingletonColdIndex{ColdIndex: baseIdx}
		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:           1,
			Log:              ll,
			Clock:            clk,
			Cold:             cq,
			ColdIndex:        failIdx,
			MaxKHot:          2,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)

		ptr1 := makeColdRunPtr(40, 400)
		ptr2 := makeColdRunPtr(40, 401)
		gidEv := makeColdRunGID(clk.NowMS(), 13001)
		skEv := queue.HashSingletonKey("drain-enq-sgl")
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr1,
			ItemID:           []byte("drain-ev-1"),
			GroupID:          gidEv,
			AtMS:             clk.NowMS() + 5000,
			Payload:          []byte("p"),
			SingletonKeyHash: skEv,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		require.NoError(t, err)
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr1)
		require.Equal(t, int64(1), tbl.evictedRunCount.Load())

		// Enqueue an unrelated claimable item for CommitLease test.
		enqLease, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte("drain-lease-1"),
			GroupID: makeColdRunGID(clk.NowMS(), 13002),
			AtMS:    clk.NowMS(),
			Payload: []byte("l"),
		})
		require.NoError(t, err)
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr2,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w-drain",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)

		drainErr := ErrColdIndexDraining
		failIdx.failErr.Store(&drainErr)

		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr1,
			ItemID:           []byte("drain-new-sgl"),
			GroupID:          makeColdRunGID(clk.NowMS(), 13003),
			AtMS:             clk.NowMS(),
			Payload:          []byte("x"),
			SingletonKeyHash: skEv,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		require.ErrorIs(t, err, ErrColdIndexDraining)

		_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{ItemIDHash: enqLease.ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w-drain"},
			Next: []queue.EnqueueReq{{
				Pointer:          ptr1,
				ItemID:           []byte("drain-commit-succ"),
				GroupID:          makeColdRunGID(clk.NowMS(), 13004),
				AtMS:             clk.NowMS(),
				Payload:          []byte("y"),
				SingletonKeyHash: skEv,
				HasSingletonKey:  true,
				TrackSingleton:   true,
			}},
		})
		require.ErrorIs(t, err, ErrColdIndexDraining)
	})

	t.Run("reverse_replica_parity_resident_leader_evicted_follower", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
		leader, _, _, _, _ := newColdRunTestTable(t, coldRunBackendMem, func(o *TableOptions) {
			o.DisableColdRunEviction = true
			o.FinalizePoolMaxBytes = 64
			o.Clock = clk
		})
		follower, llF, _, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
			o.DisableColdRunEviction = false
			o.FinalizePoolMaxBytes = 64
			o.Clock = clk
		})

		var nextLSN uint64
		replicate := func(muts ...Mutation) {
			nextLSN++
			lsn := nextLSN
			p := AppendMutations(nil, muts)
			require.NoError(t, leader.AddReplicated(lsn, p))
			leader.AdvanceCommit(lsn)
			require.NoError(t, leader.Apply(lsn))
			require.NoError(t, follower.AddReplicated(lsn, p))
			follower.AdvanceCommit(lsn)
			require.NoError(t, follower.Apply(lsn))
		}
		evictFollower := func(ptrs ...queue.PointerKey) {
			forceSpillAndEvictAllRuns(t, follower, llF, ptrs...)
		}
		assertParity := func(label string) {
			require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "digest mismatch at %s", label)
			require.True(t, RunTrackerSnapshotsEqual(leader.RunTrackerSnapshot(), follower.RunTrackerSnapshot()), "run snapshot mismatch at %s", label)
			require.True(t, SingletonSnapshotsEqual(leader.SingletonSnapshot(), follower.SingletonSnapshot()), "singleton snapshot mismatch at %s", label)
			require.NoError(t, leader.VerifyRunTrackerInvariants(), "leader invariants at %s", label)
			require.NoError(t, follower.VerifyRunTrackerInvariants(), "follower invariants at %s", label)
			require.NoError(t, leader.CheckRunTrackerAgainstTable(ctx), "leader check at %s", label)
			require.NoError(t, follower.CheckRunTrackerAgainstTable(ctx), "follower check at %s", label)
			require.Equal(t, int64(0), leader.evictedRunCount.Load(), "leader must stay 100%% resident at %s", label)
		}

		ptr1 := makeColdRunPtr(41, 410)
		ptr2 := makeColdRunPtr(41, 411)
		fPtr := queue.FinalizePointer(ptr1.Scope)
		now := clk.NowMS()

		// 1. Enqueue multiple runs (FOE + singleton) and evict all on follower.
		gids := make([][16]byte, 8)
		ids := make([][]byte, 8)
		keys := make([]queue.ItemKey, 8)
		sgls := make([][16]byte, 8)
		for i := range gids {
			gids[i] = makeColdRunGID(now, uint64(14000+i))
			ids[i] = []byte(fmt.Sprintf("rev-item-%d", i))
			keys[i] = queue.HashItemID(ids[i])
			sgls[i] = queue.HashSingletonKey(fmt.Sprintf("rev-sgl-%d", i))
			replicate(Mutation{
				Op:               OpEnqueue,
				Pointer:          ptr1,
				GroupID:          gids[i],
				ItemID:           ids[i],
				ItemIDHash:       keys[i],
				AtMS:             now,
				NowMS:            now,
				Flags:            queue.ItemFlagFinalizeOnEmpty,
				SingletonKeyHash: sgls[i],
				HasSingletonKey:  true,
				TrackSingleton:   true,
			})
			// Claim non-provisionally and requeue to arm FOE on both replicas.
			tok := uint64(1000 + i)
			replicate(Mutation{
				Op:             OpClaim,
				Pointer:        ptr1,
				GroupID:        gids[i],
				ItemID:         ids[i],
				ItemIDHash:     keys[i],
				AtMS:           now,
				Flags:          queue.ItemFlagFinalizeOnEmpty,
				LeaseToken:     tok,
				LeaseExpiresAt: now + 10_000,
				NowMS:          now,
				ClientID:       []byte("arm"),
			})
			replicate(Mutation{
				Op:         OpRequeue,
				ItemIDHash: keys[i],
				LeaseToken: tok,
				AtMS:       now + 5000,
				NowMS:      now,
			})
		}
		evictFollower(ptr1)
		require.Equal(t, int64(8), follower.evictedRunCount.Load())
		assertParity("after_initial_evict")

		// 2. OpReleaseSingleton against evicted follower run.
		replicate(Mutation{
			Op:               OpReleaseSingleton,
			GroupScope:       ptr1.Scope.L4,
			SingletonKeyHash: sgls[0],
			GroupID:          gids[0],
		})
		evictFollower(ptr1)
		assertParity("after_release_singleton")

		// 3. OpMutateItemByID (update + delete) against evicted follower run.
		replicate(Mutation{
			Op:            OpMutateItemByID,
			ItemIDHash:    keys[1],
			MutateHasAtMS: true,
			AtMS:          now + 20_000,
			NowMS:         now,
		})
		evictFollower(ptr1)
		replicate(Mutation{
			Op:           OpMutateItemByID,
			ItemIDHash:   keys[1],
			MutateDelete: true,
			NowMS:        now,
		})
		evictFollower(ptr1)
		assertParity("after_mutate_delete")

		// 4. OpCancelItem & OpCancelGroup against evicted follower runs -> spills 'f'/'k'.
		replicate(Mutation{Op: OpCancelItem, Pointer: ptr1, GroupID: gids[2], ItemIDHash: keys[2], NowMS: now})
		replicate(Mutation{Op: OpCancelGroup, GroupID: gids[3], NowMS: now})
		evictFollower(ptr1)
		require.GreaterOrEqual(t, follower.evictedPendingFinCount.Load(), int64(2))
		assertParity("after_cancel_item_and_group")

		// 5. Follower OpClaim(F) + OpAckLease(F) directly against spilled 'f'/'k'.
		fKey3 := queue.FinalizeItemKey(gids[3])
		replicate(Mutation{
			Op:             OpClaim,
			Pointer:        fPtr,
			GroupID:        gids[3],
			ItemID:         queue.FinalizeItemID(gids[3]),
			ItemIDHash:     fKey3,
			Flags:          queue.ItemFlagFinalize,
			LeaseToken:     777001,
			LeaseExpiresAt: now + 5000,
			NowMS:          now,
			ClientID:       []byte("fin"),
		})
		replicate(Mutation{
			Op:         OpAckLease,
			ItemIDHash: fKey3,
			LeaseToken: 777001,
			NowMS:      now,
		})
		assertParity("after_claim_and_ack_spilled_f")

		// 6. Multi-mutation CommitLease (OpAckLease + OpEnqueue handoff) against evicted follower.
		clk.Advance(6 * time.Second)
		now = clk.NowMS()
		tok4 := uint64(777002)
		replicate(Mutation{
			Op:             OpClaim,
			Pointer:        ptr1,
			GroupID:        gids[4],
			ItemID:         ids[4],
			ItemIDHash:     keys[4],
			AtMS:           now - 1000,
			Flags:          queue.ItemFlagFinalizeOnEmpty,
			LeaseToken:     tok4,
			LeaseExpiresAt: now + 10_000,
			NowMS:          now,
			ClientID:       []byte("cl"),
		})
		succID := []byte("rev-commit-succ")
		succKey := queue.HashItemID(succID)
		succGID := makeColdRunGID(now, 14999)
		replicate(
			Mutation{Op: OpAckLease, ItemIDHash: keys[4], LeaseToken: tok4, NowMS: now},
			Mutation{
				Op:               OpEnqueue,
				Pointer:          ptr2,
				GroupID:          succGID,
				ItemID:           succID,
				ItemIDHash:       succKey,
				AtMS:             now + 5000,
				NowMS:            now,
				SingletonKeyHash: sgls[4],
				HasSingletonKey:  true,
				TrackSingleton:   true,
			},
		)
		evictFollower(ptr1, ptr2)
		assertParity("after_commit_lease_batch")

		// 7. OpReconcileRun(ReconcileKindAddMissing) moving a job counted under an
		//    evicted run (cross-run 'u' hydration on follower).
		replicate(Mutation{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       gids[5],
			Pointer:       fPtr,
			NowMS:         now,
			Payload:       encodeReconcileAdds([]reconcileAdd{{Key: succKey, PtrHash: ptr2.PointerHash()}}),
		})
		// Restore succKey back to succGID so table and tracker agree before final check.
		replicate(Mutation{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindDropMissing,
			GroupID:       gids[5],
			Pointer:       fPtr,
			NowMS:         now,
			Payload:       encodeReconcileKeys([]queue.ItemKey{succKey}),
		})
		replicate(Mutation{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       succGID,
			Pointer:       fPtr,
			NowMS:         now,
			Payload:       encodeReconcileAdds([]reconcileAdd{{Key: succKey, PtrHash: ptr2.PointerHash()}}),
		})
		evictFollower(ptr1, ptr2)

		// 8. OpCancelPointer + OpBulkCancel wide cancels on evicted follower runs.
		replicate(Mutation{Op: OpCancelPointer, Pointer: ptr1, NowMS: now})
		replicate(Mutation{Op: OpBulkCancel, GroupScope: ptr2.Scope.L4, StartMS: now - 1000, EndMS: now + 1000, NowMS: now})
		assertParity("after_wide_cancels")

		// 9. OpTrackerDigest check across resident leader & evicted follower.
		for round := 0; round < 3; round++ {
			leader.runs.mu.RLock()
			prevLSN, prevDig := leader.runs.digestLSN, leader.runs.digestAt
			leader.runs.mu.RUnlock()
			m := Mutation{Op: OpTrackerDigest, EnqueueLSN: prevLSN}
			binary.LittleEndian.PutUint64(m.GroupID[0:8], prevDig[0])
			binary.LittleEndian.PutUint64(m.GroupID[8:16], prevDig[1])
			replicate(m)
		}
		require.GreaterOrEqual(t, follower.RunTrackerStats().DigestChecks, uint64(2))
		require.Equal(t, uint64(0), follower.RunTrackerStats().DigestMismatches)
		assertParity("final")
	})
}

var _ = sync.Mutex{}

type coldRunScanProbeIndex struct {
	ColdIndex
	scopeListCalls  atomic.Int64
	scopeBudgetHits atomic.Int64
	pendingPhysKeys atomic.Int64
}

func (p *coldRunScanProbeIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, ep uint64, ab []EpochRange) (ColdRunByScopeTSListResult, error) {
	p.scopeListCalls.Add(1)
	res, err := p.ColdIndex.ListColdRunsByScopeTS(opts, ep, ab)
	if res.HitPhysicalBudget {
		p.scopeBudgetHits.Add(1)
	}
	return res, err
}

func (p *coldRunScanProbeIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, ep uint64, ab []EpochRange) (ColdPendingFinalizeListResult, error) {
	res, err := p.ColdIndex.ListColdPendingFinalizes(opts, ep, ab)
	p.pendingPhysKeys.Add(int64(res.PhysicalKeysExamined))
	return res, err
}

type coldRunSpillPauseIndex struct {
	ColdIndex
	matchPending bool
	ready        chan struct{}
	resume       chan struct{}
	fired        atomic.Bool
}

func (b *coldRunSpillPauseIndex) WriteSpillBatch(ep uint64, batch ColdSpillBatch) error {
	err := b.ColdIndex.WriteSpillBatch(ep, batch)
	shouldPause := (b.matchPending && len(batch.PendingFinalizes) > 0) || (!b.matchPending && len(batch.Runs) > 0 && len(batch.PendingFinalizes) == 0)
	if shouldPause && b.fired.CompareAndSwap(false, true) {
		close(b.ready)
		<-b.resume
	}
	return err
}

type coldRunPeekHookIndex struct {
	ColdIndex
	onGetPtrMeta func()
}

func (w *coldRunPeekHookIndex) GetPointerMeta(l4 [16]byte, ph coldqueue.PointerHash, ep uint64, ab []EpochRange) (ColdPointerMeta, bool, error) {
	if w.onGetPtrMeta != nil {
		fn := w.onGetPtrMeta
		w.onGetPtrMeta = nil
		fn()
	}
	return w.ColdIndex.GetPointerMeta(l4, ph, ep, ab)
}

type coldRunFailListAllIndex struct {
	ColdIndex
	err error
}

func (w *coldRunFailListAllIndex) ListColdRunsAll(ColdRunListAllOptions, uint64, []EpochRange) (ColdRunListAllResult, error) {
	return ColdRunListAllResult{}, w.err
}

// TestColdRunEviction_PartialScopeReplicaParity verifies that partial-to-full
// ScopePath enrichment is strictly per-run and deterministic across resident
// and evicted replicas in both eviction directions, for both CancelPointer and
// BulkCancel, with an intervening checkpoint, and across finalize claim/ack.
func TestColdRunEviction_PartialScopeReplicaParity(t *testing.T) {
	ctx := context.Background()

	type testCase struct {
		name          string
		evictOnLeader bool
		useBulkCancel bool
		ckptMidway    bool
		selfEnrichG1  bool
	}
	cases := []testCase{
		{name: "evict_follower_cancel_ptr", evictOnLeader: false, useBulkCancel: false, ckptMidway: false, selfEnrichG1: false},
		{name: "evict_leader_cancel_ptr", evictOnLeader: true, useBulkCancel: false, ckptMidway: true, selfEnrichG1: false},
		{name: "evict_follower_bulk_cancel_ckpt", evictOnLeader: false, useBulkCancel: true, ckptMidway: true, selfEnrichG1: false},
		{name: "evict_leader_bulk_cancel_self_enrich", evictOnLeader: true, useBulkCancel: true, ckptMidway: true, selfEnrichG1: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			leader, lLog, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
			follower, fLog, _, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)

			var lsn uint64
			apply := func(m Mutation) {
				lsn++
				p := AppendMutations(nil, []Mutation{m})
				for _, tbl := range []*Table{leader, follower} {
					require.NoError(t, tbl.AddReplicated(lsn, p))
					tbl.AdvanceCommit(lsn)
					require.NoError(t, tbl.Apply(lsn))
				}
			}
			assertParity := func(label string) {
				t.Helper()
				require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest(), "digest mismatch at %s", label)
				lSnap, err := leader.RunTrackerSnapshotErr()
				require.NoError(t, err)
				fSnap, err := follower.RunTrackerSnapshotErr()
				require.NoError(t, err)
				require.True(t, RunTrackerSnapshotsEqual(lSnap, fSnap), "snapshot mismatch at %s", label)
				require.NoError(t, leader.VerifyRunTrackerInvariants(), "leader invariants at %s", label)
				require.NoError(t, follower.VerifyRunTrackerInvariants(), "follower invariants at %s", label)
			}

			now := clk.NowMS()
			fullPtr := makeColdRunPtr(12, 2)
			partialPtr := makeColdRunPtr(12, 1)
			partialPtr.Scope.L1 = [16]byte{}
			gid1 := makeColdRunGID(now, 42)
			gid2 := makeColdRunGID(now, 43)
			item1Key := queue.HashItemID([]byte("g1-start"))

			apply(Mutation{Op: OpEnqueue, Pointer: partialPtr, GroupID: gid1, ItemID: []byte("g1-start"), ItemIDHash: item1Key, AtMS: now, NowMS: now, Flags: queue.ItemFlagFinalizeOnEmpty})
			apply(Mutation{Op: OpClaim, Pointer: partialPtr, GroupID: gid1, ItemID: []byte("g1-start"), ItemIDHash: item1Key, AtMS: now, NowMS: now, Flags: queue.ItemFlagFinalizeOnEmpty, LeaseToken: 31, LeaseExpiresAt: now + 10_000, ClientID: []byte("arm")})
			apply(Mutation{Op: OpRequeue, ItemIDHash: item1Key, LeaseToken: 31, AtMS: now + 5000, NowMS: now})

			if tc.evictOnLeader {
				forceSpillAndEvictAllRuns(t, leader, lLog, partialPtr)
				require.Equal(t, int64(1), leader.evictedRunCount.Load())
				require.Equal(t, int64(0), follower.evictedRunCount.Load())
			} else {
				forceSpillAndEvictAllRuns(t, follower, fLog, partialPtr)
				require.Equal(t, int64(1), follower.evictedRunCount.Load())
				require.Equal(t, int64(0), leader.evictedRunCount.Load())
			}
			assertParity("after_g1_evict")

			// Unrelated run G2 under the same L4 supplies full L1..L3; must NOT mutate G1's scope.
			apply(Mutation{
				Op:               OpEnqueue,
				Pointer:          fullPtr,
				GroupID:          gid2,
				ItemID:           []byte("g2-item"),
				ItemIDHash:       queue.HashItemID([]byte("g2-item")),
				AtMS:             now + 50_000,
				NowMS:            now,
				HasSingletonKey:  true,
				TrackSingleton:   true,
				SingletonKeyHash: queue.HashSingletonKey("g2-sgl"),
			})
			assertParity("after_g2_full_scope_enqueue")

			wantG1Scope := partialPtr.Scope
			if tc.selfEnrichG1 {
				// G1 itself receives a full-scope job: both replicas hydrate G1 and enrich G1 deterministically.
				g1FullPtr := makeColdRunPtr(12, 1)
				item1bKey := queue.HashItemID([]byte("g1-full"))
				apply(Mutation{Op: OpEnqueue, Pointer: g1FullPtr, GroupID: gid1, ItemID: []byte("g1-full"), ItemIDHash: item1bKey, AtMS: now + 5000, NowMS: now})
				wantG1Scope = g1FullPtr.Scope
				assertParity("after_g1_self_enrich")
				if tc.evictOnLeader {
					forceSpillAndEvictAllRuns(t, leader, lLog, partialPtr, g1FullPtr)
				} else {
					forceSpillAndEvictAllRuns(t, follower, fLog, partialPtr, g1FullPtr)
				}
			}

			if tc.ckptMidway {
				target, targetLog := follower, fLog
				if tc.evictOnLeader {
					target, targetLog = leader, lLog
				}
				target.SetPersistedCommitLSN(lsn)
				_ = targetLog
				ck, wrote, err := target.SpillAndCheckpoint(ctx, lsn)
				require.NoError(t, err)
				require.True(t, wrote)
				require.NoError(t, target.RestoreFromCheckpoint(ck))
				assertParity("after_midway_checkpoint_restore")
			}

			if tc.useBulkCancel {
				apply(Mutation{Op: OpBulkCancel, GroupScope: partialPtr.Scope.L4, StartMS: now - 1000, EndMS: now + 1000, NowMS: now})
			} else {
				apply(Mutation{Op: OpCancelPointer, Pointer: partialPtr, NowMS: now})
			}
			assertParity("after_cancel")

			fk := queue.FinalizeItemKey(gid1)
			lItem, err := leader.GetItem(ctx, fk)
			require.NoError(t, err)
			fItem, err := follower.GetItem(ctx, fk)
			require.NoError(t, err)
			require.Equal(t, queue.FinalizePointer(wantG1Scope), lItem.Pointer)
			require.Equal(t, lItem.Pointer, fItem.Pointer, "leader and follower must compute identical FinalizePointer")

			apply(Mutation{
				Op:             OpClaim,
				Pointer:        lItem.Pointer,
				ItemIDHash:     fk,
				GroupID:        gid1,
				ItemID:         queue.FinalizeItemID(gid1),
				Flags:          queue.ItemFlagFinalize,
				AtMS:           now,
				NowMS:          now,
				LeaseToken:     32,
				LeaseExpiresAt: now + 10_000,
				ClientID:       []byte("fin"),
			})
			_, lClaimed := leader.inProg.Get(fk)
			_, fClaimed := follower.inProg.Get(fk)
			require.True(t, lClaimed && fClaimed, "both replicas must claim F cleanly")
			assertParity("after_claim_f")

			apply(Mutation{Op: OpAckLease, ItemIDHash: fk, LeaseToken: 32, NowMS: now, ClientID: []byte("fin")})
			assertParity("after_ack_f")
		})
	}
}

// TestColdRunEviction_CompactIfSparseConcurrency verifies that CompactIfSparse
// preserves run revisions and never causes duplicate DRAM+ColdIndex ownership
// when racing with normal cold-run eviction or pending-finalize spill, followed
// by checkpoint + restore verification.
func TestColdRunEviction_CompactIfSparseConcurrency(t *testing.T) {
	ctx := context.Background()

	t.Run("pending_finalize_spill", func(t *testing.T) {
		tbl, ll, clk, _, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) { o.FinalizePoolMaxBytes = 64 })
		idx.armed.Store(false)
		ptr := makeColdRunPtr(1, 10)
		now := clk.NowMS()
		for i := 1; i <= 2; i++ {
			gid := makeColdRunGID(now, uint64(i))
			enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprint(i), gid, now, now+5000, false, [16]byte{})
			require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}))
		}
		gid := makeColdRunGID(now, 2)
		tbl.SetPersistedCommitLSN(ll.LastLSN())

		r := tbl.runs
		r.mu.Lock()
		buf := make([]trackedRun, len(r.runs), 2048)
		copy(buf, r.runs)
		r.runs = buf
		r.mu.Unlock()

		pause := &coldRunSpillPauseIndex{ColdIndex: tbl.coldIdx, matchPending: true, ready: make(chan struct{}), resume: make(chan struct{})}
		tbl.coldIdx = pause

		done := make(chan error, 1)
		go func() {
			tbl.coldGateMu.Lock()
			_, err := tbl.spillPendingFinalizesUnderColdGateLocked(0)
			tbl.coldGateMu.Unlock()
			done <- err
		}()
		select {
		case <-pause.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("pending finalize spill did not reach barrier")
		}

		tbl.pendingFinalizes.mu.Lock()
		close(pause.resume)
		reached := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			stack := make([]byte, 1<<17)
			n := runtime.Stack(stack, true)
			if bytes.Contains(stack[:n], []byte("(*pendingFinalizeQueue).PeekByGroupID")) {
				reached = true
				break
			}
			time.Sleep(time.Millisecond)
		}
		require.True(t, reached)
		r.CompactIfSparse()
		tbl.pendingFinalizes.mu.Unlock()
		require.NoError(t, <-done)

		require.NoError(t, tbl.VerifyRunTrackerInvariants())
		require.Equal(t, int64(1), tbl.evictedRunCount.Load())
		require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())
		require.False(t, tbl.runs.isTracked(gid))

		tbl.coldIdx = pause.ColdIndex
		ck, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)
		require.NoError(t, tbl.RestoreFromCheckpoint(ck))
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})

	t.Run("normal_cold_run_eviction", func(t *testing.T) {
		tbl, ll, clk, _, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
		idx.armed.Store(false)
		ptr := makeColdRunPtr(1, 11)
		now := clk.NowMS()
		gid := makeColdRunGID(now, 100)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte("norm-1"),
			GroupID:          gid,
			AtMS:             now + 7_200_000,
			HasSingletonKey:  true,
			SingletonKeyHash: queue.HashSingletonKey("norm-sgl"),
			TrackSingleton:   true,
		})
		require.NoError(t, err)
		tbl.SetPersistedCommitLSN(ll.LastLSN())
		require.NoError(t, tbl.spillFutureUpTo(ll.LastLSN()))

		r := tbl.runs
		r.mu.Lock()
		buf := make([]trackedRun, len(r.runs), 2048)
		copy(buf, r.runs)
		r.runs = buf
		r.mu.Unlock()

		pause := &coldRunSpillPauseIndex{ColdIndex: tbl.coldIdx, matchPending: false, ready: make(chan struct{}), resume: make(chan struct{})}
		tbl.coldIdx = pause
		done := make(chan error, 1)
		go func() {
			tbl.coldGateMu.Lock()
			_, evErr := tbl.evictEligibleColdRunsUnderColdGateLocked(0)
			tbl.coldGateMu.Unlock()
			done <- evErr
		}()
		select {
		case <-pause.ready:
		case <-time.After(5 * time.Second):
			t.Fatal("normal run eviction did not reach barrier")
		}
		r.CompactIfSparse()
		close(pause.resume)
		require.NoError(t, <-done)

		require.NoError(t, tbl.VerifyRunTrackerInvariants())
		require.Equal(t, int64(1), tbl.evictedRunCount.Load())
		require.False(t, tbl.runs.isTracked(gid))

		tbl.coldIdx = pause.ColdIndex
		ck, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)
		require.NoError(t, tbl.RestoreFromCheckpoint(ck))
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// TestColdRunEviction_ResumableFinalizeScanProgress verifies that persistent
// cold pending-finalize cursors deliver O(N) physical-key reads on 1-by-1 drain,
// cross large aborted-key and future-entry prefixes in bounded calls, and wrap
// cleanly to pick up earlier-LSN insertions.
func TestColdRunEviction_ResumableFinalizeScanProgress(t *testing.T) {
	ctx := context.Background()

	t.Run("linear_physical_reads_on_single_drain", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) { o.FinalizePoolMaxBytes = 128 * 64 })
		ptr := makeColdRunPtr(1, 10)
		now := clk.NowMS()
		for i := 1; i <= 128; i++ {
			gid := makeColdRunGID(now, uint64(i))
			enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprint(i), gid, now, now+5000, false, [16]byte{})
		}
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
		require.NoError(t, tbl.CancelPointer(ctx, ptr))

		probe := &coldRunScanProbeIndex{ColdIndex: tbl.coldIdx}
		tbl.coldIdx = probe
		for i := 1; i <= 128; i++ {
			n, err := tbl.MaterializePendingFinalizes(1)
			require.NoError(t, err)
			require.Equal(t, 1, n)
		}
		require.Less(t, probe.pendingPhysKeys.Load(), int64(512), "128 1-by-1 drains must scan O(N) keys, got %d", probe.pendingPhysKeys.Load())
	})

	t.Run("anti_starvation_crosses_aborted_prefix", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) { o.FinalizePoolMaxBytes = 64 })
		ptr := makeColdRunPtr(1, 12)
		now := clk.NowMS()
		for i := 1; i <= 2; i++ {
			gid := makeColdRunGID(now, uint64(i))
			enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprint(i), gid, now, now+5000, false, [16]byte{})
			require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}))
		}
		fPtr := queue.FinalizePointer(ptr.Scope)
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: fPtr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "sleep"})
		require.NoError(t, err)
		require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, NewAtMS: now + 60_000, ClientID: "sleep"}))
		tbl.SetPersistedCommitLSN(ll.LastLSN())

		tbl.coldGateMu.Lock()
		view := tbl.coldRunWriteViewLocked()
		ep := tbl.allocStagedEpochLocked()
		for j := 0; j < 16*MaxColdCancelPhysicalKeys; j += MaxColdCancelBatch {
			b := ColdSpillBatch{RunView: view}
			for k := 0; k < MaxColdCancelBatch; k++ {
				b.PendingFinalizes = append(b.PendingFinalizes, ColdPendingFinalize{
					GroupID:    makeColdRunGID(now, uint64(50000+j+k)),
					Scope:      ptr.Scope,
					AtMS:       now,
					EnqueueLSN: 1,
				})
			}
			require.NoError(t, tbl.coldIdx.WriteSpillBatch(ep, b))
		}
		tbl.abortStagedEpochLocked(ep)
		n, err := tbl.spillPendingFinalizesUnderColdGateLocked(0)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.Equal(t, 1, n)

		var materialized int
		for i := 0; i < 3 && materialized == 0; i++ {
			require.True(t, tbl.HasMaterializablePendingFinalizes())
			materialized, err = tbl.MaterializePendingFinalizes(1)
			require.NoError(t, err)
		}
		require.Equal(t, 1, materialized)
	})
}

// TestColdRunEviction_ZeroL4RemainsResidentAcrossCheckpoint verifies that
// zero-L4 runs and zero-L4 pending finalizes stay resident in DRAM so
// SpillAndCheckpoint and RestoreFromCheckpoint succeed cleanly.
func TestColdRunEviction_ZeroL4RemainsResidentAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) { o.FinalizePoolMaxBytes = 64 })
	ptr := makeColdRunPtr(1, 10)
	ptr.Scope.L4 = [16]byte{}
	now := clk.NowMS()

	gidSgl := makeColdRunGID(now, 1)
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("zero-sgl"),
		GroupID:          gidSgl,
		AtMS:             now + 7_200_000,
		HasSingletonKey:  true,
		SingletonKeyHash: queue.HashSingletonKey("z"),
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	for i := 2; i <= 3; i++ {
		gid := makeColdRunGID(now, uint64(i))
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("zero-foe-%d", i), gid, now, now+5000, false, [16]byte{})
		require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}))
	}
	require.Equal(t, 1, tbl.pendingFinalizes.Len())

	tbl.SetPersistedCommitLSN(ll.LastLSN())
	require.NoError(t, tbl.spillFutureUpTo(ll.LastLSN()))
	ck, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(0), tbl.evictedRunCount.Load())
	require.Equal(t, int64(0), tbl.evictedPendingFinCount.Load())
	require.NoError(t, tbl.RestoreFromCheckpoint(ck))
	require.NoError(t, tbl.VerifyRunTrackerInvariants())
}

// TestColdRunEviction_CheckpointEvictionAndPendingSpillTraversal verifies that
// hot runs and ineligible pending-finalize heads never block evicting/spilling
// eligible entries behind them.
func TestColdRunEviction_CheckpointEvictionAndPendingSpillTraversal(t *testing.T) {
	ctx := context.Background()

	t.Run("hot_head_does_not_block_checkpoint_eviction", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) { o.ColdRunEvictBatchSize = 1 })
		ptr := makeColdRunPtr(1, 10)
		now := clk.NowMS()
		for i := 1; i <= 10; i++ {
			at := now + 7_200_000
			if i == 1 {
				at = now
			}
			s := fmt.Sprint(i)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:          ptr,
				ItemID:           []byte(s),
				GroupID:          makeColdRunGID(now, uint64(i)),
				AtMS:             at,
				HasSingletonKey:  true,
				SingletonKeyHash: queue.HashSingletonKey(s),
				TrackSingleton:   true,
			})
			require.NoError(t, err)
		}
		tbl.SetPersistedCommitLSN(ll.LastLSN())
		require.NoError(t, tbl.spillFutureUpTo(ll.LastLSN()))
		_, wrote, err := tbl.SpillAndCheckpoint(ctx, ll.LastLSN())
		require.NoError(t, err)
		require.True(t, wrote)
		require.Equal(t, int64(9), tbl.evictedRunCount.Load())
	})

	t.Run("ineligible_pending_head_does_not_block_spill", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, func(o *TableOptions) {
			o.ColdRunEvictBatchSize = 1
			o.FinalizePoolMaxBytes = 64
		})
		ptr := makeColdRunPtr(1, 11)
		now := clk.NowMS()
		for i := 1; i <= 3; i++ {
			gid := makeColdRunGID(now, uint64(i))
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(fmt.Sprint(i)), GroupID: gid, AtMS: now, FinalizeOnEmpty: true})
			require.NoError(t, err)
			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w"})
			require.NoError(t, err)
			require.Len(t, cl.Items, 1)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "w"}))
		}
		// Make head pending run ineligible by adding a new normal job to it.
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("more"), GroupID: makeColdRunGID(now, 2), AtMS: now + 7_200_000, FinalizeOnEmpty: true})
		require.NoError(t, err)
		tbl.SetPersistedCommitLSN(ll.LastLSN())

		// Maintenance pass (batchSize = 1) must skip the ineligible head and spill gid3.
		tbl.coldGateMu.Lock()
		n, err := tbl.spillPendingFinalizesUnderColdGateLocked(1)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())
		require.NoError(t, tbl.VerifyRunTrackerInvariants())
	})
}

// TestColdRunEviction_SeqlockReaderConsistency verifies odd/even runOwnerSeq
// visibility invariants across in-place RestoreFromCheckpoint, PeekPointer on
// FinalizePointer during concurrent materialization, and RunTrackerDigest during
// a mixed resident+cold BulkCancel.
func TestColdRunEviction_SeqlockReaderConsistency(t *testing.T) {
	ctx := context.Background()

	t.Run("restore_blocks_false_singleton_miss", func(t *testing.T) {
		tbl, ll, clk, _, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
		idx.armed.Store(false)
		ptr := makeColdRunPtr(1, 10)
		now := clk.NowMS()
		gid := makeColdRunGID(now, 1)
		sk := queue.HashSingletonKey("restore-seq")
		enqueueAndArmFOERun(t, ctx, tbl, ptr, "item", gid, now, now+5000, true, sk)
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
		ck, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)

		resCh := make(chan error, 1)
		lookupCh := make(chan bool, 1)
		tbl.stripes[0].mu.Lock()
		go func() { resCh <- tbl.RestoreFromCheckpoint(ck) }()
		deadline := time.Now().Add(5 * time.Second)
		for tbl.evictedRunCount.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		require.Equal(t, int64(0), tbl.evictedRunCount.Load())
		go func() {
			_, held, gErr := tbl.GetSingletonRunID(ptr.Scope.L4, sk)
			lookupCh <- held || gErr != nil
		}()
		var duringOK bool
		select {
		case duringOK = <-lookupCh:
		case <-time.After(300 * time.Millisecond):
			duringOK = true
		}
		tbl.stripes[0].mu.Unlock()
		require.NoError(t, <-resCh)
		require.True(t, duringOK)
		_, afterHeld, err := tbl.GetSingletonRunID(ptr.Scope.L4, sk)
		require.NoError(t, err)
		require.True(t, afterHeld)
	})

	t.Run("peek_finalize_pointer_retries_across_materialization", func(t *testing.T) {
		tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
		ptr := makeColdRunPtr(1, 10)
		other := makeColdRunPtr(2, 20)
		now := clk.NowMS()
		gid := makeColdRunGID(now, 1)
		enqueueAndArmFOERun(t, ctx, tbl, ptr, "item", gid, now, now+5000, true, queue.HashSingletonKey("sgl"))
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: other, ItemID: []byte("other"), GroupID: makeColdRunGID(now, 2), AtMS: now + 7_200_000, Payload: []byte("other")})
		require.NoError(t, err)
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr, other)
		_, _, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.NoError(t, tbl.CancelPointer(ctx, ptr))

		req := queue.PeekPointerReq{Pointer: queue.FinalizePointer(ptr.Scope), MaxItems: 1}
		hooked := false
		tbl.coldIdx = &coldRunPeekHookIndex{ColdIndex: tbl.coldIdx, onGetPtrMeta: func() {
			hooked = true
			n, mErr := tbl.MaterializePendingFinalizes(1)
			require.NoError(t, mErr)
			require.Equal(t, 1, n)
		}}
		items, err := tbl.PeekPointer(ctx, req)
		require.NoError(t, err)
		require.True(t, hooked)
		require.Len(t, items, 1)
	})

	t.Run("public_digest_atomic_during_mixed_bulk_cancel", func(t *testing.T) {
		tbl, ll, clk, _, idx := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
		idx.armed.Store(false)
		ptr := makeColdRunPtr(1, 10)
		now := clk.NowMS()
		add := func(i uint64, at int64) {
			s := fmt.Sprint(i)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:          ptr,
				ItemID:           []byte(s),
				GroupID:          makeColdRunGID(now, i),
				AtMS:             at,
				HasSingletonKey:  true,
				SingletonKeyHash: queue.HashSingletonKey(s),
				TrackSingleton:   true,
			})
			require.NoError(t, err)
		}
		add(1, now+7_200_000)
		forceSpillAndEvictAllRuns(t, tbl, ll, ptr)
		add(2, now)
		before := tbl.RunTrackerDigest()

		tbl.tombstones.mu.Lock()
		done := make(chan error, 1)
		go func() {
			done <- tbl.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: ptr.Scope.L4, StartMS: now - 1, EndMS: now + 1})
		}()
		reached := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			stack := make([]byte, 1<<17)
			n := runtime.Stack(stack, true)
			if bytes.Contains(stack[:n], []byte("(*tombstoneStore).AddBulkRule")) {
				reached = true
				break
			}
			time.Sleep(time.Millisecond)
		}
		require.True(t, reached)
		gotCh := make(chan [2]uint64, 1)
		go func() { gotCh <- tbl.RunTrackerDigest() }()
		var during [2]uint64
		select {
		case during = <-gotCh:
		case <-time.After(300 * time.Millisecond):
			during = before
		}
		tbl.tombstones.mu.Unlock()
		require.NoError(t, <-done)
		after := tbl.RunTrackerDigest()
		require.True(t, during == before || during == after, "digest must not be torn: before=%x during=%x after=%x", before, during, after)
	})
}

// TestColdRunEviction_SnapshotErrorPropagationAndDeleteByteCap verifies that
// error-returning snapshot APIs and CheckRunTrackerAgainstTable surface
// ColdIndex errors, and that pendingRunIdxDeletes enforces its global byte cap.
func TestColdRunEviction_SnapshotErrorPropagationAndDeleteByteCap(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
	ptr := makeColdRunPtr(1, 10)
	now := clk.NowMS()
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("s"),
		GroupID:          makeColdRunGID(now, 1),
		AtMS:             now + 7_200_000,
		HasSingletonKey:  true,
		SingletonKeyHash: queue.HashSingletonKey("s"),
		TrackSingleton:   true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr)

	origIdx := tbl.coldIdx
	tbl.coldIdx = &coldRunFailListAllIndex{ColdIndex: origIdx, err: ErrColdIndexDraining}
	_, err = tbl.RunTrackerSnapshotErr()
	require.ErrorIs(t, err, ErrColdIndexDraining)
	_, err = tbl.SingletonSnapshotErr()
	require.ErrorIs(t, err, ErrColdIndexDraining)
	err = tbl.CheckRunTrackerAgainstTable(ctx)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	tbl.coldIdx = origIdx

	// Verify global pendingRunIdxDeletes retained-byte cap drops overflow to scrub.
	tbl.coldGateMu.Lock()
	bigKeys := ColdRunDeleteKeys{
		Runs:  make([][16]byte, 1),
		Items: make([]ColdRunItemDeleteKey, (maxPendingRunIdxDeleteBytes/32)+1),
	}
	seqBefore := tbl.coldRunVersionWriteSeq.Load()
	tbl.recordPendingRunIdxDeletesLocked(99, bigKeys)
	require.Empty(t, tbl.pendingRunIdxDeletes, "oversized delete batch must overflow to background scrub")
	require.Equal(t, int64(0), tbl.pendingRunIdxDeleteBytes)
	require.Greater(t, tbl.coldRunVersionWriteSeq.Load(), seqBefore)
	tbl.coldGateMu.Unlock()
}

type coldRunObserverFunc struct {
	onReady func(ev queue.ReadyEvent)
}

func (o *coldRunObserverFunc) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {}
func (o *coldRunObserverFunc) OnPointerEmpty(ptr queue.PointerKey)                             {}
func (o *coldRunObserverFunc) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64)            {}
func (o *coldRunObserverFunc) OnReadyEvent(ev queue.ReadyEvent) {
	if o.onReady != nil {
		o.onReady(ev)
	}
}

// TestColdRunEviction_MidKeyEpochCursorViewChangeProgress verifies that when
// materializeColdPendingFinalizes stops mid-key on an aborted MVCC stack,
// an unrelated MaxValidEpoch bump preserves the mid-key epoch cursor (avoiding
// skipping or livelocking the key), while an intervening 'f' mutation rewinds
// to the last completed key rather than skipping the unfinished key.
func TestColdRunEviction_MidKeyEpochCursorViewChangeProgress(t *testing.T) {
	ctx := context.Background()
	tbl, ll, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 2 * finalizeArenaAllocBytes()
	})
	nowMS := clk.NowMS()
	ptr1 := makeColdRunPtr(5101, 1)
	ptr2 := makeColdRunPtr(5102, 1)

	for i := 0; i < 4; i++ {
		enqueueAndArmFOERun(t, ctx, tbl, ptr1, fmt.Sprintf("job-%d", i), makeColdRunGID(nowMS, uint64(i+1)), nowMS, nowMS+60_000, false, [16]byte{})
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

	// Stack aborted tombstone versions on k1 exceeding one scan budget so Call 1
	// stops mid-key with hasEpochCursor=true.
	const numAborted = MaxColdFinalizeScanPhysicalKeys + 500
	pebIdx := tbl.coldIdx.(*lockAssertingColdIndex).ColdIndex.(*PebbleColdIndex)
	tbl.coldGateMu.Lock()
	startEp := tbl.maxStagedEpoch + 1
	endEp := startEp + numAborted - 1
	tbl.maxStagedEpoch = endEp
	b := pebIdx.db.NewBatch()
	var keyBuf [coldIdxPendingFinKeyLen]byte
	var valBuf [coldIdxPendingFinLiveValLen]byte
	delVal := encodeColdIdxPendingFinVal(&valBuf, nil, true)
	for ep := startEp; ep <= endEp; ep++ {
		encodeColdIdxPendingFinKey(&keyBuf, k1.EnqueueLSN, k1.GroupID, ep)
		require.NoError(t, b.Set(keyBuf[:], delVal, nil))
	}
	err = b.Commit(pebble.NoSync)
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

	finPtr := queue.FinalizePointer(ptr1.Scope)
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "c"})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, ClientID: "c"}))

	n1, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
	require.NoError(t, err)
	require.Equal(t, 0, n1)
	require.True(t, tbl.coldPendingFinCursor.hasEpochCursor)
	require.Equal(t, k1.GroupID, tbl.coldPendingFinCursor.afterGroupID)

	// Unrelated run eviction advances MaxValidEpoch without modifying 'f'.
	epBefore, _ := tbl.coldIdxReadState()
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr2, ItemID: []byte("unrel-1"), GroupID: makeColdRunGID(nowMS, 9001), AtMS: nowMS + 1000, Payload: []byte("p"),
		SingletonKeyHash: queue.HashSingletonKey("unrel-sgl"), HasSingletonKey: true, TrackSingleton: true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptr2)
	epAfter, _ := tbl.coldIdxReadState()
	require.Greater(t, epAfter, epBefore)

	// Call 2 must resume k1 and materialize k1 (not skip to k2).
	n2, err := tbl.materializeColdPendingFinalizes(1, nowMS, false)
	require.NoError(t, err)
	require.Equal(t, 1, n2)
	maxV, ab := tbl.coldIdxReadState()
	_, k1StillCold, err := tbl.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(k1.GroupID), maxV, ab)
	require.NoError(t, err)
	_, k2StillCold, err := tbl.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(k2.GroupID), maxV, ab)
	require.NoError(t, err)
	require.False(t, k1StillCold)
	require.True(t, k2StillCold)
}

// TestColdRunEviction_NestedRunOwnerSeqRemainsOddInWideCancel verifies that
// nested DRAM pending-finalize materialization inside an enclosing wide cold
// cancel does not invert runOwnerSeq parity back to even before the cancel
// completes.
func TestColdRunEviction_NestedRunOwnerSeqRemainsOddInWideCancel(t *testing.T) {
	ctx := context.Background()
	var (
		inWideCancel atomic.Bool
		sawEvenSeq   atomic.Bool
		sawCallback  atomic.Bool
	)
	var tbl *Table
	obs := &coldRunObserverFunc{
		onReady: func(ev queue.ReadyEvent) {
			if !inWideCancel.Load() || !queue.IsFinalizePointer(ev.Pointer) {
				return
			}
			sawCallback.Store(true)
			if tbl.runOwnerSeq.Load()&1 == 0 {
				sawEvenSeq.Store(true)
			}
		},
	}

	var ll *LocalLog
	var clk interface{ NowMS() int64 }
	tbl, ll, clk, _, _ = newColdRunTestTable(t, coldRunBackendPebbleMemFS, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 2 * finalizeArenaAllocBytes()
		o.Observer = obs
	})
	nowMS := clk.NowMS()
	ptrFinSrc := makeColdRunPtr(6001, 1)
	ptrCancel := makeColdRunPtr(6002, 1)

	for i := 0; i < 3; i++ {
		enqueueAndArmFOERun(t, ctx, tbl, ptrFinSrc, fmt.Sprintf("fsrc-%d", i), makeColdRunGID(nowMS, uint64(10+i)), nowMS, nowMS+60_000, false, [16]byte{})
	}
	require.NoError(t, tbl.CancelPointer(ctx, ptrFinSrc))
	f3Entry, ok := tbl.pendingFinalizes.PeekFront()
	require.True(t, ok)

	forceSpillAndEvictAllRuns(t, tbl, ll, ptrFinSrc)
	finPtrSrc := queue.FinalizePointer(ptrFinSrc.Scope)
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtrSrc, MaxItems: 2, LeaseTTLMS: 5000, ClientID: "drain"})
	require.NoError(t, err)
	require.Len(t, cl.Items, 2)
	for _, it := range cl.Items {
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, ClientID: "drain"}))
	}

	// Hydrate f3 back into DRAM pendingFinalizes while pool slots are free.
	ptrFinSrc2 := makeRunTestPtr(ptrFinSrc.Scope, 2)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrFinSrc2, ItemID: []byte("hydrate-f3"), GroupID: f3Entry.GroupID, AtMS: nowMS + 60_000, Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.Equal(t, 1, tbl.pendingFinalizes.Len())

	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrCancel, ItemID: []byte("c1"), GroupID: makeColdRunGID(nowMS, 100), AtMS: nowMS + 1000, Payload: []byte("p"),
		SingletonKeyHash: queue.HashSingletonKey("c1-sgl"), HasSingletonKey: true, TrackSingleton: true,
	})
	require.NoError(t, err)
	forceSpillAndEvictAllRuns(t, tbl, ll, ptrCancel)
	enqueueAndArmFOERun(t, ctx, tbl, ptrCancel, "r1", makeColdRunGID(nowMS, 200), nowMS, nowMS+60_000, false, [16]byte{})

	require.Zero(t, tbl.runOwnerSeq.Load()&1)
	inWideCancel.Store(true)
	require.NoError(t, tbl.CancelPointer(ctx, ptrCancel))
	inWideCancel.Store(false)
	require.Zero(t, tbl.runOwnerSeq.Load()&1)
	require.True(t, sawCallback.Load(), "expected nested finalize materialization callback during wide cancel")
	require.False(t, sawEvenSeq.Load(), "runOwnerSeq must remain odd throughout nested wide cancel")
}

// TestColdRunEviction_MutatePendingFinalizeFencesPeekPointer verifies that
// promoting a pending finalize via MutateItemByID bumps runOwnerSeq so
// concurrent PeekPointer(FinalizePointer) readers never observe a false miss.
func TestColdRunEviction_MutatePendingFinalizeFencesPeekPointer(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newColdRunTestTable(t, coldRunBackendMem, func(o *TableOptions) {
		o.FinalizePoolMaxBytes = 1 * finalizeArenaAllocBytes()
	})
	nowMS := clk.NowMS()
	ptr := makeColdRunPtr(7100, 1)
	finPtr := queue.FinalizePointer(ptr.Scope)
	const numPending = 128

	enqueueAndArmFOERun(t, ctx, tbl, ptr, "pin-0", makeColdRunGID(nowMS, 1), nowMS, nowMS+60_000, false, [16]byte{})
	for i := 0; i < numPending; i++ {
		enqueueAndArmFOERun(t, ctx, tbl, ptr, fmt.Sprintf("p-%d", i), makeColdRunGID(nowMS, uint64(10+i)), nowMS, nowMS+60_000, false, [16]byte{})
	}
	require.NoError(t, tbl.CancelPointer(ctx, ptr))
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "pin"})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)

	snap := tbl.pendingFinalizes.Snapshot()
	require.Len(t, snap, numPending)

	seqBefore := tbl.runOwnerSeq.Load()
	var misses atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					items, pErr := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: finPtr, MaxItems: numPending + 10})
					if pErr == nil && len(items) < numPending {
						misses.Add(1)
					}
				}
			}
		}()
	}
	for _, pe := range snap {
		require.NoError(t, tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: queue.FinalizeItemKey(pe.GroupID),
			HasAtMS:    true,
			NewAtMS:    nowMS + 50,
		}))
	}
	close(stop)
	wg.Wait()

	require.Greater(t, tbl.runOwnerSeq.Load(), seqBefore)
	require.Zero(t, tbl.runOwnerSeq.Load()&1)
	require.Zero(t, misses.Load())
}
