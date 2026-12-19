package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/stretchr/testify/require"
)

// blockingDeleteColdIndex intercepts DeleteKeys / DeleteShallowFIFOKeys /
// DeleteReadyKeys to coordinate deterministic concurrency tests proving that
// coldGateMu is NOT held during off-gate delete I/O and that Restore/Close
// properly quiesce in-flight deletes.
type blockingDeleteColdIndex struct {
	ColdIndex

	mu           sync.Mutex
	blockOnMatch func(keys []ColdIndexDeleteKey) bool
	entered      chan struct{}
	release      chan struct{}
	enteredOnce  sync.Once
	failOnMatch  func(keys []ColdIndexDeleteKey) error
	inFlight     atomic.Int32
}

func (b *blockingDeleteColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	b.inFlight.Add(1)
	defer b.inFlight.Add(-1)

	b.mu.Lock()
	shouldBlock := b.blockOnMatch == nil || b.blockOnMatch(keys)
	entered := b.entered
	release := b.release
	failFn := b.failOnMatch
	b.mu.Unlock()

	if shouldBlock && entered != nil && release != nil {
		b.enteredOnce.Do(func() { close(entered) })
		<-release
	}
	if failFn != nil {
		if err := failFn(keys); err != nil {
			return err
		}
	}
	return b.ColdIndex.DeleteKeys(maxSpillEpoch, keys)
}

func (b *blockingDeleteColdIndex) DeleteShallowFIFOKeys(maxSpillEpoch uint64, keys []ShallowFIFOKey) error {
	b.inFlight.Add(1)
	defer b.inFlight.Add(-1)

	b.mu.Lock()
	entered := b.entered
	release := b.release
	b.mu.Unlock()
	if entered != nil && release != nil {
		b.enteredOnce.Do(func() { close(entered) })
		<-release
	}
	return b.ColdIndex.DeleteShallowFIFOKeys(maxSpillEpoch, keys)
}

func (b *blockingDeleteColdIndex) DeleteReadyKeys(maxEpoch uint64, ptrKeys []ColdReadyPtrKey, scopeKeys []ColdReadyScopeKey) error {
	b.inFlight.Add(1)
	defer b.inFlight.Add(-1)

	b.mu.Lock()
	entered := b.entered
	release := b.release
	b.mu.Unlock()
	if entered != nil && release != nil {
		b.enteredOnce.Do(func() { close(entered) })
		<-release
	}
	return b.ColdIndex.DeleteReadyKeys(maxEpoch, ptrKeys, scopeKeys)
}

// TestIdxDeleteOffGate_DoesNotBlockColdGateOrClaimRefill verifies that while
// Pebble/ColdIndex DeleteKeys is running slowly, coldGateMu is unlocked so
// concurrent ClaimBatch cold refills proceed immediately without stalling, and
// in-flight keys stay masked in pendingIdxRetired until DeleteKeys finishes.
func TestIdxDeleteOffGate_DoesNotBlockColdGateOrClaimRefill(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	blk := &blockingDeleteColdIndex{
		ColdIndex: NewMemColdIndex(),
	}

	sh, tbl, clk, _, _, _ := openHookColdEnv(t, 9701, nil, func(o *ShardOptions) {
		o.ColdIndex = blk
		o.MaxKHot = 2
		o.MinKHot = 1
	})
	_ = sh

	// Enqueue 6 items onto one pointer so items spill to cold storage.
	ptr := makePtr(9, 1, 1)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := range 6 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("refill-item-%d", i)),
			AtMS:    clk.NowMS() + int64(i),
			Payload: []byte("payload-data"),
		})
		require.NoError(t, err)
	}
	// Spill excess hot items to cold.
	tbl.SetPersistedCommitLSN(tbl.AppliedLSN())
	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.Positive(t, tbl.Stats().ColdItemCount, "expected items spilled to cold for refill test")

	// Queue retired index keys and commit a checkpoint (without running deletes yet)
	// so MaintainCold will invoke DeleteKeys on them.
	retiredKeys := drainDeleteKeys(100, 64, 1)
	tbl.coldGateMu.Lock()
	tbl.queuePendingIdxDeletesLocked(retiredKeys)
	retireEp := tbl.pendingIdxDeletes[len(tbl.pendingIdxDeletes)-1].upToEpoch
	tbl.coldGateMu.Unlock()

	// Checkpoint with canceled context so pending keys stay queued at committed epoch.
	cctx, cancel := context.WithCancel(ctx)
	tbl.coldGateMu.Lock()
	cut, cutErr := tbl.checkpointCutUpToUnderColdGateLocked(ctx, tbl.AppliedLSN(), nil)
	tbl.coldGateMu.Unlock()
	require.NoError(t, cutErr)
	require.NotNil(t, cut)
	_, wrote, err = tbl.writeAndCommitCheckpoint(ctx, cut)
	require.NoError(t, err)
	require.True(t, wrote)
	cancel()
	_ = cctx
	require.GreaterOrEqual(t, tbl.committedSpillEpoch.Load(), retireEp)

	// Arm blocking DeleteKeys and launch MaintainCold in background.
	var releaseOnce sync.Once
	releaseDel := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseDel()
	blk.mu.Lock()
	blk.entered = entered
	blk.release = release
	blk.mu.Unlock()

	maintDone := make(chan error, 1)
	go func() {
		_, mErr := tbl.MaintainCold(ctx, clk.NowMS(), tbl.CheckpointLSN(), 0)
		maintDone <- mErr
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for MaintainCold to enter DeleteKeys")
	}

	// 1. coldGateMu MUST be unlocked while DeleteKeys is blocked!
	require.True(t, tbl.coldGateMu.TryLock(), "coldGateMu must NOT be held during ColdIndex.DeleteKeys")
	tbl.coldGateMu.Unlock()

	// 2. In-flight keys MUST remain masked in pendingIdxRetired and counted in gauges.
	require.True(t, tbl.hasPendingIdxDeletes.Load(), "hasPendingIdxDeletes must remain true while delete is in-flight")
	require.True(t, tbl.isColdIdxEntryRetired(retiredKeys[0].ItemIDHash, retireEp, 1),
		"in-flight delete key must remain masked in pendingIdxRetired")
	require.Equal(t, int64(len(retiredKeys)), tbl.ColdGateStats().PendingIndexDeleteKeys)

	// 3. A real ClaimBatch that triggers a cold refill (acquiring coldGateMu)
	//    MUST complete immediately without blocking on DeleteKeys!
	clk.Advance(time.Second)
	claimDone := make(chan error, 1)
	go func() {
		// Drain hot + cold items via ClaimBatch; requires coldGateMu for refill.
		claimed := 0
		for range 4 {
			resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
			})
			if cErr != nil {
				claimDone <- cErr
				return
			}
			claimed += len(resp.Items)
			if claimed >= 4 {
				break
			}
		}
		if claimed < 4 {
			claimDone <- fmt.Errorf("expected at least 4 claimed items including cold refill, got %d", claimed)
			return
		}
		claimDone <- nil
	}()

	select {
	case cErr := <-claimDone:
		require.NoError(t, cErr)
	case <-time.After(5 * time.Second):
		releaseDel()
		t.Fatal("ClaimBatch cold refill deadlocked/blocked behind in-flight DeleteKeys")
	}

	// Release DeleteKeys and verify clean completion.
	releaseDel()
	select {
	case mErr := <-maintDone:
		require.NoError(t, mErr)
	case <-time.After(5 * time.Second):
		t.Fatal("MaintainCold did not finish after releasing DeleteKeys")
	}

	// Keys from the refill itself are uncommitted; the 64 committed keys were deleted.
	require.GreaterOrEqual(t, tbl.ColdGateStats().IndexKeysDeleted, uint64(len(retiredKeys)))
	require.False(t, tbl.isColdIdxEntryRetired(retiredKeys[0].ItemIDHash, retireEp, 1),
		"completed delete key mask must be released")
}

// TestIdxDeleteOffGate_RestoreAndCloseQuiesceInFlightDelete verifies that both
// RestoreFromCheckpoint and Close wait for any in-flight off-gate DeleteKeys
// call to finish before wiping state or tearing down, leaving zero leaked masks
// or in-flight counters.
func TestIdxDeleteOffGate_RestoreAndCloseQuiesceInFlightDelete(t *testing.T) {
	for _, op := range []string{"RestoreFromCheckpoint", "Close"} {
		t.Run(op, func(t *testing.T) {
			ctx := context.Background()
			entered := make(chan struct{})
			release := make(chan struct{})
			blk := &blockingDeleteColdIndex{
				ColdIndex: NewMemColdIndex(),
			}

			_, tbl, clk, _, _, _ := openHookColdEnv(t, 9702, nil, func(o *ShardOptions) {
				o.ColdIndex = blk
			})

			// Enqueue 1 item and write a checkpoint we can restore to.
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makePtr(7, 1, 1),
				GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
				ItemID:  []byte("seed-item"),
				AtMS:    clk.NowMS(),
				Payload: []byte("p"),
			})
			require.NoError(t, err)
			tbl.SetPersistedCommitLSN(tbl.AppliedLSN())

			// Queue retired keys covered by the checkpoint.
			tbl.coldGateMu.Lock()
			tbl.queuePendingIdxDeletesLocked(drainDeleteKeys(200, 32, 1))
			tbl.coldGateMu.Unlock()

			tbl.coldGateMu.Lock()
			cut, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, tbl.AppliedLSN(), nil)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.NotNil(t, cut)
			ckpt, wrote, err := tbl.writeAndCommitCheckpoint(ctx, cut)
			require.NoError(t, err)
			require.True(t, wrote)

			// Arm blocking DeleteKeys and start draining off-gate.
			var releaseOnce sync.Once
			releaseDel := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseDel()
			blk.mu.Lock()
			blk.entered = entered
			blk.release = release
			blk.mu.Unlock()

			drainDone := make(chan bool, 1)
			go func() {
				drainDone <- tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second)
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for drainPendingIdxDeletes to enter DeleteKeys")
			}

			opDone := make(chan error, 1)
			go func() {
				if op == "RestoreFromCheckpoint" {
					opDone <- tbl.RestoreFromCheckpoint(ckpt)
				} else {
					opDone <- tbl.Close()
				}
			}()

			// Lifecycle op MUST wait until the in-flight DeleteKeys returns.
			select {
			case err := <-opDone:
				releaseDel()
				t.Fatalf("%s returned early (err=%v) while DeleteKeys was still in-flight", op, err)
			case <-time.After(50 * time.Millisecond):
			}

			// Release DeleteKeys; both drain and lifecycle op must complete cleanly.
			releaseDel()
			select {
			case err := <-opDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatalf("%s stalled after DeleteKeys completed", op)
			}
			select {
			case <-drainDone:
			case <-time.After(5 * time.Second):
				t.Fatal("drainPendingIdxDeletes did not return")
			}

			tbl.coldGateMu.Lock()
			require.Zero(t, tbl.idxDeleteInFlight)
			require.Zero(t, tbl.idxDeleteFailedInFlight)
			require.Zero(t, tbl.idxDeleteDraining)
			require.Empty(t, tbl.idxDeleteInFlightEpochs)
			require.Empty(t, tbl.pendingIdxDeletes)
			tbl.coldGateMu.Unlock()

			tbl.pendingIdxRetiredMu.RLock()
			require.Empty(t, tbl.pendingIdxRetired)
			tbl.pendingIdxRetiredMu.RUnlock()

			st := tbl.ColdGateStats()
			require.Zero(t, st.PendingIndexDeleteKeys)
			require.Zero(t, st.PendingIndexDeleteBytes)
			require.Zero(t, st.OldestPendingIndexDeleteEpoch)
			require.False(t, tbl.hasPendingIdxDeletes.Load())
		})
	}
}

// TestIdxDeleteOffGate_ConcurrentDrainersPreserveFailedErrAndMasks verifies
// that when two goroutines drain pendingIdxDeletes concurrently (one retrying
// a failing batch and another completing a healthy batch), neither prematurely
// clears lastIdxDeleteErr or pendingIdxRetired while the other is in flight.
func TestIdxDeleteOffGate_ConcurrentDrainersPreserveFailedErrAndMasks(t *testing.T) {
	ctx := context.Background()
	errInjected := errors.New("injected off-gate delete error")
	badKey := drainItemKey(500)
	entered := make(chan struct{})
	release := make(chan struct{})

	blk := &blockingDeleteColdIndex{
		ColdIndex: NewMemColdIndex(),
		failOnMatch: func(keys []ColdIndexDeleteKey) error {
			for _, k := range keys {
				if k.ItemIDHash == badKey {
					return errInjected
				}
			}
			return nil
		},
	}

	_, tbl, clk, _, _, _ := openHookColdEnv(t, 9703, nil, func(o *ShardOptions) {
		o.ColdIndex = blk
	})

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: makePtr(7, 2, 2),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 2),
		ItemID:  []byte("seed"),
		AtMS:    clk.NowMS(),
		Payload: []byte("p"),
	})
	require.NoError(t, err)
	tbl.SetPersistedCommitLSN(tbl.AppliedLSN())

	// First fail the bad batch so it sits in failedIdxDeletes with lastIdxDeleteErr set.
	tbl.coldGateMu.Lock()
	tbl.queuePendingIdxDeletesLocked([]ColdIndexDeleteKey{{ItemIDHash: badKey, MaxMutLSN: 1}})
	badEp := tbl.pendingIdxDeletes[len(tbl.pendingIdxDeletes)-1].upToEpoch
	tbl.coldGateMu.Unlock()

	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.AppliedLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.ErrorIs(t, tbl.LastColdIdxError(), errInjected)

	// Queue a healthy batch and commit a checkpoint covering it (without draining).
	goodKeys := drainDeleteKeys(600, 16, 1)
	tbl.coldGateMu.Lock()
	tbl.queuePendingIdxDeletesLocked(goodKeys)
	tbl.coldGateMu.Unlock()

	tbl.coldGateMu.Lock()
	cut, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, tbl.AppliedLSN(), nil)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	_, wrote, err = tbl.writeAndCommitCheckpoint(ctx, cut)
	require.NoError(t, err)
	require.True(t, wrote)

	// Block only the retry of badKey; allow goodKeys to run concurrently.
	var releaseOnce sync.Once
	releaseDel := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseDel()
	blk.mu.Lock()
	blk.entered = entered
	blk.release = release
	blk.blockOnMatch = func(keys []ColdIndexDeleteKey) bool {
		for _, k := range keys {
			if k.ItemIDHash == badKey {
				return true
			}
		}
		return false
	}
	blk.mu.Unlock()

	drainer1Done := make(chan bool, 1)
	go func() {
		drainer1Done <- tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("drainer 1 did not enter failing batch retry")
	}

	// While drainer 1 is mid-retry of badKey, drainer 2 drains goodKeys to completion.
	ok2 := tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second)
	require.True(t, ok2)

	// Even though pendingIdxDeletes is currently empty, badKey is still in-flight:
	// lastIdxDeleteErr, hasPendingIdxDeletes, and badKey's retirement mask MUST stay intact!
	require.ErrorIs(t, tbl.LastColdIdxError(), errInjected, "lastIdxDeleteErr must not clear while failed retry is in flight")
	require.True(t, tbl.hasPendingIdxDeletes.Load(), "hasPendingIdxDeletes must stay true while delete is in flight")
	require.True(t, tbl.isColdIdxEntryRetired(badKey, badEp, 1),
		"in-flight badKey mask must not be wiped by concurrent drainer")

	releaseDel()
	select {
	case ok1 := <-drainer1Done:
		require.False(t, ok1)
	case <-time.After(5 * time.Second):
		t.Fatal("drainer 1 did not finish")
	}

	require.ErrorIs(t, tbl.LastColdIdxError(), errInjected)
	require.Equal(t, int64(1), tbl.ColdGateStats().PendingIndexDeleteKeys)
	require.True(t, tbl.isColdIdxEntryRetired(badKey, badEp, 1))

	// Clear injected error and verify full recovery.
	blk.mu.Lock()
	blk.failOnMatch = nil
	blk.blockOnMatch = nil
	blk.entered = nil
	blk.release = nil
	blk.mu.Unlock()

	require.True(t, tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second))
	require.NoError(t, tbl.LastColdIdxError())
	require.Zero(t, tbl.ColdGateStats().PendingIndexDeleteKeys)
	require.False(t, tbl.hasPendingIdxDeletes.Load())
	var _ coldqueue.VShardID // keep import clean if needed
}

type panicDeleteColdIndex struct {
	ColdIndex
	panicNext atomic.Bool
	failOnce  atomic.Bool
}

func (p *panicDeleteColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	if p.panicNext.CompareAndSwap(true, false) {
		panic("injected DeleteKeys panic")
	}
	if p.failOnce.CompareAndSwap(true, false) {
		return errors.New("injected pre-panic delete error")
	}
	return p.ColdIndex.DeleteKeys(maxSpillEpoch, keys)
}

// TestIdxDeleteOffGate_PanicInDeleteKeysDoesNotLeakInFlightOrDeadlockClose
// verifies that if ColdIndex.DeleteKeys panics off coldGateMu (for either a
// queued batch or a failed-batch retry), in-flight counters/epochs are
// restored, the batch is re-parked, and Table.Close completes immediately.
func TestIdxDeleteOffGate_PanicInDeleteKeysDoesNotLeakInFlightOrDeadlockClose(t *testing.T) {
	for _, fromFailed := range []bool{false, true} {
		t.Run(fmt.Sprintf("from_failed=%v", fromFailed), func(t *testing.T) {
			ctx := context.Background()
			pidx := &panicDeleteColdIndex{ColdIndex: NewMemColdIndex()}

			_, tbl, clk, _, _, _ := openHookColdEnv(t, 9704, nil, func(o *ShardOptions) {
				o.ColdIndex = pidx
			})

			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makePtr(7, 3, 3),
				GroupID: makeGroupIDWithTS(clk.NowMS(), 3),
				ItemID:  []byte("panic-seed"),
				AtMS:    clk.NowMS(),
				Payload: []byte("p"),
			})
			require.NoError(t, err)
			tbl.SetPersistedCommitLSN(tbl.AppliedLSN())

			keys := drainDeleteKeys(700, 16, 1)
			tbl.coldGateMu.Lock()
			tbl.queuePendingIdxDeletesLocked(keys)
			retireEp := tbl.pendingIdxDeletes[len(tbl.pendingIdxDeletes)-1].upToEpoch
			tbl.coldGateMu.Unlock()

			tbl.coldGateMu.Lock()
			cut, err := tbl.checkpointCutUpToUnderColdGateLocked(ctx, tbl.AppliedLSN(), nil)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			_, wrote, err := tbl.writeAndCommitCheckpoint(ctx, cut)
			require.NoError(t, err)
			require.True(t, wrote)

			if fromFailed {
				pidx.failOnce.Store(true)
				require.False(t, tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second))
				tbl.coldGateMu.Lock()
				require.Equal(t, 1, tbl.failedIdxDeletes)
				tbl.coldGateMu.Unlock()
			}

			pidx.panicNext.Store(true)
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				tbl.drainPendingIdxDeletes(ctx, time.Second, 5*time.Second)
			}()
			require.Equal(t, "injected DeleteKeys panic", recovered)

			// In-flight counters must be cleanly zeroed and the batch re-parked.
			tbl.coldGateMu.Lock()
			require.Zero(t, tbl.idxDeleteInFlight)
			require.Zero(t, tbl.idxDeleteFailedInFlight)
			require.Empty(t, tbl.idxDeleteInFlightEpochs)
			require.Len(t, tbl.pendingIdxDeletes, 1)
			if fromFailed {
				require.Equal(t, 1, tbl.failedIdxDeletes)
			} else {
				require.Zero(t, tbl.failedIdxDeletes)
			}
			tbl.coldGateMu.Unlock()

			require.True(t, tbl.hasPendingIdxDeletes.Load())
			require.Equal(t, int64(len(keys)), tbl.ColdGateStats().PendingIndexDeleteKeys)
			require.Equal(t, retireEp, tbl.ColdGateStats().OldestPendingIndexDeleteEpoch)
			require.True(t, tbl.isColdIdxEntryRetired(keys[0].ItemIDHash, retireEp, 1))

			// Table.Close must NOT deadlock waiting for idxDeleteInFlight.
			closeDone := make(chan error, 1)
			go func() { closeDone <- tbl.Close() }()
			select {
			case err := <-closeDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("Table.Close deadlocked after panicking DeleteKeys")
			}
		})
	}
}
