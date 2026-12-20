package engine

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// countingColdIndex wraps a ColdIndex and counts every read/scan call so
// eligibility tests can assert ZERO cold index reads.
type eligCountingColdIndex struct {
	ColdIndex
	reads atomic.Int64
}

func (c *eligCountingColdIndex) GetItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	c.reads.Add(1)
	return c.ColdIndex.GetItem(itemIDHash, maxValidEpoch, aborted)
}

func (c *eligCountingColdIndex) GetPointerKey(ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	c.reads.Add(1)
	return c.ColdIndex.GetPointerKey(ptrHash, maxValidEpoch, aborted)
}

func (c *eligCountingColdIndex) GetPointerMeta(scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	c.reads.Add(1)
	return c.ColdIndex.GetPointerMeta(scopeL4, ptrHash, maxValidEpoch, aborted)
}

func (c *eligCountingColdIndex) ScanReadyPointersByScope(opts ColdReadyPtrListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyPtrListResult, error) {
	c.reads.Add(1)
	return c.ColdIndex.ScanReadyPointersByScope(opts, maxValidEpoch, aborted)
}

func (c *eligCountingColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	c.reads.Add(1)
	return c.ColdIndex.ScanReadyCandidates(opts, maxValidEpoch, aborted)
}

// eligCountingColdStore wraps a ColdQueueStore and counts Stats() and disk read
// calls so eligibility tests can assert zero Stats() walks and zero cold reads.
type eligCountingColdStore struct {
	coldqueue.ColdQueueStore
	statsCalls atomic.Int64
	readCalls  atomic.Int64
}

func (c *eligCountingColdStore) Stats() coldqueue.StoreStats {
	c.statsCalls.Add(1)
	return c.ColdQueueStore.Stats()
}

func (c *eligCountingColdStore) PopFIFO(ctx context.Context, vshard coldqueue.VShardID, ptr coldqueue.PointerHash, lane coldqueue.LaneID,
	maxItems int, maxBytes int64, isCanceled coldqueue.ItemTombstoneCheck, dst *[]coldqueue.ColdItem) (coldqueue.PopStats, error) {
	c.readCalls.Add(1)
	return c.ColdQueueStore.PopFIFO(ctx, vshard, ptr, lane, maxItems, maxBytes, isCanceled, dst)
}

func TestHasLeaderWorkAndHasMaintenanceWorkMatrix(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))

	t.Run("IdleEmptyShardNeedsNoLeaderOrMaintenanceWork", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9101))
		coldFS := sim.NewSimFS(sim.NewRand(9102))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		rawCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		require.NoError(t, err)
		defer func() { _ = rawCold.Close() }()
		cold := &eligCountingColdStore{ColdQueueStore: rawCold}
		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          11,
			VShard:           11,
			WAL:              w,
			Cold:             cold,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		// Drain initial unseeded Bloom filter maintenance once.
		_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
		require.NoError(t, err)

		idx.reads.Store(0)
		cold.statsCalls.Store(0)
		cold.readCalls.Store(0)

		require.False(t, sh.HasLeaderWork(), "empty idle shard must not have leader work")
		require.False(t, sh.HasMaintenanceWork(), "empty idle shard must not have maintenance work")
		require.Zero(t, idx.reads.Load(), "eligibility checks must perform zero cold index reads")
		require.Zero(t, cold.statsCalls.Load(), "eligibility checks must never call cold.Stats()")
		require.Zero(t, cold.readCalls.Load(), "eligibility checks must perform zero cold store reads")
	})

	t.Run("EmptyTableWithAbortedColdEpochHasMaintenanceWork", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9103))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		// Seed WAL with 1 committed record, close, then reopen with an aborted
		// ColdIndex spill epoch and zero live items/blocks.
		sh0, err := OpenShard(ctx, ShardOptions{
			ShardID:          12,
			VShard:           12,
			WAL:              w,
			ColdIndex:        NewMemColdIndex(),
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)
		ptr := makePtr(1, 1, 1201)
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], 1201)
		_, err = sh0.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, GroupID: gid, ItemID: []byte("seed"), AtMS: clk.NowMS(), Payload: []byte("p"),
		})
		require.NoError(t, err)
		// Claim and ack so table is empty after replay.
		claim, err := sh0.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000,
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		require.NoError(t, sh0.Table().ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: claim.Items[0].ItemIDHash,
			LeaseToken: claim.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
		}))
		require.NoError(t, sh0.Table().AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: claim.Items[0].ItemIDHash,
			LeaseToken: claim.Items[0].LeaseToken,
		}))
		require.NoError(t, sh0.Close())

		rawIdx := NewMemColdIndex()
		var itemKey queue.ItemKey
		itemKey[0] = 0xcd
		require.NoError(t, rawIdx.PutBatch(1, []ColdIndexEntry{{
			ItemIDHash: itemKey,
			SpillEpoch: 1,
			EnqueueLSN: 1,
			MutLSN:     1,
		}}))
		idx := &eligCountingColdIndex{ColdIndex: rawIdx}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          12,
			VShard:           12,
			WAL:              w,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		idx.reads.Store(0)
		require.False(t, sh.HasLeaderWork(), "drained table must have no leader work")
		require.True(t, sh.HasMaintenanceWork(), "aborted cold index epoch must keep maintenance scheduled")
		require.Zero(t, idx.reads.Load(), "aborted epoch eligibility must not read ColdIndex")
	})

	t.Run("PausedScopeWithEvictedColdPointersPerformsZeroColdReads", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9104))
		coldFS := sim.NewSimFS(sim.NewRand(9105))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		rawCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
		require.NoError(t, err)
		defer func() { _ = rawCold.Close() }()
		cold := &eligCountingColdStore{ColdQueueStore: rawCold}
		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          13,
			VShard:           13,
			WAL:              w,
			Cold:             cold,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
			MaxKHot:          1,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		tbl := sh.Table()
		ptr := makePtr(1, 1, 1301)
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], 1301)
		nowMS := clk.NowMS()
		for i := range 4 {
			_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte{byte('a' + i)},
				AtMS:    nowMS + int64(i),
				Payload: []byte("cold-evict-payload"),
			})
			require.NoError(t, err)
		}
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)

		// Pause the pointer's L4 scope and mark an evicted ready pointer count so
		// Table.Stats() WOULD hit ColdIndex.ScanReadyPointers, proving that
		// HasLeaderWork / HasMaintenanceWork do NOT!
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   4,
			ScopeID: ptr.Scope.L4,
		}))
		tbl.evictedReadyPtrCount.Add(1)
		defer tbl.evictedReadyPtrCount.Add(-1)

		idx.reads.Store(0)
		cold.statsCalls.Store(0)
		cold.readCalls.Store(0)

		require.True(t, sh.HasLeaderWork())
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load(), "HasLeaderWork/HasMaintenanceWork must perform 0 ColdIndex reads even with paused scope + evicted ready pointers")
		require.Zero(t, cold.statsCalls.Load(), "HasMaintenanceWork must never call cold.Stats()")
		require.Zero(t, cold.readCalls.Load(), "HasLeaderWork/HasMaintenanceWork must perform 0 cold store reads")

		// Contrast: Table.Stats() on the same state DOES call ScanReadyPointers.
		_ = tbl.Stats()
		require.Positive(t, idx.reads.Load(), "precondition: Table.Stats() triggers ColdIndex scan on paused scope with evicted pointers")
	})

	t.Run("FutureDelayedItemAndClosedShard", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9106))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          14,
			VShard:           14,
			WAL:              w,
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)

		ptr := makePtr(1, 1, 1401)
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], 1401)
		_, err = sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte("future-1"),
			AtMS:    clk.NowMS() + 30_000,
			Payload: []byte("delayed"),
		})
		require.NoError(t, err)
		require.True(t, sh.HasLeaderWork(), "future L0 item must keep leader scheduled")

		require.NoError(t, sh.Close())
		require.False(t, sh.HasLeaderWork(), "closed shard must return false for HasLeaderWork")
		require.False(t, sh.HasMaintenanceWork(), "closed shard must return false for HasMaintenanceWork")
	})

	t.Run("PendingRunIdxDeletesEligibility", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9107))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          15,
			VShard:           15,
			WAL:              w,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		// Seed bloom filters so baseline is completely idle.
		_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
		require.NoError(t, err)
		require.False(t, sh.HasMaintenanceWork())

		tbl := sh.Table()
		var g1, g2 [16]byte
		g1[0] = 1
		g2[0] = 2

		// Queue two pendingRunIdxDeletes batches at retireEpochs 7 and 5.
		tbl.coldGateMu.Lock()
		tbl.recordPendingRunIdxDeletesLocked(7, ColdRunDeleteKeys{
			Runs: [][16]byte{g2},
		})
		tbl.recordPendingRunIdxDeletesLocked(5, ColdRunDeleteKeys{
			Runs: [][16]byte{g1},
		})
		tbl.coldGateMu.Unlock()
		require.Equal(t, uint64(5), tbl.pendingRunIdxDeleteMinEpoch.Load())

		// While committedSpillEpoch < 5, nothing is drainable -> must NOT idle-spin!
		tbl.committedSpillEpoch.Store(4)
		idx.reads.Store(0)
		require.False(t, tbl.HasMaintenanceWork(), "undrainable pendingRunIdxDeletes (retireEpoch > committedSpillEpoch) must not spin maintenance")
		require.False(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load())

		// Once committedSpillEpoch reaches 5, batch at epoch 5 is drainable!
		tbl.committedSpillEpoch.Store(5)
		require.True(t, tbl.HasMaintenanceWork(), "drainable pendingRunIdxDeletes (retireEpoch <= committedSpillEpoch) must keep maintenance scheduled")
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load())

		// Drain epoch 5 -> minEpoch advances to 7; at committedSpillEpoch=6 it is idle again.
		tbl.coldGateMu.Lock()
		tbl.drainPendingRunIdxDeletesUpToLocked(5)
		tbl.coldGateMu.Unlock()
		require.Equal(t, uint64(7), tbl.pendingRunIdxDeleteMinEpoch.Load())
		tbl.committedSpillEpoch.Store(6)
		require.False(t, tbl.HasMaintenanceWork())

		// Advance committedSpillEpoch to 7 -> drainable again; drain -> idle.
		tbl.committedSpillEpoch.Store(7)
		require.True(t, tbl.HasMaintenanceWork())
		tbl.coldGateMu.Lock()
		tbl.drainPendingRunIdxDeletesUpToLocked(7)
		tbl.coldGateMu.Unlock()
		require.Zero(t, tbl.pendingRunIdxDeleteMinEpoch.Load())
		require.False(t, tbl.HasMaintenanceWork())
		require.False(t, sh.HasMaintenanceWork())
	})

	t.Run("MaterializablePendingFinalizesEligibility", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9108))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          16,
			VShard:           16,
			WAL:              w,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
		require.NoError(t, err)
		require.False(t, sh.HasMaintenanceWork())

		tbl := sh.Table()
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], 1601)
		require.True(t, tbl.pendingFinalizes.PushBack(PendingFinalizeEntry{
			GroupID:    gid,
			Scope:      queue.ScopePath{L1: [16]byte{1}, L4: [16]byte{16}},
			EnqueueLSN: 1,
			AtMS:       clk.NowMS(),
		}))

		idx.reads.Store(0)
		require.True(t, tbl.HasMaterializablePendingFinalizes())
		require.True(t, tbl.HasMaintenanceWork(), "materializable pending finalizes must keep maintenance scheduled on followers")
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load())

		mat, err := tbl.MaterializePendingFinalizes(1)
		require.NoError(t, err)
		require.Equal(t, 1, mat)
		require.False(t, tbl.HasMaterializablePendingFinalizes())
		require.False(t, tbl.HasMaintenanceWork(), "maintenance must go idle once pending finalizes drain")
		require.False(t, sh.HasMaintenanceWork())
	})
}
