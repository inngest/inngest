package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestQueueMoveSafety_O1ApplyPauseDuringSnapshotOpen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))

	opts := testQGroupOpts{
		usePebble:          true,
		deferEngineApply:   true,
		requireAlignedIO:   true,
		coldLogSegmentSize: 1 << 20,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    4,
	}
	node := openTestQGroupNode(t, 910, "n1", clk, nil, opts)
	defer node.close()
	g := node.group

	const (
		bigPart     partition.PartitionID    = 10
		siblingPart partition.PartitionID    = 11
		epoch       partition.OwnershipEpoch = 1
	)
	require.NoError(t, g.InitPartition(ctx, bigPart, epoch))
	require.NoError(t, g.InitPartition(ctx, siblingPart, epoch))
	g.MarkCPActivated(bigPart, epoch)
	g.MarkCPActivated(siblingPart, epoch)

	// Populate bigPart with >20,000 Pebble keys (10,500 cold items produce
	// 10,500 0x79 Order keys + 10,500 0x7B ExactItem keys + 0x7A/0x7C keys).
	ptrBig := makeTestPtr(10, 1)
	nowMS := clk.NowMS()
	farFutureMS := nowMS + 10*60_000
	const (
		batchSize   = 500
		numBatches  = 21
		totalItems  = batchSize * numBatches
		payloadSize = 64
	)
	payload := bytes.Repeat([]byte("P"), payloadSize)
	for b := range numBatches {
		reqs := make([]stqueue.EnqueueReq, batchSize)
		for i := range batchSize {
			idx := b*batchSize + i
			reqs[i] = makeTestEnqueueReq(ptrBig, fmt.Sprintf("big-cold-%06d", idx), farFutureMS+int64(idx), payload)
		}
		_, err := g.EnqueueBatch(ctx, bigPart, epoch, reqs)
		require.NoError(t, err)
	}
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))
	_, err := g.Checkpoint(ctx)
	require.NoError(t, err)

	// Run a background writer applying to siblingPart while bigPart opens its
	// snapshot session. Verify sibling applies keep making progress without
	// being blocked across the full Pebble iteration, and verify the snapshot
	// manifest accounts for all >20k Pebble entries.
	ptrSib := makeTestPtr(11, 1)
	stopWriter := make(chan struct{})
	var (
		sibWrites  atomic.Int64
		sibErr     atomic.Value
		maxSibWait atomic.Int64
		writerWG   sync.WaitGroup
	)
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopWriter:
				return
			default:
			}
			start := time.Now()
			_, werr := g.Enqueue(ctx, siblingPart, epoch, makeTestEnqueueReq(ptrSib, fmt.Sprintf("sib-%06d", i), nowMS+int64(i), []byte("sib-v")))
			if werr != nil {
				sibErr.Store(werr)
				return
			}
			if ferr := g.FlushPendingReplicatedContext(ctx); ferr != nil {
				sibErr.Store(ferr)
				return
			}
			elapsed := time.Since(start).Nanoseconds()
			for {
				cur := maxSibWait.Load()
				if elapsed <= cur || maxSibWait.CompareAndSwap(cur, elapsed) {
					break
				}
			}
			sibWrites.Add(1)
		}
	}()

	// Wait for the sibling writer to start before opening the snapshot.
	require.Eventually(t, func() bool {
		return sibWrites.Load() >= 2
	}, 5*time.Second, time.Millisecond)

	writesBefore := sibWrites.Load()
	readResp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    bigPart,
		OwnershipEpoch: epoch,
		MaxBytes:       4 << 10,
	})
	close(stopWriter)
	writerWG.Wait()

	require.NoError(t, err)
	require.Nil(t, sibErr.Load(), "sibling writes must succeed without error")
	require.Greater(t, sibWrites.Load(), writesBefore, "sibling partition must keep applying concurrently while bigPart scans Pebble")
	require.NotEmpty(t, readResp.Entries)
	require.Equal(t, []byte{qSnapSecManifest}, readResp.Entries[0].Key)
	manifest, err := decodeQPartSnapManifest(readResp.Entries[0].Value)
	require.NoError(t, err)
	require.GreaterOrEqual(t, manifest.PebbleEntryCount, uint64(totalItems*2), "manifest must cover all >20k Pebble keys")

	// Clean up snapshot session via CloseOnly.
	_, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    bigPart,
		OwnershipEpoch: epoch,
		SnapID:         readResp.SnapID,
		CloseOnly:      true,
	})
	require.NoError(t, err)
}

func TestQueueMoveSafety_MissingSegmentFailClosedAndCanceledSkip(t *testing.T) {
	ctx := context.Background()

	t.Run("live_item_missing_segment_fails_closed", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
		opts := testQGroupOpts{
			usePebble:          true,
			requireAlignedIO:   true,
			coldLogSegmentSize: 8 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		node := openTestQGroupNode(t, 920, "n1", clk, nil, opts)
		defer node.close()
		g := node.group

		const (
			partID partition.PartitionID    = 20
			epoch  partition.OwnershipEpoch = 1
		)
		require.NoError(t, g.InitPartition(ctx, partID, epoch))
		g.MarkCPActivated(partID, epoch)

		ptr := makeTestPtr(20, 1)
		nowMS := clk.NowMS()
		farFutureMS := nowMS + 10*60_000
		for i := range 6 {
			_, err := g.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, fmt.Sprintf("live-item-%d", i), farFutureMS+int64(i), bytes.Repeat([]byte("L"), 2048)))
			require.NoError(t, err)
		}
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))
		_, err := g.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = g.SealIdleOlderThan(0)
		require.NoError(t, err)

		p := g.partition(partID)
		require.NotNil(t, p)
		segs := p.coldLog.ListSegments()
		require.NotEmpty(t, segs)
		missingSegID := segs[0].SegmentID

		// Physically recycle the segment backing live 0x7B keys so coldlog no
		// longer has it while Pebble still holds live 0x7B pointers to it.
		_, err = p.coldLog.MarkEligibleForRecycle(missingSegID)
		require.NoError(t, err)
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)
		_, exists := p.coldLog.SegmentInfo(missingSegID)
		require.False(t, exists, "target segment must be deleted before snapshot read")

		_, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       1 << 20,
		})
		require.Error(t, err)
		require.ErrorContains(t, err, fmt.Sprintf("live item references missing coldlog segment %d", missingSegID))

		g.partMigMu.Lock()
		activeSessions := len(g.partSnapReads)
		g.partMigMu.Unlock()
		require.Equal(t, 0, activeSessions, "failed snapshot read must not register or leak a session")
	})

	t.Run("canceled_0x7B_referencing_recycled_segment_succeeds", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
		opts := testQGroupOpts{
			usePebble:          true,
			requireAlignedIO:   true,
			coldLogSegmentSize: 8 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		srcNode := openTestQGroupNode(t, 921, "src", clk, nil, opts)
		defer srcNode.close()
		dstNode := openTestQGroupNode(t, 922, "dst", clk, nil, opts)
		defer dstNode.close()
		src := srcNode.group
		dst := dstNode.group

		const (
			partID   partition.PartitionID    = 21
			srcEpoch partition.OwnershipEpoch = 1
			dstEpoch partition.OwnershipEpoch = 2
		)
		require.NoError(t, src.InitPartition(ctx, partID, srcEpoch))
		src.MarkCPActivated(partID, srcEpoch)

		ptrGroupCancel := makeTestPtr(21, 1)
		ptrBulkCancel := makeTestPtr(21, 2)
		ptrLive := makeTestPtr(21, 3)
		cancelGroup := makeTestGroup(0x77)
		nowMS := clk.NowMS()
		farFutureMS := nowMS + 10*60_000

		// Segment 1: items that will be group-canceled (0x7C|0x02).
		for i := range 6 {
			req := makeTestEnqueueReq(ptrGroupCancel, fmt.Sprintf("gc-item-%d", i), farFutureMS+int64(i), bytes.Repeat([]byte("G"), 2048))
			req.GroupID = cancelGroup
			_, err := src.Enqueue(ctx, partID, srcEpoch, req)
			require.NoError(t, err)
		}
		// Segment 2: items that will be bulk-canceled (0x7C|0x03).
		for i := range 6 {
			req := makeTestEnqueueReq(ptrBulkCancel, fmt.Sprintf("bc-item-%d", i), farFutureMS+100+int64(i), bytes.Repeat([]byte("B"), 2048))
			_, err := src.Enqueue(ctx, partID, srcEpoch, req)
			require.NoError(t, err)
		}
		require.NoError(t, src.FlushPendingReplicatedContext(ctx))
		_, err := src.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = src.SealIdleOlderThan(0)
		require.NoError(t, err)

		p := src.partition(partID)
		require.NotNil(t, p)
		canceledSegs := p.coldLog.ListSegments()
		require.NotEmpty(t, canceledSegs)
		canceledSegSet := make(map[uint64]struct{}, len(canceledSegs))
		for _, s := range canceledSegs {
			canceledSegSet[s.SegmentID] = struct{}{}
		}

		// Record lazy group cancel (0x7C|0x02) and bulk cancel (0x7C|0x03).
		require.NoError(t, src.CancelGroup(ctx, partID, srcEpoch, stqueue.CancelGroupReq{GroupID: cancelGroup}))
		require.NoError(t, src.CancelPointer(ctx, partID, srcEpoch, ptrBulkCancel))

		// Seed live items into new segment(s) after the canceled segments.
		expectedLive := make(map[string][]byte)
		for i := range 6 {
			id := fmt.Sprintf("live-item-%d", i)
			body := bytes.Repeat([]byte(fmt.Sprintf("V%d", i)), 1024)
			_, err := src.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptrLive, id, farFutureMS+200+int64(i), body))
			require.NoError(t, err)
			expectedLive[id] = body
		}
		require.NoError(t, src.FlushPendingReplicatedContext(ctx))
		_, err = src.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = src.SealIdleOlderThan(0)
		require.NoError(t, err)

		// Physically delete the canceled-only segments from coldlog while stale
		// canceled 0x7B keys still exist in Pebble alongside 0x7C|0x02 and 0x7C|0x03.
		for sid := range canceledSegSet {
			_, err := p.coldLog.MarkEligibleForRecycle(sid)
			require.NoError(t, err)
		}
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)
		for sid := range canceledSegSet {
			_, exists := p.coldLog.SegmentInfo(sid)
			require.False(t, exists)
		}

		// Snapshot read must succeed (skipping already-recycled canceled segments)
		// and transfer all live items intact to dst.
		var (
			snapID   uint64
			snapSeq  partition.PartitionSeq
			cursor   []byte
			chunkIdx uint64
		)
		for {
			resp, rerr := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: srcEpoch,
				SnapID:         snapID,
				Cursor:         cursor,
				MaxBytes:       16 << 10,
			})
			require.NoError(t, rerr)
			if snapID == 0 {
				snapID = resp.SnapID
				snapSeq = resp.SnapSeq
				manifest, merr := decodeQPartSnapManifest(resp.Entries[0].Value)
				require.NoError(t, merr)
				require.NotEmpty(t, manifest.Segments)
				for _, sm := range manifest.Segments {
					_, wasCanceled := canceledSegSet[sm.SegmentID]
					require.False(t, wasCanceled, "recycled canceled segment %d must not appear in manifest", sm.SegmentID)
				}
			}
			_, ierr := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     1,
				SnapID:        snapID,
				SnapSeq:       snapSeq,
				ChunkIndex:    chunkIdx,
				Entries:       resp.Entries,
				Final:         resp.Done,
			})
			require.NoError(t, ierr)
			chunkIdx++
			if resp.Done {
				break
			}
			cursor = resp.NextCursor
		}
		_, err = src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			SnapID:         snapID,
			CloseOnly:      true,
		})
		require.NoError(t, err)

		_, err = dst.ActivatePartition(ctx, PartActivateReq{
			PartitionID: partID,
			Epoch:       dstEpoch,
			ExpectedSeq: snapSeq,
			TargetGen:   1,
		}, nil)
		require.NoError(t, err)
		dst.MarkCPActivated(partID, dstEpoch)
		require.NoError(t, dst.FlushPendingReplicatedContext(ctx))

		// Advance clock past farFutureMS and verify dst serves all 6 live items
		// and 0 canceled items.
		clk.Advance(15 * time.Minute)
		gotLive := make(map[string][]byte)
		for range 10 {
			claimed, cerr := dst.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
				Pointer:    ptrLive,
				MaxItems:   10,
				LeaseTTLMS: 30_000,
			})
			require.NoError(t, cerr)
			if len(claimed.Items) == 0 {
				break
			}
			for _, it := range claimed.Items {
				gotLive[string(it.ItemID)] = bytes.Clone(it.Payload)
				require.NoError(t, dst.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
					ItemKey: it.ItemKey,
					Token:   it.Token,
				}))
			}
		}
		require.Equal(t, expectedLive, gotLive)

		for _, pCanceled := range []stqueue.PointerKey{ptrGroupCancel, ptrBulkCancel} {
			claimed, cerr := dst.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
				Pointer:    pCanceled,
				MaxItems:   10,
				LeaseTTLMS: 30_000,
			})
			require.NoError(t, cerr)
			require.Empty(t, claimed.Items, "canceled pointer must yield zero items on destination")
		}
	})

	t.Run("finalize_flag_exempt_from_windowed_bulk_cancel_not_bulk_cancel", func(t *testing.T) {
		bulk := map[uint64]uint64{10: 50}
		var g99 [16]byte
		g99[5] = 99 // ULID timestamp = 99 ms
		win := map[uint64][]coldstore.WindowedBulkCancel{
			1: {{QueueID: 1, StartMS: 50, EndMS: 150, CancelSeq: 50}},
		}
		require.True(t, isExactItemCanceled(1, g99, 25, 0, bulk, win))
		require.False(t, isExactItemCanceled(1, g99, 25, stqueue.ItemFlagFinalize, bulk, win))
		require.True(t, isExactItemCanceled(10, g99, 25, stqueue.ItemFlagFinalize, bulk, win))
		require.False(t, isExactItemCanceled(1, g99, 51, 0, bulk, win))
		_ = coldstore.FamilyExactItem
	})
}

func TestQueueMoveSafety_MovePinLifetimeAcrossDoneReleaseAndTTLExpiry(t *testing.T) {
	ctx := context.Background()

	seedColdPartition := func(t *testing.T, clk *sim.SimClock, groupID uint32, partID partition.PartitionID) (*testQGroupNode, []uint64, [16]byte) {
		t.Helper()
		opts := testQGroupOpts{
			usePebble:          true,
			requireAlignedIO:   true,
			coldLogSegmentSize: 8 << 10,
			directColdLeadMS:   60_000,
			hotHeadMaxItems:    4,
		}
		node := openTestQGroupNode(t, groupID, "src", clk, nil, opts)
		g := node.group
		require.NoError(t, g.InitPartition(ctx, partID, 1))
		g.MarkCPActivated(partID, 1)

		ptr := makeTestPtr(byte(partID), 1)
		grp := makeTestGroup(0xAA)
		nowMS := clk.NowMS()
		farFutureMS := nowMS + 10*60_000
		for i := range 8 {
			req := makeTestEnqueueReq(ptr, fmt.Sprintf("pin-item-%d", i), farFutureMS+int64(i), bytes.Repeat([]byte("M"), 2048))
			req.GroupID = grp
			_, err := g.Enqueue(ctx, partID, 1, req)
			require.NoError(t, err)
		}
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))
		_, err := g.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = g.SealIdleOlderThan(0)
		require.NoError(t, err)

		p := g.partition(partID)
		require.NotNil(t, p)
		segs := p.coldLog.ListSegments()
		require.NotEmpty(t, segs)
		segIDs := make([]uint64, len(segs))
		for i, s := range segs {
			segIDs[i] = s.SegmentID
		}
		return node, segIDs, grp
	}

	readAllChunks := func(t *testing.T, g *QueueGroup, partID partition.PartitionID, epoch partition.OwnershipEpoch) (snapID uint64, lastCursor []byte, chunks int) {
		t.Helper()
		var cursor []byte
		for {
			resp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				SnapID:         snapID,
				Cursor:         cursor,
				MaxBytes:       4 << 10,
			})
			require.NoError(t, err)
			if snapID == 0 {
				snapID = resp.SnapID
			}
			chunks++
			if resp.Done {
				return snapID, cursor, chunks
			}
			cursor = resp.NextCursor
		}
	}

	t.Run("held_past_done_through_aggressive_gc_then_released_on_close_only", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
		const partID partition.PartitionID = 30
		node, segIDs, grp := seedColdPartition(t, clk, 930, partID)
		defer node.close()
		g := node.group
		p := g.partition(partID)

		// Read every snapshot chunk through Done == true.
		snapID, lastCursor, chunks := readAllChunks(t, g, partID, 1)
		require.NotZero(t, snapID)
		require.Greater(t, chunks, 1)

		// Run multiple aggressive GC ticks BEFORE CloseOnly is sent.
		require.NoError(t, g.CancelGroup(ctx, partID, 1, stqueue.CancelGroupReq{GroupID: grp}))
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))
		_, err := g.Checkpoint(ctx)
		require.NoError(t, err)
		clk.Advance(15 * time.Second)
		for range 8 {
			_, err := g.RunColdGC(ctx, 0)
			require.NoError(t, err)
		}
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)

		// Every pinned segment must STILL exist with MovePins > 0.
		for _, sid := range segIDs {
			info, exists := p.coldLog.SegmentInfo(sid)
			require.True(t, exists, "segment %d must remain pinned past Done == true until CloseOnly", sid)
			require.Greater(t, info.MovePins, int32(0), "segment %d must still hold movePin", sid)
		}

		// Retrying the final chunk read with the same SnapID must still succeed!
		retryResp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			Cursor:         lastCursor,
			MaxBytes:       4 << 10,
		})
		require.NoError(t, err)
		require.True(t, retryResp.Done)
		require.NotEmpty(t, retryResp.Entries)

		// Explicit CloseOnly releases movePin; GC then recycles all segments to baseline.
		closeResp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			CloseOnly:      true,
		})
		require.NoError(t, err)
		require.True(t, closeResp.Done)

		// Idempotent repeat CloseOnly must also succeed cleanly.
		closeResp2, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			CloseOnly:      true,
		})
		require.NoError(t, err)
		require.True(t, closeResp2.Done)

		clk.Advance(15 * time.Second)
		for range 8 {
			st, gerr := g.RunColdGC(ctx, 0)
			require.NoError(t, gerr)
			if st.RecycledSegments == 0 && st.RelocatedSegments == 0 && len(p.coldLog.ListSegments()) == 0 {
				break
			}
		}
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)

		for _, sid := range segIDs {
			_, exists := p.coldLog.SegmentInfo(sid)
			require.False(t, exists, "segment %d must be recycled after CloseOnly + RunColdGC", sid)
		}
		require.Empty(t, p.coldLog.ListSegments(), "all dead segments must recycle to baseline")
	})

	t.Run("abandoned_session_released_on_ttl_expiry", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
		const partID partition.PartitionID = 31
		node, segIDs, grp := seedColdPartition(t, clk, 931, partID)
		defer node.close()
		g := node.group
		p := g.partition(partID)

		snapID, _, _ := readAllChunks(t, g, partID, 1)
		require.NotZero(t, snapID)

		// Simulate controller crash: never send CloseOnly.
		require.NoError(t, g.CancelGroup(ctx, partID, 1, stqueue.CancelGroupReq{GroupID: grp}))
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))
		_, err := g.Checkpoint(ctx)
		require.NoError(t, err)
		clk.Advance(partSnapSessionIdleTTL / 2)
		g.EvictExpiredMigrationSessions()
		for range 8 {
			_, err := g.RunColdGC(ctx, 0)
			require.NoError(t, err)
		}
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)

		// Before TTL expires, segments stay pinned.
		for _, sid := range segIDs {
			info, exists := p.coldLog.SegmentInfo(sid)
			require.True(t, exists, "segment %d must stay pinned before TTL expiry", sid)
			require.Greater(t, info.MovePins, int32(0))
		}

		// Advance clock past partSnapSessionIdleTTL and run expiry sweep.
		clk.Advance(partSnapSessionIdleTTL + time.Second)
		g.EvictExpiredMigrationSessions()
		for range 8 {
			st, gerr := g.RunColdGC(ctx, 0)
			require.NoError(t, gerr)
			if st.RecycledSegments == 0 && st.RelocatedSegments == 0 && len(p.coldLog.ListSegments()) == 0 {
				break
			}
		}
		_, err = p.coldLog.RecycleEligible()
		require.NoError(t, err)

		for _, sid := range segIDs {
			_, exists := p.coldLog.SegmentInfo(sid)
			require.False(t, exists, "segment %d must recycle after TTL expiry", sid)
		}
		require.Empty(t, p.coldLog.ListSegments())
	})

	t.Run("orchestrator_releases_session_after_install_and_on_abort", func(t *testing.T) {
		cl := newFakePartitionMoveCluster(t, 3, 3)
		groups := cl.kvGroupIDs()
		g1, g2 := groups[0], groups[1]
		partID := cl.coord.Table().PartitionsForGroup(g1)[0].PartitionID

		for i := 1; i <= 4; i++ {
			_, err := cl.Write(g1, partID, fmt.Sprintf("k-%02d", i), fmt.Sprintf("v-%02d", i))
			require.NoError(t, err)
		}

		var (
			mu                sync.Mutex
			closeBeforeFinal  bool
			finalInstalled    bool
			closeAfterFinal   int
			failInstallOnOnce bool
		)
		spy := &closeOrderSpyTransport{
			PartitionMoveTransport: cl,
			onRead: func(req PartSnapReadReq) {
				mu.Lock()
				defer mu.Unlock()
				if req.CloseOnly {
					if !finalInstalled {
						closeBeforeFinal = true
					} else {
						closeAfterFinal++
					}
				}
			},
			onInstall: func(req PartSnapInstallReq) error {
				mu.Lock()
				defer mu.Unlock()
				if req.Final && failInstallOnOnce {
					failInstallOnOnce = false
					return errors.New("injected final install error")
				}
				if req.Final {
					finalInstalled = true
				}
				return nil
			},
		}

		// Case 1: Error on Final install must close the source session in defer.
		failInstallOnOnce = true
		orch := NewPartitionMoveOrchestrator(cl.coord, spy, cl, PartitionMoveConfig{
			SnapChunkBytes:        16,
			FreezeOnlyWhenZeroLag: true,
		})
		_, err := orch.StartMove(ctx, 1, partID, g2)
		require.NoError(t, err)
		_, stepErr := orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.ErrorContains(t, stepErr, "injected final install error")
		require.True(t, closeBeforeFinal, "failed final install must release source session via CloseOnly in defer")

		// Case 2: Successful snapshot transfer must NOT close before Final install,
		// and MUST close after Final install succeeds.
		mu.Lock()
		closeBeforeFinal = false
		finalInstalled = false
		closeAfterFinal = 0
		mu.Unlock()

		_, stepErr = orch.StepPartitionMove(ctx, 1, cl.coord.Table(), partID)
		require.NoError(t, stepErr)
		mu.Lock()
		require.True(t, finalInstalled)
		require.False(t, closeBeforeFinal, "CloseOnly must never be sent before Final InstallSnapshotChunk succeeds")
		require.GreaterOrEqual(t, closeAfterFinal, 1, "CloseOnly must be sent after Final InstallSnapshotChunk succeeds")
		mu.Unlock()
	})

	t.Run("concurrent_snapshot_open_with_unfreeze_reclaim_and_fence_leaks_zero_sessions", func(t *testing.T) {
		for _, mode := range []string{"unfreeze", "reclaim", "fence", "stepdown", "unfence_follower"} {
			t.Run(mode, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
				const partID partition.PartitionID = 35
				node, _, _ := seedColdPartition(t, clk, 935, partID)
				defer node.close()
				g := node.group

				if mode == "unfreeze" {
					fResp, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					require.NoError(t, err)
					require.True(t, fResp.Committed)
				}

				var wg sync.WaitGroup
				stop := make(chan struct{})
				for range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							select {
							case <-stop:
								return
							default:
							}
							resp, rerr := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
								PartitionID:    partID,
								OwnershipEpoch: 1,
								MaxBytes:       4 << 10,
							})
							if rerr == nil && resp.SnapID != 0 {
								_, _ = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
									PartitionID:    partID,
									OwnershipEpoch: 1,
									SnapID:         resp.SnapID,
									CloseOnly:      true,
								})
							}
						}
					}()
				}

				time.Sleep(15 * time.Millisecond)
				switch mode {
				case "unfreeze":
					_, err := g.UnfreezePartition(ctx, PartUnfreezeReq{
						PartitionID:   partID,
						ExpectedEpoch: 1,
						NewEpoch:      2,
					})
					require.NoError(t, err)
				case "reclaim":
					_, err := g.ReclaimPartition(ctx, PartReclaimReq{
						PartitionID:       partID,
						ReclaimBelowEpoch: 2,
					})
					require.NoError(t, err)
				case "fence":
					g.SetFenced(true)
				case "stepdown":
					g.OnSteppedDown()
				case "unfence_follower":
					g.SetFenced(true)
					g.UnfenceFollower(g.Term() + 1)
				}

				close(stop)
				wg.Wait()

				g.partMigMu.Lock()
				remaining := len(g.partSnapReads)
				g.partMigMu.Unlock()
				require.Equal(t, 0, remaining, "no epoch-1 snapshot read session may remain after %s", mode)
			})
		}
	})
}

type closeOrderSpyTransport struct {
	PartitionMoveTransport
	onRead    func(req PartSnapReadReq)
	onInstall func(req PartSnapInstallReq) error
}

func (s *closeOrderSpyTransport) ReadSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error) {
	if s.onRead != nil {
		s.onRead(req)
	}
	return s.PartitionMoveTransport.ReadSnapshotChunk(ctx, groupID, req)
}

func (s *closeOrderSpyTransport) InstallSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	if s.onInstall != nil {
		if err := s.onInstall(req); err != nil {
			return PartSnapInstallResp{}, err
		}
	}
	return s.PartitionMoveTransport.InstallSnapshotChunk(ctx, groupID, req)
}
