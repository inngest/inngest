package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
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

		// Pairing an evicted 0x13 with zero CutID MUST fail validation.
		legacySnap := *snapA
		legacySnap.ColdIdxCutID = [16]byte{}
		legacyCkpt := ckptA
		legacyCkpt.Payload = encodeCheckpointPayload(&legacySnap)
		require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(legacyCkpt.Payload[4:6]))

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

	t.Run("ODirectColdItems", func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)

		makeODirectStack := func(seed uint64, name string, ptr queue.PointerKey, prefix string) (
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
				VShard:                     1,
				Log:                        log,
				Clock:                      clk,
				Cold:                       cq,
				ColdIndex:                  peb,
				MaxKHot:                    1,
				MinKHot:                    1,
				DisableColdPointerEviction: true,
				DisableShallowColdFIFO:     true,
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

		ptrA := makeTestPointerKey(1, 2, 3, 4, 1, 1, 501)
		ptrB := makeTestPointerKey(1, 2, 3, 4, 1, 1, 502)

		clkA, cqA, idxA, ckptA, snapA := makeODirectStack(7501, "cutid-odirect-a", ptrA, "odirect-a")
		_, _, idxB, ckptB, snapB := makeODirectStack(7502, "cutid-odirect-b", ptrB, "odirect-b")

		// Both cuts have zero evicted pointers and zero shallow FIFO pointers,
		// live ODirect cold items, identical (CutEpoch, CheckpointLSN, counts),
		// and distinct non-zero 128-bit CutIDs.
		require.Equal(t, ckptA.CheckpointLSN, ckptB.CheckpointLSN)
		require.Equal(t, snapA.ColdIdxCommittedEpoch, snapB.ColdIdxCommittedEpoch)
		require.Equal(t, int64(0), snapA.EvictedColdPtrCount)
		require.Equal(t, int64(0), snapB.EvictedColdPtrCount)
		require.NotEqual(t, [16]byte{}, snapA.ColdIdxCutID)
		require.NotEqual(t, [16]byte{}, snapB.ColdIdxCutID)
		require.NotEqual(t, snapA.ColdIdxCutID, snapB.ColdIdxCutID)
		require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(ckptA.Payload[4:6]))

		bA, okA, err := idxA.GetCheckpointCut(snapA.ColdIdxCommittedEpoch)
		require.NoError(t, err)
		require.True(t, okA)
		require.Equal(t, int64(0), bA.ShallowFIFOPtrCount)
		require.Equal(t, int64(0), bA.ShallowFIFOItemCount)
		require.Equal(t, snapA.ColdIdxCutID, bA.CutID)

		// Restoring Table A's ODirect-indexed 0x13 against unrelated Table B's Aux MUST fail.
		badLog := NewLocalLog()
		badTbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        badLog,
			Clock:                      clkA,
			Cold:                       cqA,
			ColdIndex:                  idxB,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		badLog.BindTable(badTbl)
		defer func() { _ = badTbl.Close() }()
		require.ErrorIs(t, badTbl.RestoreFromCheckpoint(ckptA), errBadCheckpoint)

		// Restoring Table A's ODirect-indexed 0x13 onto a Table with no matching Aux MUST fail.
		noAuxLog := NewLocalLog()
		noAuxTbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        noAuxLog,
			Clock:                      clkA,
			Cold:                       cqA,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		noAuxLog.BindTable(noAuxTbl)
		defer func() { _ = noAuxTbl.Close() }()
		require.ErrorIs(t, noAuxTbl.RestoreFromCheckpoint(ckptA), errBadCheckpoint)

		// Restoring Table A's ODirect-indexed 0x13 against Table A's Aux succeeds,
		// deduplicates the cold item, and serves it cleanly on GetItem.
		goodLog := NewLocalLog()
		goodTbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        goodLog,
			Clock:                      clkA,
			Cold:                       cqA,
			ColdIndex:                  idxA,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		goodLog.BindTable(goodTbl)
		defer func() { _ = goodTbl.Close() }()
		require.NoError(t, goodTbl.RestoreFromCheckpoint(ckptA))

		// Cold item "odirect-a-1" must be visible via GetItem and deduplicated on Enqueue.
		coldKey := queue.HashItemID([]byte("odirect-a-1"))
		got, err := goodTbl.GetItem(ctx, coldKey)
		require.NoError(t, err)
		require.Equal(t, []byte("odirect-a-1"), got.ItemID)

		_, dupErr := goodTbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA,
			GroupID: makeGroupIDWithTS(clkA.NowMS(), 2),
			ItemID:  []byte("odirect-a-1"),
			AtMS:    clkA.NowMS() + 1,
			Payload: []byte("dup"),
		})
		require.ErrorIs(t, dupErr, queue.ErrDuplicateItem)
	})

	t.Run("EvictedPayloadRejectsZeroCutID", func(t *testing.T) {
		snap := ckptSnapshot{
			NextLeaseToken:       10,
			EvictedColdPtrCount:  1,
			EvictedColdItemCount: 1,
			ColdIdxCutID:         [16]byte{1, 2, 3},
		}
		raw := encodeCheckpointPayload(&snap)
		require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(raw[4:6]))
		zeroSnap := snap
		zeroSnap.ColdIdxCutID = [16]byte{}
		zeroed := encodeCheckpointPayload(&zeroSnap)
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

func TestTruncate_RefusesDroppingPartiallyAppliedRecord(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(7601))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/truncate-partial-apply",
		FS:            vfs.NewMem(),
		Cache:         pebble.NewCache(4 << 20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = peb.Close() }()

	transientErr := errors.New("transient cold index lookup error")
	idx := &transientGetItemColdIndex{
		ColdIndex: peb,
		err:       transientErr,
	}

	ptr0 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 601)
	ptr1 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 602)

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
	r0 := enqueueFutureJob(t, tbl, ptr0, "trunc-item-0", 1, now)
	r1 := enqueueFutureJob(t, tbl, ptr1, "trunc-item-1", 2, now+1)
	require.Equal(t, uint64(2), tbl.AppliedLSN())
	// Keep persistedCommitLSN at 2 so only partialApplyLSN guards LSN 3.
	tbl.SetPersistedCommitLSN(2)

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
			ItemID:         []byte("trunc-item-0"),
			Payload:        []byte("payload-trunc-item-0"),
			LeaseToken:     tbl.leaseTokenPrefix | 30,
			LeaseExpiresAt: now + 30_000,
			NowMS:          now + 100,
			OwnerID:        [16]byte{3},
		},
		{
			Op:             OpClaim,
			Pointer:        ptr1,
			ItemIDHash:     r1.ItemIDHash,
			GroupID:        makeGroupIDWithTS(now+1, 2),
			AtMS:           now + 1,
			EnqueueLSN:     r1.LSN,
			ExpectedMutLSN: r1.LSN,
			ItemID:         []byte("trunc-item-1"),
			Payload:        []byte("payload-trunc-item-1"),
			LeaseToken:     tbl.leaseTokenPrefix | 31,
			LeaseExpiresAt: now + 30_000,
			NowMS:          now + 100,
			OwnerID:        [16]byte{3},
		},
	}
	require.NoError(t, tbl.AddReplicated(claimLSN, AppendMutations(nil, muts)))
	tbl.committed.Store(claimLSN)

	coordDone := make(chan struct{})
	go func() {
		defer close(coordDone)
		<-triggerSpillCh
		tbl.coldGateMu.Lock()
		spillSingleHotItemUnderColdGateLocked(t, tbl, cq, peb, ptr1, r1.ItemIDHash)
		close(spilledCh)

		waitForTableCondition(t, tbl, 5*time.Second, func() bool {
			return tbl.partialApplyLSN == claimLSN && tbl.applyDraining
		})
		idx.failRemaining.Store(1)
		tbl.coldGateMu.Unlock()
	}()

	applyErr := tbl.Apply(claimLSN)
	require.ErrorIs(t, applyErr, transientErr)
	<-coordDone

	require.Equal(t, uint64(2), tbl.AppliedLSN())
	require.Equal(t, claimLSN, tbl.PartialApplyLSN())

	// TruncateStrict(2) MUST reject dropping partially applied LSN 3.
	require.ErrorIs(t, tbl.TruncateStrict(2), queue.ErrTruncateBelowCommitted)

	// Truncate(2) MUST clamp to LSN 3 without dropping the record or clearing partialApplyLSN.
	tbl.Truncate(2)
	require.Equal(t, claimLSN, tbl.PartialApplyLSN())
	require.Equal(t, claimLSN, tbl.lastLSN.Load())
	require.Equal(t, claimLSN, tbl.committed.Load())

	tbl.cmu.Lock()
	tbl.qmu.Lock()
	require.NotNil(t, tbl.overlayHead)
	require.Equal(t, claimLSN, tbl.overlayHead.lsn)
	require.Equal(t, 1, tbl.overlayHead.resumeIdx)
	tbl.qmu.Unlock()
	tbl.cmu.Unlock()

	// Checkpoint at LSN 2 must still defer while LSN 3 is partially applied.
	_, wrote, err := tbl.SpillAndCheckpoint(ctx, 2)
	require.NoError(t, err)
	require.False(t, wrote)

	// Subsequent retry completes cleanly and advances AppliedLSN to 3.
	require.NoError(t, tbl.Apply(claimLSN))
	require.Equal(t, claimLSN, tbl.AppliedLSN())
	require.Equal(t, uint64(0), tbl.PartialApplyLSN())
	_, leased0 := tbl.inProg.Get(r0.ItemIDHash)
	_, leased1 := tbl.inProg.Get(r1.ItemIDHash)
	require.True(t, leased0)
	require.True(t, leased1)
}

func TestApply_CallerPartialRetryNoOutcomeRaceOrStaleErr(t *testing.T) {
	setupPartialCallerRecord := func(t *testing.T, name string, seed uint64) (
		*Table, *overlayRec, uint64, error,
	) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))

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

		transientErr := errors.New("transient cold lookup failure")
		idx := &transientGetItemColdIndex{
			ColdIndex: peb,
			err:       transientErr,
		}

		ptr0 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 701)
		ptr1 := makeTestPointerKey(1, 2, 3, 4, 1, 1, 702)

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
		t.Cleanup(func() { _ = tbl.Close() })

		now := clk.NowMS()
		r0 := enqueueFutureJob(t, tbl, ptr0, "caller-item-0", 1, now)
		r1 := enqueueFutureJob(t, tbl, ptr1, "caller-item-1", 2, now+1)
		require.Equal(t, uint64(2), tbl.AppliedLSN())

		muts := []Mutation{
			{
				Op:             OpClaim,
				Pointer:        ptr0,
				ItemIDHash:     r0.ItemIDHash,
				GroupID:        makeGroupIDWithTS(now, 1),
				AtMS:           now,
				EnqueueLSN:     r0.LSN,
				ExpectedMutLSN: r0.LSN,
				ItemID:         []byte("caller-item-0"),
				Payload:        []byte("payload-caller-item-0"),
				LeaseToken:     tbl.leaseTokenPrefix | 40,
				LeaseExpiresAt: now + 30_000,
				NowMS:          now + 100,
				OwnerID:        [16]byte{4},
			},
			{
				Op:             OpClaim,
				Pointer:        ptr1,
				ItemIDHash:     r1.ItemIDHash,
				GroupID:        makeGroupIDWithTS(now+1, 2),
				AtMS:           now + 1,
				EnqueueLSN:     r1.LSN,
				ExpectedMutLSN: r1.LSN,
				ItemID:         []byte("caller-item-1"),
				Payload:        []byte("payload-caller-item-1"),
				LeaseToken:     tbl.leaseTokenPrefix | 41,
				LeaseExpiresAt: now + 30_000,
				NowMS:          now + 100,
				OwnerID:        [16]byte{4},
			},
		}

		// Stage a caller-owned overlayRec (hasCaller = true) without auto-committing.
		log.AutoCommit = false
		rec, err := tbl.prepareOverlayRec(muts, true)
		require.NoError(t, err)
		staged, err := tbl.stagePreparedLocked(rec)
		require.NoError(t, err)
		claimLSN := staged.LSN
		require.Equal(t, uint64(3), claimLSN)
		tbl.committed.Store(claimLSN)

		coordDone := make(chan struct{})
		go func() {
			defer close(coordDone)
			<-triggerSpillCh
			tbl.coldGateMu.Lock()
			spillSingleHotItemUnderColdGateLocked(t, tbl, cq, peb, ptr1, r1.ItemIDHash)
			close(spilledCh)

			waitForTableCondition(t, tbl, 5*time.Second, func() bool {
				return tbl.partialApplyLSN == claimLSN && tbl.applyDraining
			})
			idx.failRemaining.Store(1)
			tbl.coldGateMu.Unlock()
		}()

		err = tbl.Apply(claimLSN)
		require.ErrorIs(t, err, transientErr)
		<-coordDone

		// Verify r.outcome holds a fresh immutable error outcome distinct from r.partialOut,
		// and r.partialOut.err was cleared so retry cannot inherit a stale error.
		published := rec.outcome.Load()
		require.NotNil(t, published)
		require.ErrorIs(t, published.err, transientErr)
		tbl.cmu.Lock()
		require.NotNil(t, rec.partialOut)
		require.True(t, published != rec.partialOut, "r.outcome must never alias mutable r.partialOut")
		require.NoError(t, rec.partialOut.err, "r.partialOut.err must be nil when re-attached for retry")
		require.Len(t, rec.partialOut.claimed, 1)
		tbl.cmu.Unlock()

		return tbl, rec, claimLSN, transientErr
	}

	t.Run("RetrySuccessClearsStaleTransientErr", func(t *testing.T) {
		tbl, rec, claimLSN, _ := setupPartialCallerRecord(t, "caller-retry-clean", 7701)
		defer tbl.releaseOverlayRec(rec)

		// Retry completes claim 1 cleanly and replaces r.outcome with the full outcome.
		require.NoError(t, tbl.Apply(claimLSN))
		require.Equal(t, claimLSN, tbl.AppliedLSN())

		out := tbl.waitOverlayOutcome(claimLSN, rec)
		require.NotNil(t, out)
		require.NoError(t, out.err, "successful retry must not leak stale transient error in out.err")
		require.Len(t, out.claimed, 2)
		require.Equal(t, []byte("caller-item-0"), out.claimed[0].ItemID)
		require.Equal(t, []byte("caller-item-1"), out.claimed[1].ItemID)
	})

	t.Run("ConcurrentWaitOverlayOutcomeAndRetryRaceFree", func(t *testing.T) {
		for iter := 0; iter < 8; iter++ {
			tbl, rec, claimLSN, transientErr := setupPartialCallerRecord(t, fmt.Sprintf("caller-retry-race-%d", iter), uint64(7710+iter))
			start := make(chan struct{})
			var wg sync.WaitGroup
			var applyErr error
			var observed *applyOutcome

			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				applyErr = tbl.Apply(claimLSN)
			}()
			go func() {
				defer wg.Done()
				<-start
				observed = tbl.waitOverlayOutcome(claimLSN, rec)
			}()
			close(start)
			wg.Wait()

			require.NoError(t, applyErr)
			require.NotNil(t, observed)
			if observed.err != nil {
				require.ErrorIs(t, observed.err, queue.ErrMutationOutcomeUnknown)
				require.ErrorContains(t, observed.err, transientErr.Error())
			} else {
				require.Len(t, observed.claimed, 2)
			}
			// After retry finishes, waitOverlayOutcome must always see the clean 2-item outcome.
			finalOut := tbl.waitOverlayOutcome(claimLSN, rec)
			require.NotNil(t, finalOut)
			require.NoError(t, finalOut.err)
			require.Len(t, finalOut.claimed, 2)
			tbl.releaseOverlayRec(rec)
		}
	})
}

func TestClose_RacesWithSpillAndCheckpointAndMaintainCold(t *testing.T) {
	t.Run("DeterministicCloseBeforeCheckpointAcquiresColdGate", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC))

		coldFS := sim.NewSimFS(sim.NewRand(7801))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/close-race-ckpt",
			FS:            vfs.NewMem(),
			Cache:         pebble.NewCache(4 << 20),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = peb.Close() }()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        log,
			Clock:                      clk,
			Cold:                       cq,
			ColdIndex:                  peb,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)

		ptr := makeTestPointerKey(1, 2, 3, 4, 1, 1, 801)
		now := clk.NowMS()
		enqueueFutureJob(t, tbl, ptr, "close-ckpt-0", 1, now)
		enqueueFutureJob(t, tbl, ptr, "close-ckpt-1", 2, now+1)
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
		baseCkpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
		require.NoError(t, err)
		require.True(t, wrote)
		require.Equal(t, uint64(2), baseCkpt.CheckpointLSN)

		// Enqueue another item and mark pointer dirty so Close must clear coldDirtyPtrs.
		enqueueFutureJob(t, tbl, ptr, "close-ckpt-2", 3, now+2)
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		st.markColdDirtyLocked(ptr.PointerHash())
		st.mu.Unlock()

		// Deterministically close tbl AFTER SpillAndCheckpoint passed its initial
		// closed check and right before it acquires coldGateMu.
		beforeCaptureCh := make(chan struct{})
		closeDoneCh := make(chan struct{})
		var once sync.Once
		sim.SetPointHook(func(point string) {
			if point == "queue.checkpoint.before_capture" {
				once.Do(func() {
					close(beforeCaptureCh)
					<-closeDoneCh
				})
			}
		})
		defer sim.SetPointHook(nil)

		ckptDone := make(chan struct {
			wrote bool
			err   error
		}, 1)
		go func() {
			_, w, cErr := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
			ckptDone <- struct {
				wrote bool
				err   error
			}{wrote: w, err: cErr}
		}()

		<-beforeCaptureCh
		require.NoError(t, tbl.Close())
		close(closeDoneCh)

		res := <-ckptDone
		require.ErrorIs(t, res.err, queue.ErrClosed)
		require.False(t, res.wrote)

		// No checkpoint may have been written after Close (latest stays at LSN 2).
		latest, hasLatest := cq.LatestCheckpoint(1)
		require.True(t, hasLatest)
		require.Equal(t, uint64(2), latest.CheckpointLSN)

		// Close must have cleared st.coldDirtyPtrs across stripes.
		st.mu.Lock()
		require.Empty(t, st.coldDirtyPtrs)
		st.mu.Unlock()
	})

	t.Run("DeterministicCloseBeforeMaintainColdAcquiresColdGate", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC))

		coldFS := sim.NewSimFS(sim.NewRand(7802))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		peb, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/close-race-maint",
			FS:            vfs.NewMem(),
			Cache:         pebble.NewCache(4 << 20),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = peb.Close() }()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        log,
			Clock:                      clk,
			Cold:                       cq,
			ColdIndex:                  peb,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)

		ptr := makeTestPointerKey(1, 2, 3, 4, 1, 1, 802)
		now := clk.NowMS()
		enqueueFutureJob(t, tbl, ptr, "close-maint-0", 1, now)
		enqueueFutureJob(t, tbl, ptr, "close-maint-1", 2, now+1)
		tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
		require.NoError(t, err)
		require.True(t, wrote)

		// Mark pointer dirty while holding coldGateMu so MaintainCold would drop
		// live FIFO data if it ran after Close cleared ptrReg.
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		st.markColdDirtyLocked(ptr.PointerHash())
		st.mu.Unlock()

		tbl.coldGateMu.Lock()
		maintStarted := make(chan struct{})
		maintErrCh := make(chan error, 1)
		go func() {
			close(maintStarted)
			_, mErr := tbl.MaintainCold(ctx, clk.NowMS(), 1, 0)
			maintErrCh <- mErr
		}()
		<-maintStarted
		// Yield briefly so MaintainCold enters past its initial closed check and blocks on coldGateMu.
		runtime.Gosched()

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- tbl.Close()
		}()

		// Wait deterministically until Close has set tbl.closed = true before unlocking coldGateMu.
		deadline := time.Now().Add(5 * time.Second)
		for !tbl.closed.Load() {
			require.True(t, time.Now().Before(deadline), "timed out waiting for Close to mark table closed")
			runtime.Gosched()
		}
		tbl.coldGateMu.Unlock()

		require.NoError(t, <-closeErrCh)
		require.ErrorIs(t, <-maintErrCh, queue.ErrClosed)

		// Verify live cold FIFO item was NOT dropped: restoring onto a fresh Table
		// recovers both items cleanly.
		restLog := NewLocalLog()
		restTbl, err := NewTable(TableOptions{
			VShard:                     1,
			Log:                        restLog,
			Clock:                      clk,
			Cold:                       cq,
			ColdIndex:                  peb,
			MaxKHot:                    1,
			MinKHot:                    1,
			DisableColdPointerEviction: true,
			DisableShallowColdFIFO:     true,
		})
		require.NoError(t, err)
		restLog.BindTable(restTbl)
		defer func() { _ = restTbl.Close() }()
		require.NoError(t, restTbl.RestoreFromCheckpoint(ckpt))

		c1, err := restTbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 30_000, OwnerID: [16]byte{5}})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)
		require.NoError(t, restTbl.refillPointerFromCold(ctx, ptr, 1, 1))
		clk.Advance(time.Second)
		c2, err := restTbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 30_000, OwnerID: [16]byte{5}})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1)
		require.Equal(t, []byte("close-maint-1"), c2.Items[0].ItemID)
	})
}

func TestColdIndex_ScrubPrunesSupersededCutBindings(t *testing.T) {
	ctx := context.Background()

	type idxCase struct {
		name   string
		open   func(t *testing.T) (idx ColdIndex, reopen func() ColdIndex, newDest func() ColdIndex)
	}

	cases := []idxCase{
		{
			name: "Pebble",
			open: func(t *testing.T) (ColdIndex, func() ColdIndex, func() ColdIndex) {
				memFS := vfs.NewMem()
				cache := pebble.NewCache(4 << 20)
				openDB := func(dir string, fs vfs.FS) *PebbleColdIndex {
					p, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
						Dir:           dir,
						FS:            fs,
						Cache:         cache,
						MemTableBytes: 2 << 20,
					})
					require.NoError(t, err)
					return p
				}
				p := openDB("/scrub-cut-bindings", memFS)
				reopen := func() ColdIndex {
					require.NoError(t, p.Close())
					p = openDB("/scrub-cut-bindings", memFS)
					return p
				}
				newDest := func() ColdIndex {
					return openDB("/scrub-cut-bindings-dest", vfs.NewMem())
				}
				t.Cleanup(func() {
					_ = p.Close()
					cache.Unref()
				})
				return p, reopen, newDest
			},
		},
		{
			name: "Mem",
			open: func(t *testing.T) (ColdIndex, func() ColdIndex, func() ColdIndex) {
				m := NewMemColdIndex()
				t.Cleanup(func() { _ = m.Close() })
				return m, nil, func() ColdIndex { return NewMemColdIndex() }
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, reopen, newDest := tc.open(t)

			makeBinding := func(ep, lsn uint64, tag byte) ColdCheckpointCutBinding {
				return ColdCheckpointCutBinding{
					CutEpoch:             ep,
					CheckpointLSN:        lsn,
					EvictedPtrCount:      1,
					EvictedItemCount:     2,
					EvictedWheelCount:    1,
					ShallowFIFOPtrCount:  1,
					ShallowFIFOItemCount: 3,
					CutID:                [16]byte{tag, byte(ep), byte(lsn)},
				}
			}

			b2 := makeBinding(2, 20, 0x22)
			b4 := makeBinding(4, 40, 0x44)
			b6 := makeBinding(6, 60, 0x66)
			b8 := makeBinding(8, 80, 0x88)

			for _, b := range []ColdCheckpointCutBinding{b2, b4, b6, b8} {
				require.NoError(t, idx.RecordCheckpointCut(b))
			}
			require.NoError(t, idx.Flush(ctx))

			// Before ScrubStep runs, ALL prior cut bindings must still be retained
			// (crash-safe before WriteCheckpoint commits a newer cut).
			for _, want := range []ColdCheckpointCutBinding{b2, b4, b6, b8} {
				got, ok, err := idx.GetCheckpointCut(want.CutEpoch)
				require.NoError(t, err)
				require.True(t, ok, "binding for epoch %d must exist before scrub", want.CutEpoch)
				require.Equal(t, want, got)
			}

			// Pin a snapshot BEFORE scrubbing so we verify active snapshot pins keep older bindings.
			pinID, files, unpin, err := idx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer unpin()

			// Run bounded ScrubStep with maxKeys=1 (testing cursor resumption across 'b' keys)
			// up to maxEpoch=6.
			var cur ColdIndexScrubCursor
			totalDeleted := 0
			steps := 0
			for {
				stats, sErr := idx.ScrubStep(ctx, &cur, 1, 6, nil, nil)
				require.NoError(t, sErr)
				totalDeleted += stats.Deleted
				steps++
				require.Less(t, steps, 32, "scrub did not converge")
				if stats.Done {
					break
				}
			}
			require.Equal(t, coldIdxScrubPhaseDone, cur.Phase)
			require.Equal(t, 2, totalDeleted, "expected epochs 2 and 4 to be pruned")
			require.NoError(t, idx.Flush(ctx))

			verifyPostScrub := func(checkIdx ColdIndex) {
				for _, ep := range []uint64{2, 4} {
					_, ok, gErr := checkIdx.GetCheckpointCut(ep)
					require.NoError(t, gErr)
					require.False(t, ok, "binding for superseded epoch %d must be pruned", ep)
				}
				for _, want := range []ColdCheckpointCutBinding{b6, b8} {
					got, ok, gErr := checkIdx.GetCheckpointCut(want.CutEpoch)
					require.NoError(t, gErr)
					require.True(t, ok, "binding for epoch %d >= maxEpoch must be preserved", want.CutEpoch)
					require.Equal(t, want, got)
				}
			}
			verifyPostScrub(idx)

			// Verify the pinned snapshot taken before scrub STILL contains all 4 bindings.
			dest := newDest()
			defer func() { _ = dest.Close() }()
			require.NoError(t, dest.WipeForInstall())
			for _, f := range files {
				var off int64
				buf := make([]byte, 4096)
				for {
					n, rErr := idx.ReadSnapshotChunkForPin(pinID, f.Name, off, buf)
					if n > 0 {
						require.NoError(t, dest.WriteSnapshotChunk(f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
					require.NoError(t, rErr)
				}
				require.NoError(t, dest.FinalizeSnapshotFile(f.Name))
			}
			require.NoError(t, dest.CommitSnapshotInstall())

			for _, want := range []ColdCheckpointCutBinding{b2, b4, b6, b8} {
				got, ok, gErr := dest.GetCheckpointCut(want.CutEpoch)
				require.NoError(t, gErr)
				require.True(t, ok, "pinned snapshot must retain epoch %d", want.CutEpoch)
				require.Equal(t, want, got)
			}

			// For Pebble, reopen after unpinning to confirm pruning persisted durably.
			unpin()
			if reopen != nil {
				reopened := reopen()
				verifyPostScrub(reopened)
			}
		})
	}
}

type preResolveSpillColdIndex struct {
	ColdIndex
	onGetItem func(itemKey queue.ItemKey)
}

func (w *preResolveSpillColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	if w.onGetItem != nil {
		w.onGetItem(itemKey)
	}
	return w.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

// Verifies that when an item in a multi-claim replicated batch is still hot
// during collectApplyColdNeedsLocked and spills to ColdIndex before
// resolveApplyColdOffLock samples spillSeq, the optimistic apply path detects
// resolved.spillSeq != spillSeqBefore, retries, and leases every item instead
// of silently skipping the newly spilled item.
func TestApply_OptimisticPreflightDetectsConcurrentSpillBeforeResolve(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(9901))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       128 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	baseIdx := NewMemColdIndex()
	defer func() { _ = baseIdx.Close() }()

	var (
		tbl          *Table
		ptr          queue.PointerKey
		spilledOnce  atomic.Bool
		resolveCalls atomic.Int32
	)
	wrappedIdx := &preResolveSpillColdIndex{
		ColdIndex: baseIdx,
		onGetItem: func(_ queue.ItemKey) {
			// On the very first off-lock GetItem inside resolveApplyColdOffLock,
			// spill ptr's remaining hot tail to ColdIndex so items omitted from
			// needItems (still hot during collectApplyColdNeedsLocked) move to
			// ColdIndex right as resolveApplyColdOffLock runs.
			if resolveCalls.Add(1) == 1 && spilledOnce.CompareAndSwap(false, true) {
				require.NoError(t, tbl.spillPointerUpTo(ptr, 1, tbl.Stats().AppliedLSN))
			}
		},
	}

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err = NewTable(TableOptions{
		VShard:    22,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: wrappedIdx,
		MaxKHot:   4,
		MinKHot:   1,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr = makeTestPointerKey(1, 2, 3, 4, 1, 77, 1)
	gid := makeGroupIDWithTS(now, 77)

	// Enqueue 4 items; spill item 3 to ColdIndex so items 0..2 stay hot and
	// item 3 is cold (ensuring collectApplyColdNeedsLocked populates needItems
	// with item 3 while omitting hot items 0..2).
	var enqResps [4]queue.EnqueueResp
	for i := range 4 {
		r, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("opt-spill-item-%d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("payload"),
		})
		require.NoError(t, enqErr)
		enqResps[i] = r
	}
	require.NoError(t, tbl.spillPointerUpTo(ptr, 3, tbl.Stats().AppliedLSN))
	require.Equal(t, int64(3), tbl.Stats().HotItemCount)
	require.Equal(t, int64(1), tbl.Stats().ColdItemCount)

	// Build a replicated 4-claim batch covering hot items 0..2 and cold item 3.
	// During the first resolveApplyColdOffLock call (for item 3), the hook spills
	// items 1..2 to ColdIndex. Apply must detect spillSeq != spillSeqBefore,
	// re-resolve, and lease all 4 items cleanly.
	clk.Advance(time.Second)
	claimNow := clk.NowMS()
	muts := make([]Mutation, 4)
	for i := range 4 {
		muts[i] = Mutation{
			Op:             OpClaim,
			Pointer:        ptr,
			ItemIDHash:     enqResps[i].ItemIDHash,
			GroupID:        gid,
			AtMS:           now + int64(i+1),
			EnqueueLSN:     enqResps[i].LSN,
			ExpectedMutLSN: enqResps[i].LSN,
			NowMS:          claimNow,
			LeaseToken:     tbl.leaseTokenPrefix | uint64(i+100),
			LeaseExpiresAt: claimNow + 30_000,
			OwnerID:        [16]byte{1},
			ItemID:         []byte(fmt.Sprintf("opt-spill-item-%d", i)),
			Payload:        []byte("payload"),
		}
	}
	payload := AppendMutations(nil, muts)
	nextLSN := tbl.Stats().AppliedLSN + 1
	require.NoError(t, tbl.AddReplicated(nextLSN, payload))
	tbl.committed.Store(nextLSN)
	tbl.SetPersistedCommitLSN(nextLSN)
	require.NoError(t, tbl.Apply(nextLSN))

	require.True(t, spilledOnce.Load(), "hook must have triggered concurrent spill")
	require.GreaterOrEqual(t, resolveCalls.Load(), int32(2), "apply must have retried cold resolution after concurrent spill")
	st := tbl.Stats()
	require.Equal(t, int64(4), st.InProgCount, "all 4 items (including items spilled between preflight and resolve) must be leased")
	require.Equal(t, int64(0), st.HotItemCount)
}
