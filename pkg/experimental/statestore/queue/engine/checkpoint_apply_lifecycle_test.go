package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"runtime"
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

type emptyPointerHookObserver struct {
	target  queue.PointerKey
	onEmpty func()
	fired   atomic.Bool
}

func (o *emptyPointerHookObserver) OnPointerReady(queue.PointerKey, int64, int64) {}
func (o *emptyPointerHookObserver) OnPointerParked(queue.PointerKey, int64)       {}
func (o *emptyPointerHookObserver) OnPointerEmpty(ptr queue.PointerKey) {
	if ptr == o.target && o.onEmpty != nil && o.fired.CompareAndSwap(false, true) {
		o.onEmpty()
	}
}

// spillSingleHotItemUnderColdGateLocked moves one hot item from ps.hw into
// ColdQueueStore + ColdIndex and bumps coldSpillSeq while the caller holds
// tbl.coldGateMu (off tbl.cmu).
func spillSingleHotItemUnderColdGateLocked(
	t *testing.T,
	tbl *Table,
	cq *coldqueue.ODirectFIFOWheelStore,
	idx ColdIndex,
	ptr queue.PointerKey,
	itemHash queue.ItemKey,
) {
	t.Helper()
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	require.NotNil(t, ps)
	hot, ok := ps.hw.DeleteByID(itemHash)
	require.True(t, ok)
	idB, ckB, plB, err := tbl.arena.ReadPackedItemCopy(hot.ArenaHandle, hot.EncodedLen)
	require.NoError(t, err)
	require.NoError(t, tbl.arena.Free(hot.ArenaHandle))
	tbl.hotItemCount.Add(-1)
	tbl.coldItemCount.Add(1)
	ps.coldCount++
	tbl.trackerMu.Lock()
	tbl.tracker.RemoveItem(itemHash)
	tbl.trackerMu.Unlock()
	st.mu.Unlock()

	ci := coldqueue.ColdItem{
		ItemIDHash:     itemHash,
		PointerHash:    ptr.PointerHash(),
		GroupID:        hot.GroupID,
		AtMS:           hot.AtMS,
		EnqueueLSN:     hot.EnqueueLSN,
		LastMutLSN:     hot.mutLSN(),
		ItemID:         idB,
		ConstraintKeys: ckB,
		Payload:        plB,
	}
	hints, err := cq.AppendFIFO(tbl.vshard, ptr.PointerHash(), coldqueue.LaneNormal, false, []coldqueue.ColdItem{ci})
	require.NoError(t, err)
	require.NoError(t, idx.PutBatch(tbl.currentSpillEpoch.Load(), []ColdIndexEntry{{
		ItemIDHash:  ci.ItemIDHash,
		GroupID:     ci.GroupID,
		PointerHash: ci.PointerHash,
		AtMS:        ci.AtMS,
		EnqueueLSN:  ci.EnqueueLSN,
		MutLSN:      ci.LastMutLSN,
		ColdLoc:     hints[0],
		IsWheel:     false,
		ItemID:      ci.ItemID,
	}}))
	tbl.coldSpillSeq.Add(1)
}

func waitForTableCondition(t *testing.T, tbl *Table, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		tbl.cmu.Lock()
		ok := pred()
		tbl.cmu.Unlock()
		if ok {
			return
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for table condition", timeout)
}

func TestCheckpoint_PartialApplyDefersCapture(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(7101))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/partial-apply-ckpt",
		FS:            vfs.NewMem(),
		Cache:         pebble.NewCache(4 << 20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	transientErr := errors.New("transient cold index lookup failure")
	idx := &transientGetItemColdIndex{
		ColdIndex: peb,
		err:       transientErr,
	}

	ptr0 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 101)
	ptr1 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 102)

	triggerSpillCh := make(chan struct{})
	spilledCh := make(chan struct{})
	obs := &emptyPointerHookObserver{
		target: ptr0,
		onEmpty: func() {
			close(triggerSpillCh)
			<-spilledCh
		},
	}

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:    1,
		Log:       log,
		Clock:     clk,
		Cold:      cq,
		ColdIndex: idx,
		Observer:  obs,
		MaxKHot:   4,
		MinKHot:   2,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	r0 := enqueueFutureJob(t, tbl, ptr0, "partial-item-0", 1, now)
	r1 := enqueueFutureJob(t, tbl, ptr1, "partial-item-1", 2, now+1)
	require.Equal(t, uint64(2), tbl.AppliedLSN())
	tbl.SetPersistedCommitLSN(2)

	// Cut baseline checkpoint at LSN 2 with zero leases.
	baseCkpt, wrote, err := tbl.SpillAndCheckpoint(ctx, 2)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, uint64(2), baseCkpt.CheckpointLSN)

	// Stage a replicated multi-claim record at LSN 3 targeting item0 (ptr0) and item1 (ptr1).
	claimLSN := uint64(3)
	muts := []Mutation{
		{
			Op:             OpClaim,
			Pointer:        ptr0,
			ItemIDHash:     r0.ItemIDHash,
			GroupID:        makeGroupIDWithTS(now, 1),
			AtMS:           now,
			EnqueueLSN:     r0.LSN,
			ExpectedMutLSN: r0.LSN,
			ItemID:         []byte("partial-item-0"),
			Payload:        []byte("payload-partial-item-0"),
			LeaseToken:     tbl.leaseTokenPrefix | 10,
			LeaseExpiresAt: now + 30_000,
			NowMS:          now + 100,
			OwnerID:        [16]byte{1},
		},
		{
			Op:             OpClaim,
			Pointer:        ptr1,
			ItemIDHash:     r1.ItemIDHash,
			GroupID:        makeGroupIDWithTS(now+1, 2),
			AtMS:           now + 1,
			EnqueueLSN:     r1.LSN,
			ExpectedMutLSN: r1.LSN,
			ItemID:         []byte("partial-item-1"),
			Payload:        []byte("payload-partial-item-1"),
			LeaseToken:     tbl.leaseTokenPrefix | 11,
			LeaseExpiresAt: now + 30_000,
			NowMS:          now + 100,
			OwnerID:        [16]byte{1},
		},
	}
	payload := AppendMutations(nil, muts)
	require.NoError(t, tbl.AddReplicated(claimLSN, payload))
	tbl.committed.Store(claimLSN)
	tbl.SetPersistedCommitLSN(claimLSN)

	// Helper goroutine pauses Apply(3) mid-retry after claim 0 mutates DRAM:
	// it spills item1 while holding reclaimMu -> coldGateMu, lets Apply(3) hit
	// errApplyColdCacheStale and block on coldGateMu, verifies mid-retry
	// checkpointCutUnderColdGateLocked defers capture, then injects a transient
	// GetItem error before releasing coldGateMu so Apply(3) re-attaches with resumeIdx=1.
	midRetryCkptDone := make(chan error, 1)
	go func() {
		<-triggerSpillCh
		tbl.reclaimMu.Lock()
		tbl.coldGateMu.Lock()
		spillSingleHotItemUnderColdGateLocked(t, tbl, cq, peb, ptr1, r1.ItemIDHash)
		close(spilledCh)

		// Wait deterministically until Apply(3) has recorded partialApplyLSN=3
		// and unlocked cmu to block on coldGateMu.Lock().
		waitForTableCondition(t, tbl, 5*time.Second, func() bool {
			return tbl.partialApplyLSN == claimLSN && tbl.applyDraining
		})

		// Verify checkpointCutUnderColdGateLocked defers while mid-retry is in-flight.
		_, cutWrote, cutErr := tbl.checkpointCutUnderColdGateLocked(ctx, nil)
		if cutErr != nil {
			midRetryCkptDone <- cutErr
		} else if cutWrote {
			midRetryCkptDone <- errors.New("expected mid-retry checkpointCutUnderColdGateLocked to defer capture")
		} else {
			midRetryCkptDone <- nil
		}

		// Inject one transient ColdIndex.GetItem failure for Apply(3)'s retry.
		idx.failRemaining.Store(1)
		tbl.coldGateMu.Unlock()
		tbl.reclaimMu.Unlock()
	}()

	applyErr := tbl.Apply(claimLSN)
	require.ErrorIs(t, applyErr, transientErr)
	require.NoError(t, <-midRetryCkptDone)

	// Claim 0 mutated DRAM while claim 1 is still pending on overlayHead (resumeIdx=1).
	require.Equal(t, uint64(2), tbl.AppliedLSN())
	_, leased0 := tbl.inProg.Get(r0.ItemIDHash)
	_, leased1 := tbl.inProg.Get(r1.ItemIDHash)
	require.True(t, leased0, "claim 0 must already be leased in DRAM")
	require.False(t, leased1, "claim 1 must remain unapplied awaiting retry")
	tbl.cmu.Lock()
	require.Equal(t, claimLSN, tbl.partialApplyLSN)
	tbl.cmu.Unlock()

	// Both SpillAndCheckpoint and checkpointCutUnderColdGateLocked MUST defer
	// capture while the partially applied record is re-attached on overlayHead.
	_, wrote, err = tbl.SpillAndCheckpoint(ctx, claimLSN)
	require.NoError(t, err)
	require.False(t, wrote, "SpillAndCheckpoint must defer while partialApplyLSN != 0")

	tbl.reclaimMu.Lock()
	tbl.coldGateMu.Lock()
	_, wrote, err = tbl.checkpointCutUnderColdGateLocked(ctx, nil)
	tbl.coldGateMu.Unlock()
	tbl.reclaimMu.Unlock()
	require.NoError(t, err)
	require.False(t, wrote, "checkpointCutUnderColdGateLocked must defer while partialApplyLSN != 0")

	// Durable checkpoint on disk must still be LSN 2 with zero leases from LSN 3.
	latest, hasLatest := cq.LatestCheckpoint(1)
	require.True(t, hasLatest)
	require.Equal(t, uint64(2), latest.CheckpointLSN)
	latestSnap, err := decodeCheckpointPayload(latest.Payload)
	require.NoError(t, err)
	require.Empty(t, latestSnap.InProgItems, "checkpoint at LSN 2 must never contain leases from LSN 3")

	// Clear fault (failRemaining is already 0) and retry Apply(3) to completion.
	require.NoError(t, tbl.Apply(claimLSN))
	require.Equal(t, claimLSN, tbl.AppliedLSN())
	tbl.cmu.Lock()
	require.Equal(t, uint64(0), tbl.partialApplyLSN)
	tbl.cmu.Unlock()
	_, leased0 = tbl.inProg.Get(r0.ItemIDHash)
	_, leased1 = tbl.inProg.Get(r1.ItemIDHash)
	require.True(t, leased0)
	require.True(t, leased1)

	// Now SpillAndCheckpoint captures LSN 3 cleanly with both leases.
	finalCkpt, wrote, err := tbl.SpillAndCheckpoint(ctx, claimLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, claimLSN, finalCkpt.CheckpointLSN)
	finalSnap, err := decodeCheckpointPayload(finalCkpt.Payload)
	require.NoError(t, err)
	require.Len(t, finalSnap.InProgItems, 2)
}

func TestCheckpoint_LifecycleQuiesceApplyRetryNoDeadlock(t *testing.T) {
	for _, op := range []string{"Close", "RestoreFromCheckpoint"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC))

			coldFS := sim.NewSimFS(sim.NewRand(7201))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = cq.Close() }()

			peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/lifecycle-quiesce-" + op,
				FS:            vfs.NewMem(),
				Cache:         pebble.NewCache(4 << 20),
				MemTableBytes: 2 << 20,
			})
			require.NoError(t, err)
			defer func() { _ = peb.Close() }()

			ptr0 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 201)
			ptr1 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 202)

			triggerSpillCh := make(chan struct{})
			spilledCh := make(chan struct{})
			obs := &emptyPointerHookObserver{
				target: ptr0,
				onEmpty: func() {
					close(triggerSpillCh)
					<-spilledCh
				},
			}

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:    1,
				Log:       log,
				Clock:     clk,
				Cold:      cq,
				ColdIndex: peb,
				Observer:  obs,
				MaxKHot:   4,
				MinKHot:   2,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			now := clk.NowMS()
			r0 := enqueueFutureJob(t, tbl, ptr0, "quiesce-item-0", 1, now)
			r1 := enqueueFutureJob(t, tbl, ptr1, "quiesce-item-1", 2, now+1)
			tbl.SetPersistedCommitLSN(2)

			baseCkpt, wrote, err := tbl.SpillAndCheckpoint(ctx, 2)
			require.NoError(t, err)
			require.True(t, wrote)
			require.Equal(t, uint64(2), baseCkpt.CheckpointLSN)

			claimLSN := uint64(3)
			muts := []Mutation{
				{
					Op:             OpClaim,
					Pointer:        ptr0,
					ItemIDHash:     r0.ItemIDHash,
					GroupID:        makeGroupIDWithTS(now, 1),
					AtMS:           now,
					EnqueueLSN:     r0.LSN,
					ExpectedMutLSN: r0.LSN,
					ItemID:         []byte("quiesce-item-0"),
					Payload:        []byte("payload-quiesce-item-0"),
					LeaseToken:     tbl.leaseTokenPrefix | 20,
					LeaseExpiresAt: now + 30_000,
					NowMS:          now + 100,
					OwnerID:        [16]byte{2},
				},
				{
					Op:             OpClaim,
					Pointer:        ptr1,
					ItemIDHash:     r1.ItemIDHash,
					GroupID:        makeGroupIDWithTS(now+1, 2),
					AtMS:           now + 1,
					EnqueueLSN:     r1.LSN,
					ExpectedMutLSN: r1.LSN,
					ItemID:         []byte("quiesce-item-1"),
					Payload:        []byte("payload-quiesce-item-1"),
					LeaseToken:     tbl.leaseTokenPrefix | 21,
					LeaseExpiresAt: now + 30_000,
					NowMS:          now + 100,
					OwnerID:        [16]byte{2},
				},
			}
			require.NoError(t, tbl.AddReplicated(claimLSN, AppendMutations(nil, muts)))
			tbl.committed.Store(claimLSN)
			tbl.SetPersistedCommitLSN(claimLSN)

			applyDone := make(chan error, 1)
			lifecycleDone := make(chan error, 1)
			coordinatorDone := make(chan struct{})

			go func() {
				defer close(coordinatorDone)
				<-triggerSpillCh
				// Hold ONLY coldGateMu (not reclaimMu) so RestoreFromCheckpoint
				// enters reclaimMu and reaches quiesce under cmu while Apply(3)
				// is blocked waiting to acquire coldGateMu.
				tbl.coldGateMu.Lock()
				spillSingleHotItemUnderColdGateLocked(t, tbl, cq, peb, ptr1, r1.ItemIDHash)
				close(spilledCh)

				waitForTableCondition(t, tbl, 5*time.Second, func() bool {
					return tbl.partialApplyLSN == claimLSN && tbl.applyDraining
				})

				go func() {
					if op == "Close" {
						lifecycleDone <- tbl.Close()
					} else {
						lifecycleDone <- tbl.RestoreFromCheckpoint(baseCkpt)
					}
				}()

				// Wait until Close / RestoreFromCheckpoint enters quiesce strictly
				// off coldGateMu (proving no coldGateMu -> applyDraining deadlock).
				waitForTableCondition(t, tbl, 5*time.Second, func() bool {
					return tbl.applyQuiesceWaiters > 0
				})

				tbl.coldGateMu.Unlock()
			}()

			go func() {
				applyDone <- tbl.Apply(claimLSN)
			}()

			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()

			var applyErr, lifecycleErr error
			gotApply, gotLifecycle := false, false
			for !gotApply || !gotLifecycle {
				select {
				case applyErr = <-applyDone:
					gotApply = true
				case lifecycleErr = <-lifecycleDone:
					gotLifecycle = true
				case <-timer.C:
					t.Fatalf("deadlock detected during concurrent %s and Apply retry (gotApply=%v gotLifecycle=%v)", op, gotApply, gotLifecycle)
				}
			}
			<-coordinatorDone

			require.NoError(t, lifecycleErr)
			if op == "Close" {
				require.ErrorIs(t, applyErr, queue.ErrClosed)
			} else {
				require.NoError(t, applyErr)
				require.Equal(t, uint64(2), tbl.AppliedLSN())
				require.Equal(t, int64(0), tbl.Stats().InProgCount)
				tbl.cmu.Lock()
				require.Equal(t, uint64(0), tbl.partialApplyLSN)
				tbl.cmu.Unlock()
			}
		})
	}
}

func TestCheckpoint_SharedCutIdentityRejectsUnrelatedAux(t *testing.T) {
	t.Run("EvictedColdPointer", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
		futureAtMS := baseTime.Add(2 * time.Hour).UnixMilli()

		makeStack := func(seed uint64, name string, ptr queue.PointerKey, itemID string) (
			*Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore, *PebbleColdIndex, coldqueue.CheckpointData, *ckptSnapshot,
		) {
			clk := sim.NewSimClock(baseTime)
			coldFS := sim.NewSimFS(sim.NewRand(seed))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			t.Cleanup(func() { _ = cq.Close() })

			peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/" + name,
				FS:            vfs.NewMem(),
				Cache:         pebble.NewCache(4 << 20),
				MemTableBytes: 2 << 20,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = peb.Close() })

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:    1,
				Log:       log,
				Clock:     clk,
				Cold:      cq,
				ColdIndex: peb,
				MaxKHot:   4,
				MinKHot:   2,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			t.Cleanup(func() { _ = tbl.Close() })

			enqueueFutureJob(t, tbl, ptr, itemID, 1, futureAtMS)
			tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
			ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
			require.NoError(t, err)
			require.True(t, wrote)
			snap, err := decodeCheckpointPayload(ckpt.Payload)
			require.NoError(t, err)
			return tbl, clk, cq, peb, ckpt, snap
		}

		ptrA := makeTestPointerKey(1, 2, 3, 4, 1, 1, 301)
		ptrB := makeTestPointerKey(1, 2, 3, 4, 1, 1, 302)

		_, clkA, cqA, idxA, ckptA, snapA := makeStack(7301, "cutid-evict-a", ptrA, "evict-item-a")
		_, _, _, idxB, ckptB, snapB := makeStack(7302, "cutid-evict-b", ptrB, "evict-item-b")

		// Confirm both cuts have identical (CutEpoch, CheckpointLSN, Evicted*) metadata
		// and distinct non-zero 128-bit CutIDs.
		require.Equal(t, ckptA.CheckpointLSN, ckptB.CheckpointLSN)
		require.Equal(t, snapA.ColdIdxCommittedEpoch, snapB.ColdIdxCommittedEpoch)
		require.Equal(t, int64(1), snapA.EvictedColdPtrCount)
		require.Equal(t, int64(1), snapA.EvictedColdItemCount)
		require.Equal(t, int64(1), snapA.EvictedColdWheelCount)
		require.Equal(t, snapA.EvictedColdPtrCount, snapB.EvictedColdPtrCount)
		require.Equal(t, snapA.EvictedColdItemCount, snapB.EvictedColdItemCount)
		require.Equal(t, snapA.EvictedColdWheelCount, snapB.EvictedColdWheelCount)
		require.NotEqual(t, [16]byte{}, snapA.ColdIdxCutID)
		require.NotEqual(t, [16]byte{}, snapB.ColdIdxCutID)
		require.NotEqual(t, snapA.ColdIdxCutID, snapB.ColdIdxCutID)

		// Restoring Table A's 0x13 against unrelated Table B's Aux ColdIndex MUST fail.
		restoreBadLog := NewLocalLog()
		restoreBadTbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       restoreBadLog,
			Clock:     clkA,
			Cold:      cqA,
			ColdIndex: idxB,
			MaxKHot:   4,
			MinKHot:   2,
		})
		require.NoError(t, err)
		restoreBadLog.BindTable(restoreBadTbl)
		defer func() { _ = restoreBadTbl.Close() }()
		require.ErrorIs(t, restoreBadTbl.RestoreFromCheckpoint(ckptA), errBadCheckpoint)

		// Pairing a v4 0x13 with a zero-CutID Aux binding MUST fail.
		legacyAux := NewMemColdIndex()
		defer func() { _ = legacyAux.Close() }()
		require.NoError(t, legacyAux.RecordCheckpointCut(ColdCheckpointCutBinding{
			CutEpoch:          snapA.ColdIdxCommittedEpoch,
			CheckpointLSN:     ckptA.CheckpointLSN,
			EvictedPtrCount:   snapA.EvictedColdPtrCount,
			EvictedItemCount:  snapA.EvictedColdItemCount,
			EvictedWheelCount: snapA.EvictedColdWheelCount,
		}))
		restoreLegacyAuxLog := NewLocalLog()
		restoreLegacyAuxTbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       restoreLegacyAuxLog,
			Clock:     clkA,
			Cold:      cqA,
			ColdIndex: legacyAux,
			MaxKHot:   4,
			MinKHot:   2,
		})
		require.NoError(t, err)
		restoreLegacyAuxLog.BindTable(restoreLegacyAuxTbl)
		defer func() { _ = restoreLegacyAuxTbl.Close() }()
		require.ErrorIs(t, restoreLegacyAuxTbl.RestoreFromCheckpoint(ckptA), errBadCheckpoint)

		// Pairing a legacy v2 0x13 (zero CutID) with a v4 Aux (non-zero CutID) MUST fail.
		legacySnap := *snapA
		legacySnap.ColdIdxCutID = [16]byte{}
		legacyCkpt := ckptA
		legacyCkpt.Payload = encodeCheckpointPayload(&legacySnap)
		require.Equal(t, ckptVersionV2, binary.LittleEndian.Uint16(legacyCkpt.Payload[4:6]))

		restoreGoodLog := NewLocalLog()
		restoreGoodTbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       restoreGoodLog,
			Clock:     clkA,
			Cold:      cqA,
			ColdIndex: idxA,
			MaxKHot:   4,
			MinKHot:   2,
		})
		require.NoError(t, err)
		restoreGoodLog.BindTable(restoreGoodTbl)
		defer func() { _ = restoreGoodTbl.Close() }()
		require.ErrorIs(t, restoreGoodTbl.RestoreFromCheckpoint(legacyCkpt), errBadCheckpoint)

		// Restoring Table A's 0x13 with Table A's own Aux ColdIndex succeeds and promotes ptrA's live item.
		require.NoError(t, restoreGoodTbl.RestoreFromCheckpoint(ckptA))
		clkA.Advance(2*time.Hour + time.Minute)
		promoted, err := restoreGoodTbl.PromoteDue(ctx, clkA.NowMS())
		require.NoError(t, err)
		require.Equal(t, 1, promoted)
		claimed, err := restoreGoodTbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrA,
			MaxItems:   4,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{9},
		})
		require.NoError(t, err)
		require.Len(t, claimed.Items, 1)
		require.Equal(t, []byte("evict-item-a"), claimed.Items[0].ItemID)
	})

	t.Run("ShallowColdFIFO", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)

		makeShallowStack := func(seed uint64, name string, ptr queue.PointerKey, prefix string) (
			*sim.SimClock, *coldqueue.ODirectFIFOWheelStore, *PebbleColdIndex, coldqueue.CheckpointData, *ckptSnapshot,
		) {
			clk := sim.NewSimClock(baseTime)
			coldFS := sim.NewSimFS(sim.NewRand(seed))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			t.Cleanup(func() { _ = cq.Close() })

			peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/" + name,
				FS:            vfs.NewMem(),
				Cache:         pebble.NewCache(4 << 20),
				MemTableBytes: 2 << 20,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = peb.Close() })

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:    1,
				Log:       log,
				Clock:     clk,
				Cold:      cq,
				ColdIndex: peb,
				MaxKHot:   1,
				MinKHot:   1,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			t.Cleanup(func() { _ = tbl.Close() })

			now := clk.NowMS()
			enqueueFutureJob(t, tbl, ptr, prefix+"-0", 1, now)
			enqueueFutureJob(t, tbl, ptr, prefix+"-1", 2, now+1)
			tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
			ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
			require.NoError(t, err)
			require.True(t, wrote)
			snap, err := decodeCheckpointPayload(ckpt.Payload)
			require.NoError(t, err)
			return clk, cq, peb, ckpt, snap
		}

		ptrA := makeTestPointerKey(1, 2, 3, 4, 1, 1, 401)
		ptrB := makeTestPointerKey(1, 2, 3, 4, 1, 1, 402)

		clkA, cqA, idxA, ckptA, snapA := makeShallowStack(7401, "cutid-shallow-a", ptrA, "shallow-a")
		_, _, idxB, ckptB, snapB := makeShallowStack(7402, "cutid-shallow-b", ptrB, "shallow-b")

		require.Equal(t, ckptA.CheckpointLSN, ckptB.CheckpointLSN)
		require.Equal(t, snapA.ColdIdxCommittedEpoch, snapB.ColdIdxCommittedEpoch)
		require.NotEqual(t, [16]byte{}, snapA.ColdIdxCutID)
		require.NotEqual(t, [16]byte{}, snapB.ColdIdxCutID)
		require.NotEqual(t, snapA.ColdIdxCutID, snapB.ColdIdxCutID)

		bA, okA, err := idxA.GetCheckpointCut(snapA.ColdIdxCommittedEpoch)
		require.NoError(t, err)
		require.True(t, okA)
		bB, okB, err := idxB.GetCheckpointCut(snapB.ColdIdxCommittedEpoch)
		require.NoError(t, err)
		require.True(t, okB)
		require.Equal(t, int64(1), bA.ShallowFIFOPtrCount)
		require.Equal(t, int64(1), bA.ShallowFIFOItemCount)
		require.Equal(t, bA.ShallowFIFOPtrCount, bB.ShallowFIFOPtrCount)
		require.Equal(t, bA.ShallowFIFOItemCount, bB.ShallowFIFOItemCount)

		// Restoring Table A's shallow-FIFO 0x13 against Table B's Aux MUST fail.
		badLog := NewLocalLog()
		badTbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       badLog,
			Clock:     clkA,
			Cold:      cqA,
			ColdIndex: idxB,
			MaxKHot:   1,
			MinKHot:   1,
		})
		require.NoError(t, err)
		badLog.BindTable(badTbl)
		defer func() { _ = badTbl.Close() }()
		require.ErrorIs(t, badTbl.RestoreFromCheckpoint(ckptA), errBadCheckpoint)

		// Restoring Table A's shallow-FIFO 0x13 against Table A's Aux succeeds and drains both items.
		goodLog := NewLocalLog()
		goodTbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       goodLog,
			Clock:     clkA,
			Cold:      cqA,
			ColdIndex: idxA,
			MaxKHot:   1,
			MinKHot:   1,
		})
		require.NoError(t, err)
		goodLog.BindTable(goodTbl)
		defer func() { _ = goodTbl.Close() }()
		require.NoError(t, goodTbl.RestoreFromCheckpoint(ckptA))

		c1, err := goodTbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrA,
			MaxItems:   2,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{9},
		})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)
		require.Equal(t, []byte("shallow-a-0"), c1.Items[0].ItemID)

		require.NoError(t, goodTbl.refillPointerFromCold(ctx, ptrA, 1, 1))
		clkA.Advance(time.Second)
		c2, err := goodTbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrA,
			MaxItems:   2,
			LeaseTTLMS: 30_000,
			OwnerID:    [16]byte{9},
		})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1)
		require.Equal(t, []byte("shallow-a-1"), c2.Items[0].ItemID)
	})

	t.Run("V4PayloadRejectsZeroCutID", func(t *testing.T) {
		snap := ckptSnapshot{
			NextLeaseToken: 10,
			ColdIdxCutID:   [16]byte{1, 2, 3},
		}
		raw := encodeCheckpointPayload(&snap)
		require.Equal(t, ckptVersionV4, binary.LittleEndian.Uint16(raw[4:6]))
		zeroed := append([]byte(nil), raw...)
		clear(zeroed[len(zeroed)-16:])
		_, err := decodeCheckpointPayload(zeroed)
		require.ErrorIs(t, err, errBadCheckpoint)
	})
}

func buildMemColdIndexSnapBlob(ver uint8, maxWritten, committed, scrubSealed uint64, cutBindingSection []byte) []byte {
	var buf []byte
	buf = binary.LittleEndian.AppendUint32(buf, memColdIndexSnapMagic)
	buf = append(buf, ver)
	buf = binary.LittleEndian.AppendUint64(buf, maxWritten)
	buf = binary.LittleEndian.AppendUint64(buf, committed)
	buf = binary.LittleEndian.AppendUint32(buf, 0) // items
	buf = binary.LittleEndian.AppendUint32(buf, 0) // groups
	if ver >= memColdIndexSnapVersionV2 {
		buf = binary.LittleEndian.AppendUint64(buf, scrubSealed)
		buf = binary.LittleEndian.AppendUint32(buf, 0) // hashes
		buf = binary.LittleEndian.AppendUint32(buf, 0) // ptrMetas
		buf = binary.LittleEndian.AppendUint32(buf, 0) // shallow
		buf = append(buf, cutBindingSection...)
	}
	sum := crc32.Checksum(buf, memColdIndexCRC32Table)
	buf = binary.LittleEndian.AppendUint32(buf, sum)
	return buf
}

func installMemColdIndexBlob(idx *MemColdIndex, blob []byte) error {
	if err := idx.WipeForInstall(); err != nil {
		return err
	}
	if err := idx.WriteSnapshotChunk(memColdIndexSnapFilename, 0, blob); err != nil {
		return err
	}
	if err := idx.FinalizeSnapshotFile(memColdIndexSnapFilename); err != nil {
		return err
	}
	return idx.CommitSnapshotInstall()
}

func TestColdIndex_MemSnapshotCutBindingCompatV2AndV3(t *testing.T) {
	t.Run("LegacyV2_32ByteBindings", func(t *testing.T) {
		var sec []byte
		sec = binary.LittleEndian.AppendUint32(sec, 2)
		appendV1 := func(ep, lsn uint64, ptrs, items, wheel int64) {
			sec = binary.LittleEndian.AppendUint64(sec, ep)
			sec = binary.LittleEndian.AppendUint64(sec, lsn)
			sec = binary.LittleEndian.AppendUint64(sec, uint64(ptrs))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(items))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(wheel))
		}
		appendV1(3, 100, 2, 5, 1)
		appendV1(7, 250, 4, 9, 3)

		blob := buildMemColdIndexSnapBlob(memColdIndexSnapVersionV2, 7, 7, 2, sec)
		dst := NewMemColdIndex()
		defer func() { _ = dst.Close() }()
		require.NoError(t, installMemColdIndexBlob(dst, blob))

		b1, ok, err := dst.GetCheckpointCut(3)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, ColdCheckpointCutBinding{
			CutEpoch:          3,
			CheckpointLSN:     100,
			EvictedPtrCount:   2,
			EvictedItemCount:  5,
			EvictedWheelCount: 1,
		}, b1)

		b2, ok, err := dst.GetCheckpointCut(7)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, ColdCheckpointCutBinding{
			CutEpoch:          7,
			CheckpointLSN:     250,
			EvictedPtrCount:   4,
			EvictedItemCount:  9,
			EvictedWheelCount: 3,
		}, b2)
	})

	t.Run("LegacyV2_48ByteBindings", func(t *testing.T) {
		var sec []byte
		sec = binary.LittleEndian.AppendUint32(sec, 2)
		appendV2 := func(ep, lsn uint64, ptrs, items, wheel, sPtrs, sItems int64) {
			sec = binary.LittleEndian.AppendUint64(sec, ep)
			sec = binary.LittleEndian.AppendUint64(sec, lsn)
			sec = binary.LittleEndian.AppendUint64(sec, uint64(ptrs))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(items))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(wheel))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(sPtrs))
			sec = binary.LittleEndian.AppendUint64(sec, uint64(sItems))
		}
		appendV2(4, 120, 1, 3, 2, 5, 11)
		appendV2(8, 300, 0, 0, 0, 2, 6)

		blob := buildMemColdIndexSnapBlob(memColdIndexSnapVersionV2, 8, 8, 1, sec)
		dst := NewMemColdIndex()
		defer func() { _ = dst.Close() }()
		require.NoError(t, installMemColdIndexBlob(dst, blob))

		b1, ok, err := dst.GetCheckpointCut(4)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, ColdCheckpointCutBinding{
			CutEpoch:             4,
			CheckpointLSN:        120,
			EvictedPtrCount:      1,
			EvictedItemCount:     3,
			EvictedWheelCount:    2,
			ShallowFIFOPtrCount:  5,
			ShallowFIFOItemCount: 11,
		}, b1)

		b2, ok, err := dst.GetCheckpointCut(8)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, ColdCheckpointCutBinding{
			CutEpoch:             8,
			CheckpointLSN:        300,
			ShallowFIFOPtrCount:  2,
			ShallowFIFOItemCount: 6,
		}, b2)
	})

	t.Run("LegacyV2_ZeroAndTruncatedBindings", func(t *testing.T) {
		// Zero bindings under v2 decodes cleanly.
		zeroSec := binary.LittleEndian.AppendUint32(nil, 0)
		dstZero := NewMemColdIndex()
		defer func() { _ = dstZero.Close() }()
		require.NoError(t, installMemColdIndexBlob(dstZero, buildMemColdIndexSnapBlob(memColdIndexSnapVersionV2, 2, 2, 0, zeroSec)))

		// Truncated v2 cut binding record must fail with ErrColdIndexCorrupt.
		truncSec := binary.LittleEndian.AppendUint32(nil, 1)
		truncSec = append(truncSec, make([]byte, 20)...)
		dstTrunc := NewMemColdIndex()
		defer func() { _ = dstTrunc.Close() }()
		err := installMemColdIndexBlob(dstTrunc, buildMemColdIndexSnapBlob(memColdIndexSnapVersionV2, 2, 2, 0, truncSec))
		require.ErrorIs(t, err, ErrColdIndexCorrupt)

		// Wrong width (64-byte binding under v2) must also fail with ErrColdIndexCorrupt.
		wrongWidthSec := binary.LittleEndian.AppendUint32(nil, 1)
		wrongWidthSec = binary.LittleEndian.AppendUint64(wrongWidthSec, 5)
		wrongWidthSec = append(wrongWidthSec, make([]byte, coldIdxCutBindingValLen)...)
		dstWrong := NewMemColdIndex()
		defer func() { _ = dstWrong.Close() }()
		err = installMemColdIndexBlob(dstWrong, buildMemColdIndexSnapBlob(memColdIndexSnapVersionV2, 5, 5, 0, wrongWidthSec))
		require.ErrorIs(t, err, ErrColdIndexCorrupt)
	})

	t.Run("V3_LengthPrefixedWithCutIDRoundTrip", func(t *testing.T) {
		src := NewMemColdIndex()
		defer func() { _ = src.Close() }()

		want1 := ColdCheckpointCutBinding{
			CutEpoch:             5,
			CheckpointLSN:        500,
			EvictedPtrCount:      3,
			EvictedItemCount:     12,
			EvictedWheelCount:    4,
			ShallowFIFOPtrCount:  2,
			ShallowFIFOItemCount: 7,
			CutID:                [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		}
		want2 := ColdCheckpointCutBinding{
			CutEpoch:             9,
			CheckpointLSN:        900,
			EvictedPtrCount:      1,
			EvictedItemCount:     1,
			EvictedWheelCount:    1,
			ShallowFIFOPtrCount:  0,
			ShallowFIFOItemCount: 0,
			CutID:                [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		}
		require.NoError(t, src.RecordCheckpointCut(want1))
		require.NoError(t, src.RecordCheckpointCut(want2))

		pinID, files, unpin, err := src.PinSnapshotWithHandle()
		require.NoError(t, err)
		defer unpin()
		require.Len(t, files, 1)
		require.Equal(t, memColdIndexSnapFilename, files[0].Name)

		raw := make([]byte, files[0].Size)
		var off int64
		for off < files[0].Size {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, files[0].Name, off, raw[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			off += int64(n)
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.Equal(t, files[0].Size, off)
		require.Equal(t, memColdIndexSnapVersionV3, raw[4], fmt.Sprintf("expected v3 header version, got %d", raw[4]))

		dst := NewMemColdIndex()
		defer func() { _ = dst.Close() }()
		require.NoError(t, installMemColdIndexBlob(dst, raw))

		got1, ok, err := dst.GetCheckpointCut(5)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want1, got1)

		got2, ok, err := dst.GetCheckpointCut(9)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want2, got2)

		// Truncated v3 length-prefixed binding must be rejected with ErrColdIndexCorrupt.
		var truncV3 []byte
		truncV3 = binary.LittleEndian.AppendUint32(truncV3, 1)
		truncV3 = binary.LittleEndian.AppendUint64(truncV3, 5)
		truncV3 = binary.LittleEndian.AppendUint32(truncV3, coldIdxCutBindingValLen)
		truncV3 = append(truncV3, make([]byte, 10)...)
		dstBad := NewMemColdIndex()
		defer func() { _ = dstBad.Close() }()
		require.ErrorIs(t, installMemColdIndexBlob(dstBad, buildMemColdIndexSnapBlob(memColdIndexSnapVersionV3, 5, 5, 0, truncV3)), ErrColdIndexCorrupt)
	})
}
