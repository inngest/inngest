package engine

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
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

type batchCountingColdIndex struct {
	ColdIndex
	getItemCalls       atomic.Int64
	getItemsBatchCalls atomic.Int64
	getItemsBatchKeys  atomic.Int64
	maxBatchSize       atomic.Int64
	onGetItemsBatch    func(keys []queue.ItemKey)
}

func (w *batchCountingColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	w.getItemCalls.Add(1)
	return w.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

func (w *batchCountingColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	w.getItemsBatchCalls.Add(1)
	n := int64(len(itemKeys))
	w.getItemsBatchKeys.Add(n)
	for {
		cur := w.maxBatchSize.Load()
		if n <= cur || w.maxBatchSize.CompareAndSwap(cur, n) {
			break
		}
	}
	if w.onGetItemsBatch != nil {
		w.onGetItemsBatch(itemKeys)
	}
	return w.ColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, aborted)
}

func (w *batchCountingColdIndex) resetCounts() {
	w.getItemCalls.Store(0)
	w.getItemsBatchCalls.Store(0)
	w.getItemsBatchKeys.Store(0)
	w.maxBatchSize.Store(0)
}

func TestColdBatch_GetItemsBatchParity(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, backend := range coldIndexBackends(sharedCache) {
		t.Run(backend.name, func(t *testing.T) {
			idx := backend.open(t)
			ctx := context.Background()

			// Populate 220 distinct items spanning multiple epochs, tombstones
			// (both full deleteAll and partial MaxMutLSN), re-spills after
			// partial deletes, and aborted epochs.
			const totalKeys = 220
			allKeys := make([]queue.ItemKey, totalKeys)
			var (
				ep1Entries  []ColdIndexEntry
				ep2Entries  []ColdIndexEntry
				ep3Deletes  []ColdIndexDeleteKey
				ep4Entries  []ColdIndexEntry // will be aborted in some views
				ep5Entries  []ColdIndexEntry
				ep6Deletes  []ColdIndexDeleteKey
			)

			for i := range totalKeys {
				id := fmt.Sprintf("cold-batch-item-%04d", i)
				k := queue.HashItemID([]byte(id))
				allKeys[i] = k

				switch i % 7 {
				case 0:
					// Present at epoch 1 only.
					ep1Entries = append(ep1Entries, makeTestColdEntry(id, uint64(i+1), uint64(i%11+1), int64(1000+i), uint64(i+1), uint64(i+1), uint32(i), 1, uint16(i%16), coldqueue.BlockTypeFIFODedicated, true, false))
				case 1:
					// Present at epoch 1, updated at epoch 2 with higher MutLSN.
					ep1Entries = append(ep1Entries, makeTestColdEntry(id, uint64(i+1), uint64(i%11+1), int64(1000+i), uint64(i+1), uint64(i+1), uint32(i), 1, uint16(i%16), coldqueue.BlockTypeFIFODedicated, true, false))
					ep2Entries = append(ep2Entries, makeTestColdEntry(id, uint64(i+1000), uint64(i%11+2), int64(2000+i), uint64(i+1), uint64(i+500), uint32(i+1), 2, uint16((i+1)%16), coldqueue.BlockTypeWheelBucket, true, true))
				case 2:
					// Present at epoch 1, full delete marker (MaxMutLSN=0) at epoch 3.
					e1 := makeTestColdEntry(id, uint64(i+1), uint64(i%11+1), int64(1000+i), uint64(i+1), uint64(i+1), uint32(i), 1, 0, coldqueue.BlockTypeFIFODedicated, true, false)
					ep1Entries = append(ep1Entries, e1)
					ep3Deletes = append(ep3Deletes, ColdIndexDeleteKey{ItemIDHash: e1.ItemIDHash, GroupID: e1.GroupID, MaxMutLSN: 0})
				case 3:
					// Present at epoch 1 (MutLSN=10), partial delete (MaxMutLSN=10) at epoch 3,
					// and newer version (MutLSN=20) at epoch 2 -> MutLSN=20 must survive!
					ep1Entries = append(ep1Entries, makeTestColdEntry(id, uint64(i+1), 1, int64(1000+i), 10, 10, uint32(i), 1, 0, coldqueue.BlockTypeFIFODedicated, true, false))
					ep2Entries = append(ep2Entries, makeTestColdEntry(id, uint64(i+1), 2, int64(2000+i), 10, 20, uint32(i), 2, 1, coldqueue.BlockTypeFIFODedicated, true, false))
					ep3Deletes = append(ep3Deletes, ColdIndexDeleteKey{ItemIDHash: k, GroupID: makeTestGroupID(uint64(i + 1)), MaxMutLSN: 10})
				case 4:
					// Written in epoch 4 (aborted in views with [4,4]), plus older version in epoch 1.
					ep1Entries = append(ep1Entries, makeTestColdEntry(id, uint64(i+1), 1, int64(1000+i), uint64(i+1), uint64(i+1), uint32(i), 1, 0, coldqueue.BlockTypeFIFODedicated, true, false))
					ep4Entries = append(ep4Entries, makeTestColdEntry(id, uint64(i+4000), 4, int64(4000+i), uint64(i+1), uint64(i+400), uint32(i), 4, 2, coldqueue.BlockTypeFIFODedicated, true, false))
				case 5:
					// Written ONLY in epoch 4, then re-spilled in epoch 5, partially deleted in epoch 6.
					ep4Entries = append(ep4Entries, makeTestColdEntry(id, uint64(i+4000), 4, int64(4000+i), 5, 5, uint32(i), 4, 0, coldqueue.BlockTypeFIFODedicated, true, false))
					ep5Entries = append(ep5Entries, makeTestColdEntry(id, uint64(i+5000), 5, int64(5000+i), 5, 15, uint32(i), 5, 0, coldqueue.BlockTypeFIFODedicated, true, false))
					ep6Deletes = append(ep6Deletes, ColdIndexDeleteKey{ItemIDHash: k, GroupID: makeTestGroupID(uint64(i + 5000)), MaxMutLSN: 15})
				case 6:
					// Never written (missing).
				}
			}

			require.NoError(t, idx.PutBatch(1, ep1Entries))
			require.NoError(t, idx.PutBatch(2, ep2Entries))
			require.NoError(t, idx.MarkDeleted(3, ep3Deletes))
			require.NoError(t, idx.PutBatch(4, ep4Entries))
			require.NoError(t, idx.PutBatch(5, ep5Entries))
			require.NoError(t, idx.MarkDeleted(6, ep6Deletes))
			require.NoError(t, idx.Flush(ctx))

			views := []struct {
				name     string
				maxValid uint64
				aborted  []EpochRange
			}{
				{name: "epoch0", maxValid: 0, aborted: nil},
				{name: "epoch2", maxValid: 2, aborted: nil},
				{name: "epoch4_no_abort", maxValid: 4, aborted: nil},
				{name: "epoch6_abort4", maxValid: 6, aborted: []EpochRange{{From: 4, To: 4}}},
				{name: "epoch6_abort3_5", maxValid: 6, aborted: []EpochRange{{From: 3, To: 3}, {From: 5, To: 5}}},
			}

			// Test batch sizes covering empty (0), single fast-path (1),
			// inline sorted single-iter (<32: 10), and parallel chunks (>=32: 64, 200),
			// including duplicate keys in the input slice.
			sizes := []int{0, 1, 10, 64, 200}

			for _, vw := range views {
				for _, sz := range sizes {
					t.Run(fmt.Sprintf("%s/n=%d", vw.name, sz), func(t *testing.T) {
						keys := make([]queue.ItemKey, sz)
						for i := range sz {
							if i > 0 && i%9 == 0 {
								// Deliberate duplicate input keys to verify dedup/cloning.
								keys[i] = allKeys[(i*13)%totalKeys]
							} else {
								keys[i] = allKeys[(i*37+5)%totalKeys]
							}
						}

						got, err := idx.GetItemsBatch(keys, vw.maxValid, vw.aborted)
						require.NoError(t, err)
						require.Len(t, got, sz)

						for i, k := range keys {
							wantEnt, wantOK, err := idx.GetItem(k, vw.maxValid, vw.aborted)
							require.NoError(t, err)
							require.Equal(t, wantOK, got[i].Found, "key idx=%d found mismatch", i)
							if wantOK {
								require.Equal(t, wantEnt, got[i].Entry, "key idx=%d entry mismatch", i)
							}
						}

						// Verify duplicate entries do not alias ItemID byte slices.
						if sz >= 18 && vw.maxValid > 0 {
							for i := range got {
								if got[i].Found && len(got[i].Entry.ItemID) > 0 {
									orig := bytes.Clone(got[i].Entry.ItemID)
									got[i].Entry.ItemID[0] ^= 0xff
									// Re-verify all other positions with the same key were untouched.
									for j := i + 1; j < len(got); j++ {
										if keys[j] == keys[i] && got[j].Found {
											require.Equal(t, orig, got[j].Entry.ItemID, "duplicate ItemID slice aliased")
										}
									}
									got[i].Entry.ItemID[0] ^= 0xff
								}
							}
						}
					})
				}
			}

			// Verify draining error (Pebble) and closed error (all backends).
			if pIdx, ok := idx.(*PebbleColdIndex); ok {
				resume := pIdx.PauseReadsForDrain()
				_, err := pIdx.GetItemsBatch(allKeys[:40], 6, nil)
				require.ErrorIs(t, err, ErrColdIndexDraining)
				_, err = pIdx.GetItemsBatch(allKeys[:1], 6, nil)
				require.ErrorIs(t, err, ErrColdIndexDraining)
				resume()
			}
			require.NoError(t, idx.Close())
			_, err := idx.GetItemsBatch(allKeys[:40], 6, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			_, err = idx.GetItemsBatch(allKeys[:1], 6, nil)
			require.ErrorIs(t, err, ErrColdIndexClosed)
			gotEmpty, err := idx.GetItemsBatch(nil, 6, nil)
			require.NoError(t, err)
			require.Nil(t, gotEmpty)
		})
	}
}

type blockingFinishLog struct {
	*LocalLog
	mu      sync.Mutex
	barrier chan struct{}
}

func (b *blockingFinishLog) setBarrier() chan struct{} {
	ch := make(chan struct{})
	b.mu.Lock()
	b.barrier = ch
	b.mu.Unlock()
	return ch
}

func (b *blockingFinishLog) releaseBarrier(ch chan struct{}) {
	b.mu.Lock()
	if b.barrier == ch {
		b.barrier = nil
	}
	b.mu.Unlock()
	close(ch)
}

func (b *blockingFinishLog) Finish(ctx context.Context, s Staged) error {
	b.mu.Lock()
	ch := b.barrier
	b.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.LocalLog.Finish(ctx, s)
}

func TestColdBatch_DrainCommittedCoalescesAndHandlesColdDupsAndSpillFallback(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(4242))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       256 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	countedIdx := &batchCountingColdIndex{ColdIndex: pebbleIdx}

	baseLog := NewLocalLog()
	baseLog.AutoCommit = true
	baseLog.AutoPersist = true
	log := &blockingFinishLog{LocalLog: baseLog}
	tbl, err := NewTable(TableOptions{
		VShard:    7,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: countedIdx,
		MaxKHot:   4,
		MinKHot:   1,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	baseLog.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 100, 1)
	coldGID := makeGroupIDWithTS(now, 1001)

	// Seed 10 items and spill most of them into ColdIndex so coldItemCount > 0.
	const seedCount = 10
	for i := range seedCount {
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: coldGID,
			ItemID:  []byte(fmt.Sprintf("cold-seed-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("seed-payload"),
		})
		require.NoError(t, enqErr)
	}
	require.NoError(t, tbl.spillPointerUpTo(ptr, 2, tbl.Stats().AppliedLSN))
	require.Greater(t, tbl.Stats().ColdItemCount, int64(0))
	require.NoError(t, pebbleIdx.Flush(ctx))

	// Find one item that is definitely in ColdIndex (not in hot window) for
	// duplicate rejection testing.
	var coldDupID string
	for i := seedCount - 1; i >= 0; i-- {
		cand := fmt.Sprintf("cold-seed-%02d", i)
		gi, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte(cand)))
		require.NoError(t, gErr)
		if gi.Location == queue.ItemLocCold {
			coldDupID = cand
			break
		}
	}
	require.NotEmpty(t, coldDupID, "expected at least one spilled cold item")

	// Block Finish (simulating a WAL group-commit flush) so 64 concurrent
	// Enqueue records stage into the overlay and commit together in one
	// drainCommittedWithModeLocked sweep.
	barrier := log.setBarrier()
	countedIdx.resetCounts()
	coldDupHash := queue.HashItemID([]byte(coldDupID))

	const burstN = 64
	burstGID := makeGroupIDWithTS(now, 2002)
	type enqResult struct {
		resp queue.EnqueueResp
		err  error
	}
	results := make([]enqResult, burstN)

	// Record 0: duplicate of an existing cold item -> stages to overlay and must
	// fail during coalesced apply with ErrDuplicateItem + coldGID.
	// Remaining 63 records: fresh unique items.
	var wg sync.WaitGroup
	wg.Add(burstN)
	for i := range burstN {
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("burst-item-%03d", idx)
			if idx == 0 {
				id = coldDupID
			}
			resp, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: burstGID,
				ItemID:  []byte(id),
				AtMS:    now + int64(1000+idx),
				Payload: []byte("burst-payload"),
			})
			results[idx] = enqResult{resp: resp, err: enqErr}
		}(i)
	}

	// Wait until all 64 records are staged in the overlay, then commit & apply in one shot.
	require.Eventually(t, func() bool {
		return log.LastLSN() >= tbl.Stats().AppliedLSN+burstN
	}, 5*time.Second, time.Millisecond)

	targetLSN := log.LastLSN()
	// Commit the entire 64-record WAL batch at once, then release Finish so
	// waitOverlayOutcome drives one coalesced drainCommittedWithModeLocked.
	tbl.SetPersistedCommitLSN(targetLSN)
	tbl.AdvanceCommit(targetLSN)
	log.releaseBarrier(barrier)
	wg.Wait()

	// Verify coalescing happened: far fewer GetItemsBatch calls than burstN records,
	// 0 single-item GetItem calls from apply, and multi-key batch size observed.
	batchCalls := countedIdx.getItemsBatchCalls.Load()
	singleCalls := countedIdx.getItemCalls.Load()
	maxBatch := countedIdx.maxBatchSize.Load()
	t.Logf("coalesced burst=%d: GetItemsBatch calls=%d maxBatchSize=%d GetItem calls=%d",
		burstN, batchCalls, maxBatch, singleCalls)
	require.Equal(t, int64(0), singleCalls, "apply must use GetItemsBatch, not GetItem")
	require.GreaterOrEqual(t, batchCalls, int64(1))
	require.LessOrEqual(t, batchCalls, int64(4), "expected 64 records to coalesce into <=4 batch calls")
	require.GreaterOrEqual(t, maxBatch, int64(32), "expected large coalesced GetItemsBatch")

	// Verify cold duplicate rejection with exact ExistingGroupID.
	require.ErrorIs(t, results[0].err, queue.ErrDuplicateItem)
	require.Equal(t, coldGID, results[0].resp.ExistingGroupID)
	afterItem, afterErr := tbl.GetItem(ctx, coldDupHash)
	require.NoError(t, afterErr)
	require.Equal(t, coldGID, afterItem.GroupID)
	require.Equal(t, []byte("seed-payload"), afterItem.Payload)

	// All other 63 fresh items must have succeeded.
	for i := 1; i < burstN; i++ {
		require.NoError(t, results[i].err, "burst item %d failed", i)
	}

	// Now test concurrent spill fallback: inject a spill (bumping coldSpillSeq)
	// right inside the first GetItemsBatch call of a coalesced burst and verify
	// clean fallback with zero errors and zero lost items.
	countedIdx.resetCounts()
	var triggeredSpill atomic.Bool
	countedIdx.onGetItemsBatch = func(keys []queue.ItemKey) {
		if len(keys) >= 2 && triggeredSpill.CompareAndSwap(false, true) {
			require.NoError(t, tbl.spillPointerUpTo(ptr, 4, tbl.Stats().AppliedLSN))
		}
	}
	defer func() { countedIdx.onGetItemsBatch = nil }()

	const fallbackN = 16
	fbBarrier := log.setBarrier()
	fbResults := make([]error, fallbackN)
	wg.Add(fallbackN)
	for i := range fallbackN {
		go func(idx int) {
			defer wg.Done()
			_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: burstGID,
				ItemID:  []byte(fmt.Sprintf("fallback-item-%03d", idx)),
				AtMS:    now + int64(5000+idx),
				Payload: []byte("fb-payload"),
			})
			fbResults[idx] = enqErr
		}(i)
	}

	prevApplied := tbl.Stats().AppliedLSN
	require.Eventually(t, func() bool {
		return log.LastLSN() >= prevApplied+fallbackN
	}, 5*time.Second, time.Millisecond)

	targetLSN = log.LastLSN()
	tbl.SetPersistedCommitLSN(targetLSN)
	tbl.AdvanceCommit(targetLSN)
	log.releaseBarrier(fbBarrier)
	wg.Wait()

	require.True(t, triggeredSpill.Load(), "expected concurrent spill hook to fire during coalesced GetItemsBatch")
	for i := range fallbackN {
		require.NoError(t, fbResults[i], "fallback item %d failed", i)
		_, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte(fmt.Sprintf("fallback-item-%03d", i))))
		require.NoError(t, gErr, "fallback item %d missing after apply", i)
	}
}

func TestColdBatch_AckThenReEnqueueColdOriginInSameCoalescedBatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(5151))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                false,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       128 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 1 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	countedIdx := &batchCountingColdIndex{ColdIndex: pebbleIdx}
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:    8,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: countedIdx,
		MaxKHot:   4,
		MinKHot:   1,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeTestPointerKey(1, 2, 3, 4, 1, 200, 1)
	gid := makeGroupIDWithTS(now, 3001)

	for i := range 6 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("ack-reenq-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("pl"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(ptr, 1, tbl.Stats().AppliedLSN))
	require.Greater(t, tbl.Stats().ColdItemCount, int64(0))

	// Find a cold item and claim it directly from cold via replicated OpClaim so
	// its ColdIndex record is still present while leased in-progress.
	var targetID string
	var targetHash queue.ItemKey
	var targetItem queue.StoredItem
	for i := 5; i >= 0; i-- {
		cand := fmt.Sprintf("ack-reenq-%02d", i)
		h := queue.HashItemID([]byte(cand))
		gi, gErr := tbl.GetItem(ctx, h)
		require.NoError(t, gErr)
		if gi.Location == queue.ItemLocCold {
			targetID = cand
			targetHash = h
			targetItem = gi
			break
		}
	}
	require.NotEmpty(t, targetID)

	clk.Advance(time.Second)
	claimNow := clk.NowMS()
	leaseTok := tbl.leaseTokenPrefix | 777
	claimPayload := AppendMutations(nil, []Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     targetHash,
		GroupID:        gid,
		AtMS:           targetItem.AtMS,
		EnqueueLSN:     targetItem.EnqueueLSN,
		ExpectedMutLSN: targetItem.EnqueueLSN,
		NowMS:          claimNow,
		LeaseToken:     leaseTok,
		LeaseExpiresAt: claimNow + 30_000,
		OwnerID:        [16]byte{1},
		ItemID:         []byte(targetID),
		Payload:        []byte("pl"),
	}})
	claimLSN := tbl.Stats().AppliedLSN + 1
	require.NoError(t, tbl.AddReplicated(claimLSN, claimPayload))
	tbl.committed.Store(claimLSN)
	tbl.SetPersistedCommitLSN(claimLSN)
	require.NoError(t, tbl.Apply(claimLSN))

	// Stage 3 records into one overlay batch:
	//  LSN+1: OpAckLease(targetHash) -> tombstones the cold-origin item
	//  LSN+2: OpEnqueue(targetID)    -> must succeed (not ErrDuplicateItem!)
	//  LSN+3: OpEnqueue("fresh-1")   -> ensures recordsWithNeeds >= 2 so batch coalesces!
	countedIdx.resetCounts()
	ackLSN := claimLSN + 1
	reEnqLSN := claimLSN + 2
	freshLSN := claimLSN + 3

	ackBytes := AppendMutations(nil, []Mutation{{
		Op:         OpAckLease,
		Pointer:    ptr,
		ItemIDHash: targetHash,
		LeaseToken: leaseTok,
		NowMS:      claimNow + 10,
	}})
	reEnqBytes := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemID:     []byte(targetID),
		ItemIDHash: targetHash,
		AtMS:       claimNow + 5000,
		NowMS:      claimNow + 10,
		Payload:    []byte("pl-v2"),
	}})
	freshBytes := AppendMutations(nil, []Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemID:     []byte("fresh-1"),
		ItemIDHash: queue.HashItemID([]byte("fresh-1")),
		AtMS:       claimNow + 5001,
		NowMS:      claimNow + 10,
		Payload:    []byte("pl-fresh"),
	}})

	require.NoError(t, tbl.AddReplicated(ackLSN, ackBytes))
	require.NoError(t, tbl.AddReplicated(reEnqLSN, reEnqBytes))
	require.NoError(t, tbl.AddReplicated(freshLSN, freshBytes))
	tbl.committed.Store(freshLSN)
	tbl.SetPersistedCommitLSN(freshLSN)
	require.NoError(t, tbl.Apply(freshLSN))

	require.Equal(t, int64(1), countedIdx.getItemsBatchCalls.Load(), "expected all 3 records to coalesce into 1 GetItemsBatch")
	got, err := tbl.GetItem(ctx, targetHash)
	require.NoError(t, err)
	require.Equal(t, []byte("pl-v2"), got.Payload, "re-enqueued item after ack in same coalesced batch must have new payload")
}

// TestColdBatch_ProvisionalClaimThenConfirmExtendHydratesEvictedFOERun guards
// against P0 split-brain runTracker corruption when [OpClaim(X, Provisional:true)]
// and [OpExtendLease(X, Confirm:true)] arrive in the same committed overlay
// batch alongside cold-needing enqueues while run G is evicted to Pebble ('t').
func TestColdBatch_ProvisionalClaimThenConfirmExtendHydratesEvictedFOERun(t *testing.T) {
	ctx := context.Background()

	primary, llP, clk, _, _ := newColdRunTestTable(t, coldRunBackendPebbleDisk, nil)
	follower, _, _, _, _ := newColdRunTestTable(t, coldRunBackendMem, nil)

	ptr := makeColdRunPtr(9, 91)
	otherPtr := makeColdRunPtr(9, 92)
	now := clk.NowMS()
	gid := makeColdRunGID(now, 9001)
	otherGID := makeColdRunGID(now, 9002)

	var nextLSN uint64
	stageBoth := func(muts []Mutation) uint64 {
		nextLSN++
		payload := AppendMutations(nil, muts)
		require.NoError(t, primary.AddReplicated(nextLSN, payload))
		require.NoError(t, follower.AddReplicated(nextLSN, payload))
		return nextLSN
	}
	commitAndApplyBoth := func(target uint64) {
		primary.SetPersistedCommitLSN(target)
		follower.SetPersistedCommitLSN(target)
		primary.AdvanceCommit(target)
		follower.AdvanceCommit(target)
		require.NoError(t, primary.Apply(target))
		require.NoError(t, follower.Apply(target))
	}

	itemXID := []byte("foe-evicted-x")
	itemYID := []byte("foe-evicted-y")
	itemXHash := queue.HashItemID(itemXID)
	itemYHash := queue.HashItemID(itemYID)

	// 1. Enqueue X, arm FinalizeOnEmpty on G via claim + requeue of X, then
	//    enqueue Y under the tracked FOE run G so G has NormalJobs == 2
	//    ({X, Y}). Then spill {X, Y} and evict G to Pebble ('t').
	lsnX := stageBoth([]Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemID:     itemXID,
		ItemIDHash: itemXHash,
		AtMS:       now,
		NowMS:      now,
		Flags:      queue.ItemFlagFinalizeOnEmpty,
		Payload:    []byte("px"),
	}})
	armTok := primary.leaseTokenPrefix | 400
	stageBoth([]Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		GroupID:        gid,
		ItemID:         itemXID,
		ItemIDHash:     itemXHash,
		AtMS:           now,
		EnqueueLSN:     lsnX,
		ExpectedMutLSN: lsnX,
		NowMS:          now,
		Flags:          queue.ItemFlagFinalizeOnEmpty,
		LeaseToken:     armTok,
		LeaseExpiresAt: now + 10_000,
		OwnerID:        [16]byte{1},
		Payload:        []byte("px"),
	}})
	lsnXMut := stageBoth([]Mutation{{
		Op:         OpRequeue,
		Pointer:    ptr,
		HasPointer: true,
		ItemIDHash: itemXHash,
		LeaseToken: armTok,
		AtMS:       now + 10,
		NowMS:      now,
	}})
	lsnY := stageBoth([]Mutation{{
		Op:         OpEnqueue,
		Pointer:    ptr,
		GroupID:    gid,
		ItemID:     itemYID,
		ItemIDHash: itemYHash,
		AtMS:       now + 20,
		NowMS:      now,
		Flags:      queue.ItemFlagFinalizeOnEmpty,
		Payload:    []byte("py"),
	}})
	commitAndApplyBoth(lsnY)
	require.True(t, primary.runs.isTracked(gid), "G must be tracked as armed FOE run before eviction")
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())

	// Evict G and spill both X and Y into cold storage on primary.
	forceSpillAndEvictAllRuns(t, primary, llP, ptr)
	require.Equal(t, int64(1), primary.evictedRunCount.Load())
	require.False(t, primary.runs.isTracked(gid), "G must be evicted from DRAM runTracker")
	require.Greater(t, primary.Stats().ColdItemCount, int64(0))

	// 2. Stage a single committed overlay batch containing:
	//    - cold-needing OpEnqueue on otherGID
	//    - OpClaim(X, Provisional: true) on cold item X of evicted run G
	//    - OpExtendLease(X, Confirm: true) confirming provisional claim on X
	//    - cold-needing OpEnqueue on otherGID
	//    The batch coalescer MUST break before OpExtendLease(X, Confirm: true)
	//    so G is hydrated from Pebble ('t') before OnConfirmFinalizeOnEmpty runs.
	clk.Advance(time.Second)
	claimNow := clk.NowMS()
	tokX := primary.leaseTokenPrefix | 401

	stageBoth([]Mutation{{
		Op:         OpEnqueue,
		Pointer:    otherPtr,
		GroupID:    otherGID,
		ItemID:     []byte("other-1"),
		ItemIDHash: queue.HashItemID([]byte("other-1")),
		AtMS:       claimNow + 100,
		NowMS:      claimNow,
		Payload:    []byte("o1"),
	}})
	stageBoth([]Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     itemXHash,
		GroupID:        gid,
		AtMS:           now + 10,
		EnqueueLSN:     lsnX,
		ExpectedMutLSN: lsnXMut,
		NowMS:          claimNow,
		Flags:          queue.ItemFlagFinalizeOnEmpty,
		Provisional:    true,
		LeaseToken:     tokX,
		LeaseExpiresAt: claimNow + 30_000,
		OwnerID:        [16]byte{1},
		ItemID:         itemXID,
		Payload:        []byte("px"),
	}})
	stageBoth([]Mutation{{
		Op:             OpExtendLease,
		Pointer:        ptr,
		ItemIDHash:     itemXHash,
		LeaseToken:     tokX,
		LeaseExpiresAt: claimNow + 60_000,
		NowMS:          claimNow + 5,
		Confirm:        true,
	}})
	batchEnd := stageBoth([]Mutation{{
		Op:         OpEnqueue,
		Pointer:    otherPtr,
		GroupID:    otherGID,
		ItemID:     []byte("other-2"),
		ItemIDHash: queue.HashItemID([]byte("other-2")),
		AtMS:       claimNow + 101,
		NowMS:      claimNow + 5,
		Payload:    []byte("o2"),
	}})
	commitAndApplyBoth(batchEnd)

	// G must be hydrated in DRAM (no split-brain) and match follower bit-for-bit.
	require.True(t, primary.runs.isTracked(gid), "G must be hydrated after confirmed provisional claim")
	require.Equal(t, int64(0), primary.evictedRunCount.Load(), "G must no longer be evicted in Pebble")
	require.NoError(t, primary.VerifyRunTrackerInvariants())
	require.NoError(t, follower.VerifyRunTrackerInvariants())
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())
	require.Empty(t, primary.VerifyWatchdogInvariants(clk.NowMS()))

	// 3. Ack ONLY X: Y is still live in G, so NO premature finalize job F may be emitted!
	ackXLSN := stageBoth([]Mutation{{
		Op:         OpAckLease,
		Pointer:    ptr,
		ItemIDHash: itemXHash,
		LeaseToken: tokX,
		NowMS:      claimNow + 10,
	}})
	commitAndApplyBoth(ackXLSN)

	_, finErr := primary.GetItem(ctx, queue.FinalizeItemKey(gid))
	require.ErrorIs(t, finErr, queue.ErrNotFound, "acking only X must NOT prematurely finalize run G while Y is live")
	require.NoError(t, primary.VerifyRunTrackerInvariants())
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())
	require.Empty(t, primary.VerifyWatchdogInvariants(clk.NowMS()))

	// 4. Claim and ack Y: now G has 0 live normal items and MUST finalize cleanly.
	tokY := primary.leaseTokenPrefix | 402
	stageBoth([]Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     itemYHash,
		GroupID:        gid,
		AtMS:           now + 20,
		EnqueueLSN:     lsnY,
		ExpectedMutLSN: lsnY,
		NowMS:          claimNow + 20,
		Flags:          queue.ItemFlagFinalizeOnEmpty,
		LeaseToken:     tokY,
		LeaseExpiresAt: claimNow + 60_000,
		OwnerID:        [16]byte{1},
		ItemID:         itemYID,
		Payload:        []byte("py"),
	}})
	ackYLSN := stageBoth([]Mutation{{
		Op:         OpAckLease,
		Pointer:    ptr,
		ItemIDHash: itemYHash,
		LeaseToken: tokY,
		NowMS:      claimNow + 25,
	}})
	commitAndApplyBoth(ackYLSN)

	finItem, finErr := primary.GetItem(ctx, queue.FinalizeItemKey(gid))
	require.NoError(t, finErr, "run G must emit finalize job F once both X and Y are acked")
	require.Equal(t, gid, finItem.GroupID)
	require.NoError(t, primary.VerifyRunTrackerInvariants())
	require.Equal(t, primary.RunTrackerDigest(), follower.RunTrackerDigest())
	require.Empty(t, primary.VerifyWatchdogInvariants(clk.NowMS()))
}

func BenchmarkPebbleColdIndex_GetItemVsGetItemsBatch(b *testing.B) {
	const numIndexed = 50_000
	sharedCache := pebble.NewCache(32 << 20)
	defer sharedCache.Unref()

	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/bench-coldidx",
		FS:            vfs.NewMem(),
		Cache:         sharedCache,
		MemTableBytes: 4 << 20,
	})
	if err != nil {
		b.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	// Populate 50k items across flushed SSTs.
	const writeBatch = 1000
	presentKeys := make([]queue.ItemKey, numIndexed)
	entries := make([]ColdIndexEntry, writeBatch)
	for base := 0; base < numIndexed; base += writeBatch {
		for j := range writeBatch {
			i := base + j
			id := fmt.Sprintf("bench-cold-key-%06d", i)
			k := queue.HashItemID([]byte(id))
			presentKeys[i] = k
			entries[j] = makeTestColdEntry(id, uint64(i%500+1), uint64(i%64+1), int64(10000+i), uint64(i+1), uint64(i+1), uint32(i/16), 1, uint16(i%16), coldqueue.BlockTypeFIFODedicated, true, false)
		}
		if err := idx.PutBatch(1, entries); err != nil {
			b.Fatalf("PutBatch: %v", err)
		}
	}
	if err := idx.Flush(context.Background()); err != nil {
		b.Fatalf("Flush: %v", err)
	}

	for _, batchSize := range []int{64, 256} {
		// Mix of 50% present (random hash order) and 50% missing keys (typical
		// Enqueue dedup + Claim mix).
		keys := make([]queue.ItemKey, batchSize)
		for i := range batchSize {
			if i%2 == 0 {
				keys[i] = presentKeys[(i*7919)%numIndexed]
			} else {
				keys[i] = queue.HashItemID([]byte(fmt.Sprintf("bench-miss-key-%06d", i)))
			}
		}

		b.Run(fmt.Sprintf("GetItemLoop/n=%d", batchSize), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, k := range keys {
					if _, _, err := idx.GetItem(k, 1, nil); err != nil {
						b.Fatalf("GetItem: %v", err)
					}
				}
			}
		})

		b.Run(fmt.Sprintf("GetItemsBatch/n=%d", batchSize), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				res, err := idx.GetItemsBatch(keys, 1, nil)
				if err != nil {
					b.Fatalf("GetItemsBatch: %v", err)
				}
				if len(res) != batchSize {
					b.Fatalf("len(res)=%d want %d", len(res), batchSize)
				}
			}
		})
	}
}
