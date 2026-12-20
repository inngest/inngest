package engine

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// eligCountingColdIndex wraps a ColdIndex, counts every read/scan call so
// eligibility tests can assert ZERO cold index reads, and optionally injects a
// transient error into DeleteRunKeys to test real pendingRunIdxDeletes drain.
type eligCountingColdIndex struct {
	ColdIndex
	reads             atomic.Int64
	failDeleteRunKeys atomic.Int32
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

func (c *eligCountingColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	if c.failDeleteRunKeys.Add(-1) >= 0 {
		return ErrColdIndexDraining
	}
	return c.ColdIndex.DeleteRunKeys(maxSpillEpoch, keys)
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

	t.Run("PausedScopeWithRealEvictedColdPointersPerformsZeroColdReads", func(t *testing.T) {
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

		oneChunk := int64(arenaClassSizes[0])
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          13,
			VShard:           13,
			WAL:              w,
			Cold:             cold,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
			ArenaMaxBytes:    2 * oneChunk,
			MaxHotDRAMBytes:  oneChunk,
			MaxKHot:          2,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		tbl := sh.Table()
		ptr := makePtr(1, 1, 1301)
		nowMS := clk.NowMS()
		gid := makeColdRunGID(nowMS, 1301)
		for i := range 2 {
			_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte{byte('a' + i)},
				AtMS:    nowMS - int64(20-i*10),
				Payload: []byte("cold-evict-payload"),
			})
			require.NoError(t, err)
		}

		// Real arena-headroom spill + checkpoint evicts the ready pointer from
		// DRAM to ColdIndex organically (no internal field poking).
		require.NoError(t, tbl.spillForArenaHeadroom())
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), tbl.EvictedReadyPointerCount(), "precondition: pointer must be genuinely evicted to ColdIndex")

		// Pause the pointer's L4 scope so Table.Stats() WOULD hit
		// ColdIndex.ScanReadyPointersByScope, proving HasLeaderWork /
		// HasMaintenanceWork perform zero ColdIndex reads and zero cold.Stats().
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   4,
			ScopeID: ptr.Scope.L4,
		}))

		idx.reads.Store(0)
		cold.statsCalls.Store(0)
		cold.readCalls.Store(0)

		require.True(t, sh.HasLeaderWork())
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load(), "HasLeaderWork/HasMaintenanceWork must perform 0 ColdIndex reads even with paused scope + evicted ready pointers")
		require.Zero(t, cold.statsCalls.Load(), "HasMaintenanceWork must never call cold.Stats()")
		require.Zero(t, cold.readCalls.Load(), "HasLeaderWork/HasMaintenanceWork must perform 0 cold store reads")

		// Contrast: Table.Stats() on the exact same state DOES hit ColdIndex.
		_ = tbl.Stats()
		require.Positive(t, idx.reads.Load(), "precondition: Table.Stats() triggers ColdIndex scan on paused scope with evicted pointers")
	})

	t.Run("FutureDelayedItemClosedAndUnhealthyShard", func(t *testing.T) {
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

		// Latch a fatal storage error -> unhealthy shard must return false for
		// both eligibility predicates so loops do not spin on unhealthy primaries.
		sh.rt.RecordReadError(syscall.EIO)
		require.Error(t, sh.UnhealthyError())
		require.False(t, sh.HasLeaderWork(), "unhealthy shard must return false for HasLeaderWork")
		require.False(t, sh.HasMaintenanceWork(), "unhealthy shard must return false for HasMaintenanceWork")

		require.NoError(t, sh.Close())
		require.False(t, sh.HasLeaderWork(), "closed shard must return false for HasLeaderWork")
		require.False(t, sh.HasMaintenanceWork(), "closed shard must return false for HasMaintenanceWork")
	})

	t.Run("RealPendingRunIdxDeletesEligibility", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9107))
		coldFS := sim.NewSimFS(sim.NewRand(9117))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		rawCold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = rawCold.Close() }()
		cold := &eligCountingColdStore{ColdQueueStore: rawCold}
		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}

		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:          15,
			VShard:           15,
			WAL:              w,
			Cold:             cold,
			ColdIndex:        idx,
			Clock:            clk,
			AutoPersistInWAL: true,
			MaxKHot:          2,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		tbl := sh.Table()
		nowMS := clk.NowMS()
		ptr := makeColdRunPtr(9107, 1)
		gid := makeColdRunGID(nowMS, 1501)

		// Enqueue & arm an FOE run whose job is delayed in the future so
		// FlushAndCheckpoint spills it to cold wheel and evicts the run to ColdIndex.
		enqueueAndArmFOERun(t, ctx, tbl, ptr, "cold-run-item", gid, nowMS, nowMS+120_000, false, [16]byte{})
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), tbl.evictedRunCount.Load(), "precondition: cold run must be evicted via FlushAndCheckpoint")

		// CancelPointer hydrates the evicted run via real transitions, queuing
		// a real pendingRunIdxDeletes batch at a staged epoch (> committedSpillEpoch).
		require.NoError(t, tbl.CancelPointer(ctx, ptr))
		// Claim + ack the resulting finalize job so the table itself is empty.
		finPtr := queue.FinalizePointer(ptr.Scope)
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 30_000})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
		}))
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}))
		require.Positive(t, tbl.pendingRunIdxDeleteMinEpoch.Load(), "precondition: hydration must queue pendingRunIdxDeletes")

		// Fail DeleteRunKeys once during checkpoint cut so the checkpoint raises
		// committedSpillEpoch >= pendingRunIdxDeleteMinEpoch while leaving the
		// drainable batch queued for MaintainCold.
		idx.failDeleteRunKeys.Store(1)
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)

		// Advance clock past tombstone TTL and cut one more clean checkpoint
		// with DeleteRunKeys still failing once so cold data blocks and
		// tombstones are recycled, leaving ONLY drainable pendingRunIdxDeletes.
		idx.failDeleteRunKeys.Store(1)
		_, err = sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.Positive(t, tbl.pendingRunIdxDeleteMinEpoch.Load(), "precondition: pendingRunIdxDeletes must remain queued after transient DeleteRunKeys error")
		require.LessOrEqual(t, tbl.pendingRunIdxDeleteMinEpoch.Load(), tbl.committedSpillEpoch.Load(), "precondition: batch must now be drainable")

		idx.reads.Store(0)
		cold.statsCalls.Store(0)
		require.True(t, tbl.HasMaintenanceWork(), "drainable pendingRunIdxDeletes must keep maintenance scheduled")
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load())
		require.Zero(t, cold.statsCalls.Load())

		// Allow DeleteRunKeys to succeed; MaintainCold drains pendingRunIdxDeletes.
		idx.failDeleteRunKeys.Store(0)
		for range 8 {
			_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
			require.NoError(t, err)
			if tbl.pendingRunIdxDeleteMinEpoch.Load() == 0 {
				break
			}
		}
		require.Zero(t, tbl.pendingRunIdxDeleteMinEpoch.Load(), "MaintainCold must drain pendingRunIdxDeletes")
	})

	t.Run("RealMaterializablePendingFinalizesEligibility", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9108))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		idx := &eligCountingColdIndex{ColdIndex: NewMemColdIndex()}
		slotBytes := finalizeArenaAllocBytes()
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:              16,
			VShard:               16,
			WAL:                  w,
			ColdIndex:            idx,
			Clock:                clk,
			AutoPersistInWAL:     true,
			FinalizePoolMaxBytes: 1 * slotBytes,
		})
		require.NoError(t, err)
		defer func() { _ = sh.Close() }()

		// Seed bloom filters so baseline is completely idle.
		_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
		require.NoError(t, err)
		require.False(t, sh.HasMaintenanceWork())

		tbl := sh.Table()
		nowMS := clk.NowMS()
		ptr1 := makeColdRunPtr(9108, 1)
		ptr2 := makeColdRunPtr(9108, 2)
		finPtr := queue.FinalizePointer(ptr1.Scope)

		// Arm & cancel FOE run 1 -> fills the 1-slot finalize pool.
		enqueueAndArmFOERun(t, ctx, tbl, ptr1, "fin-job-1", makeColdRunGID(nowMS, 1), nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, ptr1))
		// Arm & cancel FOE run 2 -> finalize pool full, so run 2 genuinely parks
		// in pendingFinalizes (zero internal field poking).
		enqueueAndArmFOERun(t, ctx, tbl, ptr2, "fin-job-2", makeColdRunGID(nowMS, 2), nowMS, nowMS+60_000, false, [16]byte{})
		require.NoError(t, tbl.CancelPointer(ctx, ptr2))
		require.False(t, tbl.HasMaterializablePendingFinalizes(), "pool is full so pending finalize is not yet materializable")

		// Grow finalize pool budget dynamically -> headroom opens while run 2
		// is still queued in pendingFinalizes, so MaintainCold must materialize it.
		sh.SetFinalizePoolMaxBytes(2 * slotBytes)

		idx.reads.Store(0)
		require.True(t, tbl.HasMaterializablePendingFinalizes())
		require.True(t, tbl.HasMaintenanceWork(), "materializable pending finalizes must keep maintenance scheduled")
		require.True(t, sh.HasMaintenanceWork())
		require.Zero(t, idx.reads.Load())

		// MaintainCold materializes the pending finalize job cleanly.
		_, err = sh.MaintainCold(ctx, clk.NowMS(), 0)
		require.NoError(t, err)
		require.False(t, tbl.HasMaterializablePendingFinalizes(), "MaintainCold must materialize pending finalize")

		// Drain both finalize jobs so cleanup is tidy.
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 2, LeaseTTLMS: 30_000})
		require.NoError(t, err)
		require.Len(t, cl.Items, 2)
	})

	t.Run("ReadyHubLockFreeHasDeferralsConsistency", func(t *testing.T) {
		hub := NewReadyHub(clk, 64, 4)
		defer hub.Close()

		assertHasDeferralsLockFree := func(want bool, stage string) {
			t.Helper()
			require.NoError(t, hub.VerifyInvariants())
			// Call HasDeferrals while holding hub.mu to prove it is lock-free.
			hub.mu.Lock()
			got := hub.HasDeferrals()
			hub.mu.Unlock()
			require.Equal(t, want, got, stage)
		}

		assertHasDeferralsLockFree(false, "fresh hub")

		ptr1 := makePtr(1, 1, 1701)
		ptr2 := makePtr(1, 1, 1702)
		nowMS := clk.NowMS()
		hub.OnPointerReady(ptr1, nowMS, 1)
		hub.OnPointerReady(ptr2, nowMS, 1)
		assertHasDeferralsLockFree(false, "ready but not deferred")

		hub.DeferTransient(ptr1, nowMS+5_000)
		assertHasDeferralsLockFree(true, "after first DeferTransient")

		// Updating an existing deferral must keep count accurate.
		hub.DeferTransient(ptr1, nowMS+10_000)
		assertHasDeferralsLockFree(true, "after updating existing deferral")

		hub.DeferTransient(ptr2, nowMS+15_000)
		assertHasDeferralsLockFree(true, "after second DeferTransient")

		// Expire first deferral only -> still true.
		hub.ReleaseExpiredDeferrals(nowMS + 10_000)
		assertHasDeferralsLockFree(true, "after expiring 1 of 2 deferrals")

		// Expire second deferral -> false.
		hub.ReleaseExpiredDeferrals(nowMS + 15_000)
		assertHasDeferralsLockFree(false, "after expiring all deferrals")

		// Defer again then SyncReady (clear) -> false.
		hub.DeferTransient(ptr1, nowMS+20_000)
		assertHasDeferralsLockFree(true, "before SyncReady")
		hub.SyncReady(nil)
		assertHasDeferralsLockFree(false, "after SyncReady clear")

		// Defer again then Close -> false.
		hub.OnPointerReady(ptr1, nowMS, 1)
		hub.DeferTransient(ptr1, nowMS+25_000)
		assertHasDeferralsLockFree(true, "before Close")
		hub.Close()
		require.False(t, hub.HasDeferrals(), "closed hub must return false")
	})

	t.Run("ClaimWorkReplayCacheOnNonEmptyCallbackFiresOffLock", func(t *testing.T) {
		cache := NewClaimWorkReplayCache(16)
		var calls atomic.Int64
		cache.SetOnNonEmpty(func() {
			// Acquiring cache.mu inside callback proves it is invoked strictly off-lock.
			cache.mu.Lock()
			cache.mu.Unlock()
			calls.Add(1)
		})

		nowMS := clk.NowMS()
		resp := queue.ClaimWorkResp{
			Items: []queue.ClaimedItem{{ItemID: []byte("item-1")}},
		}
		k1 := ClaimWorkNonceKey{OwnerID: [16]byte{1}, Seq: 1}
		k2 := ClaimWorkNonceKey{OwnerID: [16]byte{1}, Seq: 2}

		// Empty -> non-empty fires callback once.
		require.True(t, cache.RecordIfGen(cache.Gen(), k1, resp, nowMS+10_000, nowMS))
		require.Equal(t, int64(1), calls.Load())

		// Non-empty -> non-empty does NOT re-fire.
		cache.Record(k2, resp, nowMS+10_000, nowMS)
		require.Equal(t, int64(1), calls.Load())

		// Prune all expired entries -> empty; next insert fires again.
		pruned := cache.PruneExpired(nowMS + 10_000)
		require.Equal(t, 2, pruned)
		require.Equal(t, 0, cache.Len())

		cache.Record(k1, resp, nowMS+20_000, nowMS+10_000)
		require.Equal(t, int64(2), calls.Load())
	})
}
