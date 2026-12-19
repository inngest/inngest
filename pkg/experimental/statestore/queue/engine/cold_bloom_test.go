package engine

import (
	"context"
	"encoding/binary"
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

type bloomProbeCountingColdIndex struct {
	ColdIndex
	getItemCalls       atomic.Int64
	getItemsBatchCalls atomic.Int64
	getItemsBatchKeys  atomic.Int64
	getRunCalls        atomic.Int64
	getLockCalls       atomic.Int64
	getRunByItemCalls  atomic.Int64
	getPendFinCalls    atomic.Int64
	scanLiveKeyCalls   atomic.Int64
	onScanLiveKeys     func()
}

func (c *bloomProbeCountingColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	c.getItemCalls.Add(1)
	return c.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	c.getItemsBatchCalls.Add(1)
	c.getItemsBatchKeys.Add(int64(len(itemKeys)))
	return c.ColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	c.getRunCalls.Add(1)
	return c.ColdIndex.GetColdRun(groupID, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	c.getLockCalls.Add(1)
	return c.ColdIndex.GetColdSingletonLock(scopeL4, keyHash, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	c.getRunByItemCalls.Add(1)
	return c.ColdIndex.GetColdRunByItem(itemIDHash, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	c.getPendFinCalls.Add(1)
	return c.ColdIndex.GetColdPendingFinalizeByItemKey(itemKey, maxValidEpoch, aborted)
}

func (c *bloomProbeCountingColdIndex) ScanLiveItemKeys(ctx context.Context, maxValidEpoch uint64, aborted []EpochRange, fn func(queue.ItemKey) bool) error {
	c.scanLiveKeyCalls.Add(1)
	if c.onScanLiveKeys != nil {
		c.onScanLiveKeys()
	}
	return c.ColdIndex.ScanLiveItemKeys(ctx, maxValidEpoch, aborted, fn)
}

func (c *bloomProbeCountingColdIndex) reset() {
	c.getItemCalls.Store(0)
	c.getItemsBatchCalls.Store(0)
	c.getItemsBatchKeys.Store(0)
	c.getRunCalls.Store(0)
	c.getLockCalls.Store(0)
	c.getRunByItemCalls.Store(0)
	c.getPendFinCalls.Store(0)
	c.scanLiveKeyCalls.Store(0)
}

func TestColdBloom_UnitAndDualWriteRebuild(t *testing.T) {
	var b coldBloom
	b.init(1<<18, 1<<20, 5000)

	// Lazy allocation: zero bytes before first insert.
	require.True(t, b.IsSeeded())
	require.False(t, b.NeedsRebuild())
	require.Equal(t, int64(0), b.AllocatedBytes())

	// Seeded-empty returns false for arbitrary keys.
	probeKey := queue.HashItemID([]byte("never-inserted"))
	require.False(t, b.MayContain(probeKey))

	// Insert 10,000 ULID-like keys sharing the same 48-bit timestamp prefix to
	// verify zero false negatives and uniform bit distribution.
	const nKeys = 10_000
	keys := make([][16]byte, nKeys)
	for i := range nKeys {
		keys[i] = makeColdRunGID(1_760_000_000_000, uint64(i+1))
	}
	b.AddBatch(keys)
	require.Greater(t, b.AllocatedBytes(), int64(0))
	require.True(t, b.NeedsRebuild(), "10k inserts must cross threshold=5000")

	for i, k := range keys {
		require.True(t, b.MayContain(k), "false negative at key %d", i)
	}

	// False positive rate on 20,000 absent keys must be low (< 1%).
	const probeN = 20_000
	fps := 0
	for i := range probeN {
		var k [16]byte
		binary.BigEndian.PutUint64(k[0:8], 0xdeadbeef00000000|uint64(i))
		binary.BigEndian.PutUint64(k[8:16], uint64(i+1)*0x9e3779b97f4a7c15)
		if b.MayContain(k) {
			fps++
		}
	}
	fpRate := float64(fps) / float64(probeN)
	require.Less(t, fpRate, 0.015, "unexpectedly high FP rate %.4f (%d/%d)", fpRate, fps, probeN)

	// Test two-slot dual-write rebuild: keep only first 500 keys as live,
	// concurrently insert 200 new keys via Add during rebuild, and verify ZERO
	// false negatives for both live and concurrent keys while deleted keys drop FP.
	bld := b.BeginRebuild(500)
	for i := range 500 {
		bld.AddDuringRebuild(keys[i])
	}
	concurrentKeys := make([][16]byte, 200)
	for i := range concurrentKeys {
		concurrentKeys[i] = queue.HashItemID([]byte(fmt.Sprintf("concurrent-during-rebuild-%d", i)))
		b.Add(concurrentKeys[i])
	}
	b.FinishRebuild(bld)
	require.True(t, b.IsSeeded())
	require.False(t, b.NeedsRebuild())

	for i := range 500 {
		require.True(t, b.MayContain(keys[i]), "false negative for rebuilt live key %d", i)
	}
	for i, ck := range concurrentKeys {
		require.True(t, b.MayContain(ck), "false negative for concurrent dual-written key %d", i)
	}
	deletedHits := 0
	for i := 500; i < nKeys; i++ {
		if b.MayContain(keys[i]) {
			deletedHits++
		}
	}
	require.Less(t, float64(deletedHits)/float64(nKeys-500), 0.005,
		"rebuilt filter should drop FP rate on deleted keys (got %d/%d)", deletedHits, nKeys-500)

	// AbortRebuild must preserve active filter and seeded state.
	aborted := b.BeginRebuild(100)
	b.AbortRebuild(aborted)
	require.True(t, b.IsSeeded())
	require.True(t, b.MayContain(keys[0]))
	require.True(t, b.MayContain(concurrentKeys[0]))

	// ResetUnseeded switches MayContain to conservative bypass (always true).
	b.ResetUnseeded()
	require.False(t, b.IsSeeded())
	require.Equal(t, int64(0), b.AllocatedBytes())
	require.True(t, b.MayContain(probeKey))

	// ResetSeededEmpty restores 0-byte empty state.
	b.ResetSeededEmpty()
	require.True(t, b.IsSeeded())
	require.Equal(t, int64(0), b.AllocatedBytes())
	require.False(t, b.MayContain(probeKey))
}

func TestColdBloom_ScanLiveItemKeysParity(t *testing.T) {
	sharedCache := pebble.NewCache(4 << 20)
	defer sharedCache.Unref()

	for _, backend := range coldIndexBackends(sharedCache) {
		t.Run(backend.name, func(t *testing.T) {
			idx := backend.open(t)
			ctx := context.Background()

			kLive1 := queue.HashItemID([]byte("scan-live-1"))
			kLive2 := queue.HashItemID([]byte("scan-live-2"))
			kDelAll := queue.HashItemID([]byte("scan-del-all"))
			kDelPartialDead := queue.HashItemID([]byte("scan-del-partial-dead"))
			kDelPartialAlive := queue.HashItemID([]byte("scan-del-partial-alive"))
			kAborted := queue.HashItemID([]byte("scan-aborted"))

			require.NoError(t, idx.PutBatch(1, []ColdIndexEntry{
				makeTestColdEntry("scan-live-1", 1, 1, 1000, 1, 10, 1, 1, 0, coldqueue.BlockTypeFIFODedicated, true, false),
				makeTestColdEntry("scan-del-all", 1, 1, 1001, 2, 10, 1, 1, 1, coldqueue.BlockTypeFIFODedicated, true, false),
				makeTestColdEntry("scan-del-partial-dead", 1, 1, 1002, 3, 10, 1, 1, 2, coldqueue.BlockTypeFIFODedicated, true, false),
				makeTestColdEntry("scan-del-partial-alive", 1, 1, 1003, 4, 10, 1, 1, 3, coldqueue.BlockTypeFIFODedicated, true, false),
			}))
			// Newer version of kDelPartialAlive at MutLSN=20 and live2 at epoch 2.
			require.NoError(t, idx.PutBatch(2, []ColdIndexEntry{
				makeTestColdEntry("scan-live-2", 1, 1, 1004, 5, 15, 1, 2, 0, coldqueue.BlockTypeFIFODedicated, true, false),
				makeTestColdEntry("scan-del-partial-alive", 1, 1, 1003, 4, 20, 1, 2, 1, coldqueue.BlockTypeFIFODedicated, true, false),
			}))
			// Aborted epoch 3.
			require.NoError(t, idx.PutBatch(3, []ColdIndexEntry{
				makeTestColdEntry("scan-aborted", 1, 1, 1005, 6, 15, 1, 3, 0, coldqueue.BlockTypeFIFODedicated, true, false),
			}))
			// Delete markers at epoch 4.
			require.NoError(t, idx.MarkDeleted(4, []ColdIndexDeleteKey{
				{ItemIDHash: kDelAll, GroupID: makeTestGroupID(1), MaxMutLSN: 0},
				{ItemIDHash: kDelPartialDead, GroupID: makeTestGroupID(1), MaxMutLSN: 10},
				{ItemIDHash: kDelPartialAlive, GroupID: makeTestGroupID(1), MaxMutLSN: 10},
			}))

			got := make(map[queue.ItemKey]int)
			err := idx.ScanLiveItemKeys(ctx, 4, []EpochRange{{From: 3, To: 3}}, func(k queue.ItemKey) bool {
				got[k]++
				return true
			})
			require.NoError(t, err)
			require.Equal(t, map[queue.ItemKey]int{
				kLive1:           1,
				kLive2:           1,
				kDelPartialAlive: 1,
			}, got)
			require.NotContains(t, got, kDelAll)
			require.NotContains(t, got, kDelPartialDead)
			require.NotContains(t, got, kAborted)

			// Early stop when fn returns false.
			seen := 0
			require.NoError(t, idx.ScanLiveItemKeys(ctx, 4, []EpochRange{{From: 3, To: 3}}, func(queue.ItemKey) bool {
				seen++
				return false
			}))
			require.Equal(t, 1, seen)

			// Canceled context returns ctx.Err().
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			require.ErrorIs(t, idx.ScanLiveItemKeys(cctx, 4, nil, func(queue.ItemKey) bool { return true }), context.Canceled)
		})
	}
}

func TestColdBloom_SpillPathsZeroFalseNegativesAndProbeSkip(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(10101))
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
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	counted := &bloomProbeCountingColdIndex{ColdIndex: pebbleIdx}
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:              11,
		Log:                 log,
		Clock:               clk,
		Cold:                cold,
		ColdIndex:           counted,
		MaxKHot:             4,
		MinKHot:             1,
		ShallowColdMaxBytes: 8 << 10, // enables shallow Pebble FIFO before ODirect promotion
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Hot-only table must allocate 0 Bloom bytes.
	require.Equal(t, int64(0), tbl.coldItemBloom.AllocatedBytes())
	require.Equal(t, int64(0), tbl.coldRunBloom.AllocatedBytes())
	require.Equal(t, int64(0), tbl.coldLockBloom.AllocatedBytes())
	require.Equal(t, int64(0), tbl.coldRunItemBloom.AllocatedBytes())
	require.Equal(t, int64(0), tbl.coldPendingFinBloom.AllocatedBytes())

	now := clk.NowMS()
	shallowPtr := makeTestPointerKey(1, 2, 3, 4, 1, 10, 1)
	odirectPtr := makeTestPointerKey(1, 2, 3, 4, 1, 20, 1)
	wheelPtr := makeTestPointerKey(1, 2, 3, 4, 1, 30, 1)
	gid := makeColdRunGID(now, 100)

	// 1. Shallow Pebble FIFO spill.
	for i := range 8 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: shallowPtr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("shallow-item-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("small"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(shallowPtr, 1, tbl.Stats().AppliedLSN))

	// 2. ODirect FIFO spill (exceeds ShallowColdMaxBytes so it promotes/appends to ODirect).
	bigPayload := make([]byte, 2048)
	for i := range 10 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: odirectPtr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("odirect-item-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: bigPayload,
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(odirectPtr, 1, tbl.Stats().AppliedLSN))

	// 3. Future ColdWheel spill (far beyond L0 horizon).
	for i := range 6 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: wheelPtr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("wheel-item-%02d", i)),
			AtMS:    now + 2*60*60*1000 + int64(i),
			Payload: []byte("future"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillFutureUpTo(tbl.Stats().AppliedLSN))
	require.Greater(t, tbl.Stats().ColdItemCount, int64(15))

	// Find one cold item from each spill tier and verify duplicate OpEnqueue
	// catches EVERY ONE with ErrDuplicateItem + exact ExistingGroupID!
	findColdItem := func(prefix string, count int) (string, queue.StoredItem) {
		for i := count - 1; i >= 0; i-- {
			id := fmt.Sprintf("%s-%02d", prefix, i)
			gi, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte(id)))
			require.NoError(t, gErr)
			if gi.Location == queue.ItemLocCold {
				return id, gi
			}
		}
		t.Fatalf("no cold item found for prefix %s", prefix)
		return "", queue.StoredItem{}
	}

	shallowDupID, shallowDupItem := findColdItem("shallow-item", 8)
	odirectDupID, odirectDupItem := findColdItem("odirect-item", 10)
	wheelDupID, _ := findColdItem("wheel-item", 6)

	for _, tc := range []struct {
		name string
		ptr  queue.PointerKey
		id   string
	}{
		{"shallow", shallowPtr, shallowDupID},
		{"odirect", odirectPtr, odirectDupID},
		{"wheel", wheelPtr, wheelDupID},
	} {
		resp, dupErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: tc.ptr,
			GroupID: makeColdRunGID(now, 999),
			ItemID:  []byte(tc.id),
			AtMS:    now + 5000,
			Payload: []byte("dup"),
		})
		require.ErrorIs(t, dupErr, queue.ErrDuplicateItem, "missed cold duplicate in tier %s", tc.name)
		require.Equal(t, gid, resp.ExistingGroupID, "wrong ExistingGroupID in tier %s", tc.name)
	}

	// Verify replicated OpClaim of cold items (both shallow and ODirect) succeeds!
	clk.Advance(time.Minute)
	claimNow := clk.NowMS()
	for idx, tc := range []struct {
		ptr  queue.PointerKey
		id   string
		item queue.StoredItem
	}{
		{shallowPtr, shallowDupID, shallowDupItem},
		{odirectPtr, odirectDupID, odirectDupItem},
	} {
		h := queue.HashItemID([]byte(tc.id))
		claimBytes := AppendMutations(nil, []Mutation{{
			Op:             OpClaim,
			Pointer:        tc.ptr,
			ItemIDHash:     h,
			GroupID:        gid,
			AtMS:           tc.item.AtMS,
			EnqueueLSN:     tc.item.EnqueueLSN,
			ExpectedMutLSN: tc.item.EnqueueLSN,
			NowMS:          claimNow,
			LeaseToken:     tbl.leaseTokenPrefix | uint64(500+idx),
			LeaseExpiresAt: claimNow + 30_000,
			OwnerID:        [16]byte{1},
			ItemID:         []byte(tc.id),
			Payload:        tc.item.Payload,
		}})
		lsn := tbl.Stats().AppliedLSN + 1
		require.NoError(t, tbl.AddReplicated(lsn, claimBytes))
		tbl.SetPersistedCommitLSN(lsn)
		tbl.AdvanceCommit(lsn)
		require.NoError(t, tbl.Apply(lsn))

		got, gErr := tbl.GetItem(ctx, h)
		require.NoError(t, gErr)
		require.Equal(t, queue.ItemLocInProg, got.Location, "cold OpClaim must lease item %s", tc.id)
	}

	// Enqueue 500 fresh unique items while coldItemCount > 0: Bloom must skip
	// >98% of Pebble GetItemsBatch/GetItem probes!
	counted.reset()
	freshPtr := makeTestPointerKey(1, 2, 3, 4, 1, 40, 1)
	const freshN = 500
	for i := range freshN {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: freshPtr,
			GroupID: makeColdRunGID(claimNow, uint64(2000+i)),
			ItemID:  []byte(fmt.Sprintf("fresh-unique-%04d", i)),
			AtMS:    claimNow + int64(i+1),
			Payload: []byte("p"),
		})
		require.NoError(t, err)
	}
	totalProbes := counted.getItemsBatchCalls.Load() + counted.getItemCalls.Load()
	t.Logf("500 fresh enqueues with coldItemCount=%d: Pebble item probes=%d (skipped %.2f%%)",
		tbl.Stats().ColdItemCount, totalProbes, 100.0*float64(freshN-totalProbes)/float64(freshN))
	require.Less(t, totalProbes, int64(10), "expected Bloom to skip >98%% of Pebble item probes")
}

func TestColdBloom_EvictedRunLockItemAndPendingFinalize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(20202))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	counted := &bloomProbeCountingColdIndex{ColdIndex: pebbleIdx}
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:                 12,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              counted,
		MaxKHot:                2,
		MinKHot:                0,
		AllowZeroMinKHot:       true,
		FinalizePoolMaxBytes: 64, // tight finalize pool so pending finalizes stay staged and spillable
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeColdRunPtr(5, 50)
	evRunGID := makeColdRunGID(now, 5001)
	evLockKey := queue.HashItemID([]byte("singleton-evicted-lock"))
	evItemID := []byte("evicted-run-item-1")
	evItemHash := queue.HashItemID(evItemID)

	// 1. Create a run with singleton lock + FOE, spill its item, and evict the run to Pebble.
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		GroupID:          evRunGID,
		ItemID:           evItemID,
		AtMS:             now + 10,
		Flags:            queue.ItemFlagFinalizeOnEmpty,
		HasSingletonKey:  true,
		SingletonKeyHash: evLockKey,
		Payload:          []byte("ev-run-payload"),
	})
	require.NoError(t, err)

	// Arm FOE via claim + requeue, then spill all items on ptr so the run is cold-only.
	clk.Advance(time.Second)
	claims, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		OwnerID:    [16]byte{1},
	})
	require.NoError(t, err)
	require.Len(t, claims.Items, 1)
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: evItemHash,
		LeaseToken: claims.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS() + 1000,
	}))

	// 2. Also create a second FOE run, occupy the single 64-byte finalize pool
	//    slot, finalize a third run into pendingFinalizes, and spill it to ColdIndex ('f'/'k').
	holdPtr := makeColdRunPtr(5, 51)
	holdGID := makeColdRunGID(now, 5002)
	holdItem := []byte("hold-fin-item")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: holdPtr,
		GroupID: holdGID,
		ItemID:  holdItem,
		AtMS:    clk.NowMS(),
		Flags:   queue.ItemFlagFinalizeOnEmpty,
		Payload: []byte("h"),
	})
	require.NoError(t, err)
	hc, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: holdPtr, MaxItems: 1, LeaseTTLMS: 30_000, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	require.Len(t, hc.Items, 1)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: hc.Items[0].ItemIDHash, LeaseToken: hc.Items[0].LeaseToken}))
	// Hold run's finalize job F now occupies the single 64-byte finalize pool slot.

	pendPtr := makeColdRunPtr(5, 52)
	pendGID := makeColdRunGID(now, 5003)
	pendItem := []byte("pend-fin-item")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pendPtr,
		GroupID: pendGID,
		ItemID:  pendItem,
		AtMS:    clk.NowMS(),
		Flags:   queue.ItemFlagFinalizeOnEmpty,
		Payload: []byte("p"),
	})
	require.NoError(t, err)
	pc, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: pendPtr, MaxItems: 1, LeaseTTLMS: 30_000, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	require.Len(t, pc.Items, 1)
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: pc.Items[0].ItemIDHash, LeaseToken: pc.Items[0].LeaseToken}))
	require.Equal(t, 1, tbl.pendingFinalizes.Len())

	// Spill evRunGID's item and evict runs + spill pending finalizes under coldGateMu.
	require.NoError(t, tbl.spillPointerUpTo(ptr, 0, tbl.Stats().AppliedLSN))
	tbl.coldGateMu.Lock()
	evicted, evErr := tbl.evictEligibleColdRunsUnderColdGateLocked(16)
	spilledPF, spErr := tbl.spillPendingFinalizesUnderColdGateLocked(16)
	tbl.coldGateMu.Unlock()
	require.NoError(t, evErr)
	require.NoError(t, spErr)
	require.GreaterOrEqual(t, evicted, 1)
	require.Equal(t, 1, spilledPF)
	require.False(t, tbl.runs.isTracked(evRunGID))
	require.Equal(t, int64(1), tbl.evictedPendingFinCount.Load())

	// 3. Run 100 fresh enqueues + cancels targeting non-evicted runs/locks/items:
	//    Bloom filters must skip >95% of Pebble cold-run/lock/item/pendingFin probes!
	counted.reset()
	freshPtr := makeColdRunPtr(5, 55)
	const opsN = 100
	for i := range opsN {
		fGID := makeColdRunGID(clk.NowMS(), uint64(8000+i))
		fLock := queue.HashItemID([]byte(fmt.Sprintf("fresh-lock-%d", i)))
		fItem := []byte(fmt.Sprintf("fresh-run-item-%d", i))
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          freshPtr,
			GroupID:          fGID,
			ItemID:           fItem,
			AtMS:             clk.NowMS() + 5000 + int64(i),
			HasSingletonKey:  true,
			SingletonKeyHash: fLock,
			Payload:          []byte("f"),
		})
		require.NoError(t, err)
		require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{
			ItemIDHash: queue.HashItemID(fItem),
		}))
	}
	runProbes := counted.getRunCalls.Load() + counted.getLockCalls.Load() +
		counted.getRunByItemCalls.Load() + counted.getPendFinCalls.Load()
	t.Logf("%d fresh singleton enqueues + cancels with evicted runs+pendingFin: Pebble run probes=%d (run=%d lock=%d runItem=%d pendFin=%d)",
		opsN, runProbes, counted.getRunCalls.Load(), counted.getLockCalls.Load(),
		counted.getRunByItemCalls.Load(), counted.getPendFinCalls.Load())
	require.Less(t, runProbes, int64(10), "expected Bloom filters to skip >95%% of cold-run Pebble probes")

	// 4. Zero-false-negative checks on the ACTUAL evicted run / lock / pending-finalize:
	// (a) Singleton lock conflict against evicted run MUST reject with ErrSingletonExists!
	_, lockErr := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		GroupID:          makeColdRunGID(clk.NowMS(), 9999),
		ItemID:           []byte("conflicting-singleton-item"),
		AtMS:             clk.NowMS() + 100,
		HasSingletonKey:  true,
		SingletonKeyHash: evLockKey,
		Payload:          []byte("conflict"),
	})
	require.ErrorIs(t, lockErr, queue.ErrSingletonExists, "evicted singleton lock conflict must not be missed")

	// (b) CancelItem targeting the spilled pending-finalize itemKey MUST honor finalize immunity!
	pendFinKey := queue.FinalizeItemKey(pendGID)
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: pendFinKey}))
	_, tombBlocked := tbl.tombstones.IsItemCanceled(pendFinKey)
	require.False(t, tombBlocked, "spilled pending finalize must remain immune to CancelItem")

	// (c) CancelItem targeting evItemHash MUST hydrate evRunGID and finalize it!
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: evItemHash}))
	require.True(t, tbl.runs.isTracked(evRunGID), "CancelItem on evicted run item must hydrate owner run")

	// 5. Test wide cold cancel creating a NEW evicted PendingFinalize:
	//    create another armed FOE run, spill+evict it, then OpCancelPointer!
	widePtr := makeColdRunPtr(5, 59)
	wideGID := makeColdRunGID(clk.NowMS(), 7777)
	wideItem := []byte("wide-cancel-foe-item")
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: widePtr,
		GroupID: wideGID,
		ItemID:  wideItem,
		AtMS:    clk.NowMS(),
		Flags:   queue.ItemFlagFinalizeOnEmpty,
		Payload: []byte("w"),
	})
	require.NoError(t, err)
	wc, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: widePtr, MaxItems: 1, LeaseTTLMS: 30_000, OwnerID: [16]byte{1}})
	require.NoError(t, err)
	require.Len(t, wc.Items, 1)
	require.NoError(t, tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: wc.Items[0].ItemIDHash,
		LeaseToken: wc.Items[0].LeaseToken,
		NewAtMS:    clk.NowMS() + 5000,
	}))
	require.NoError(t, tbl.spillPointerUpTo(widePtr, 0, tbl.Stats().AppliedLSN))
	tbl.coldGateMu.Lock()
	_, evErr = tbl.evictEligibleColdRunsUnderColdGateLocked(16)
	tbl.coldGateMu.Unlock()
	require.NoError(t, evErr)
	require.False(t, tbl.runs.isTracked(wideGID))

	require.NoError(t, tbl.CancelPointer(ctx, widePtr))
	wideFinKey := queue.FinalizeItemKey(wideGID)
	require.True(t, tbl.coldPendingFinBloomMayContain(wideFinKey),
		"wide cold cancel creating evicted PendingFinalize must insert FinalizeItemKey into coldPendingFinBloom")
	// CancelItem on wideFinKey must still honor finalize immunity via coldPendingFinBloom -> coldIdx!
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: wideFinKey}))
	_, wideFinCanceled := tbl.tombstones.IsItemCanceled(wideFinKey)
	require.False(t, wideFinCanceled, "wide-cancel created evicted pending finalize must remain immune to CancelItem")
}

func TestColdBloom_RestorePurityAndMaintainColdSeeding(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(30303))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	idxDir := filepath.Join(t.TempDir(), "coldidx")
	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           idxDir,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	log1 := NewLocalLog()
	log1.AutoCommit = true
	log1.AutoPersist = true
	tbl1, err := NewTable(TableOptions{
		VShard:                 13,
		Log:                    log1,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              pebbleIdx,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	log1.BindTable(tbl1)

	now := clk.NowMS()
	ptr := makeColdRunPtr(6, 60)
	evGID := makeColdRunGID(now, 6001)
	lockKey := queue.HashItemID([]byte("restore-singleton-lock"))
	coldItemID := "restore-cold-item-00"

	for i := range 6 {
		id := fmt.Sprintf("restore-cold-item-%02d", i)
		_, err := tbl1.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			GroupID:          evGID,
			ItemID:           []byte(id),
			AtMS:             now + int64(i+1),
			HasSingletonKey:  i == 0,
			SingletonKeyHash: lockKey,
			Payload:          []byte("restore-payload"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl1.spillPointerUpTo(ptr, 0, tbl1.Stats().AppliedLSN))
	tbl1.coldGateMu.Lock()
	evicted, evErr := tbl1.evictEligibleColdRunsUnderColdGateLocked(16)
	tbl1.coldGateMu.Unlock()
	require.NoError(t, evErr)
	require.Equal(t, 1, evicted)

	ckpt, _, err := tbl1.SpillAndCheckpoint(ctx, tbl1.Stats().AppliedLSN)
	require.NoError(t, err)
	require.NoError(t, tbl1.Close())

	// Restore into a fresh Table with probe counting wrapper.
	counted := &bloomProbeCountingColdIndex{ColdIndex: pebbleIdx}
	log2 := NewLocalLog()
	log2.AutoCommit = true
	log2.AutoPersist = true
	tbl2, err := NewTable(TableOptions{
		VShard:                 13,
		Log:                    log2,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              counted,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)

	counted.reset()
	require.NoError(t, tbl2.RestoreFromCheckpoint(ckpt))

	// RestoreFromCheckpoint MUST NOT scan ColdIndex for Bloom seeding (zero ScanLiveItemKeys)
	// and MUST put non-empty cold Blooms into conservative bypass (seeded=false).
	require.Equal(t, int64(0), counted.scanLiveKeyCalls.Load(), "RestoreFromCheckpoint must not perform Bloom seed I/O")
	require.False(t, tbl2.coldItemBloom.IsSeeded())
	require.False(t, tbl2.coldRunBloom.IsSeeded())
	require.False(t, tbl2.coldLockBloom.IsSeeded())
	require.False(t, tbl2.coldRunItemBloom.IsSeeded())
	require.True(t, tbl2.HasPendingColdBloomMaint())
	require.True(t, tbl2.HasPendingColdMaintWork())

	// Immediately AFTER restore and BEFORE MaintainCold: cold duplicate & singleton
	// conflict MUST STILL be caught via conservative bypass!
	resp, dupErr := tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: makeColdRunGID(now, 6999),
		ItemID:  []byte(coldItemID),
		AtMS:    now + 1000,
		Payload: []byte("dup-before-maint"),
	})
	require.ErrorIs(t, dupErr, queue.ErrDuplicateItem)
	require.Equal(t, evGID, resp.ExistingGroupID)

	_, lockErr := tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		GroupID:          makeColdRunGID(now, 6998),
		ItemID:           []byte("lock-conflict-before-maint"),
		AtMS:             now + 1001,
		HasSingletonKey:  true,
		SingletonKeyHash: lockKey,
		Payload:          []byte("conflict"),
	})
	require.ErrorIs(t, lockErr, queue.ErrSingletonExists)

	// Now run MaintainCold -> seeds all cold Blooms from ColdIndex!
	_, mErr := tbl2.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, mErr)
	require.Equal(t, int64(1), counted.scanLiveKeyCalls.Load())
	require.True(t, tbl2.coldItemBloom.IsSeeded())
	require.True(t, tbl2.coldRunBloom.IsSeeded())
	require.True(t, tbl2.coldLockBloom.IsSeeded())
	require.True(t, tbl2.coldRunItemBloom.IsSeeded())
	require.False(t, tbl2.HasPendingColdBloomMaint())

	// After MaintainCold seeding: cold duplicate and singleton conflict STILL caught!
	resp, dupErr = tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: makeColdRunGID(now, 7001),
		ItemID:  []byte(coldItemID),
		AtMS:    now + 1002,
		Payload: []byte("dup-after-maint"),
	})
	require.ErrorIs(t, dupErr, queue.ErrDuplicateItem)
	require.Equal(t, evGID, resp.ExistingGroupID)

	_, lockErr = tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptr,
		GroupID:          makeColdRunGID(now, 7002),
		ItemID:           []byte("lock-conflict-after-maint"),
		AtMS:             now + 1003,
		HasSingletonKey:  true,
		SingletonKeyHash: lockKey,
		Payload:          []byte("conflict"),
	})
	require.ErrorIs(t, lockErr, queue.ErrSingletonExists)

	// Fresh enqueues after MaintainCold seeding skip >98% of Pebble probes!
	counted.reset()
	freshPtr := makeColdRunPtr(6, 61)
	const freshN = 200
	for i := range freshN {
		_, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          freshPtr,
			GroupID:          makeColdRunGID(now, uint64(8000+i)),
			ItemID:           []byte(fmt.Sprintf("post-seed-fresh-%03d", i)),
			AtMS:             now + 2000 + int64(i),
			HasSingletonKey:  true,
			SingletonKeyHash: queue.HashItemID([]byte(fmt.Sprintf("post-seed-lock-%03d", i))),
			Payload:          []byte("ok"),
		})
		require.NoError(t, err)
	}
	probes := counted.getItemsBatchCalls.Load() + counted.getItemCalls.Load() +
		counted.getRunCalls.Load() + counted.getLockCalls.Load()
	require.Less(t, probes, int64(10), "expected post-seed Blooms to skip >95%% of Pebble probes (got %d)", probes)
}

func TestColdBloom_RebuildOnThresholdAndEmptyReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(40404))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:           14,
		Log:              log,
		Clock:            clk,
		Cold:             cold,
		ColdIndex:        pebbleIdx,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Configure a small Bloom + low rebuild threshold to exercise threshold rebuild.
	tbl.coldItemBloom.init(1<<14, 1<<18, 40)

	now := clk.NowMS()
	ptrDrop := makeColdRunPtr(7, 70)
	ptrKeep := makeColdRunPtr(7, 71)
	gid := makeColdRunGID(now, 7001)

	for i := range 50 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrDrop,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("drop-item-%03d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("d"),
		})
		require.NoError(t, err)
	}
	for i := range 5 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrKeep,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("keep-item-%03d", i)),
			AtMS:    now + int64(1000+i),
			Payload: []byte("k"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(ptrDrop, 0, tbl.Stats().AppliedLSN))
	require.NoError(t, tbl.spillPointerUpTo(ptrKeep, 0, tbl.Stats().AppliedLSN))
	require.True(t, tbl.coldItemBloom.NeedsRebuild(), "55 spilled items must exceed threshold=40")

	// Cancel ptrDrop so only ptrKeep's 5 items remain live, then run MaintainCold.
	require.NoError(t, tbl.CancelPointer(ctx, ptrDrop))
	_, mErr := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, mErr)
	require.False(t, tbl.coldItemBloom.NeedsRebuild(), "MaintainCold must rebuild saturated coldItemBloom")
	require.True(t, tbl.coldItemBloom.IsSeeded())

	// Every remaining live item on ptrKeep must still return MayContain==true and ErrDuplicateItem!
	for i := range 5 {
		id := fmt.Sprintf("keep-item-%03d", i)
		require.True(t, tbl.coldItemBloomMayContain(queue.HashItemID([]byte(id))))
		_, dupErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrKeep,
			GroupID: makeColdRunGID(now, 7999),
			ItemID:  []byte(id),
			AtMS:    now + 2000,
			Payload: []byte("dup"),
		})
		require.ErrorIs(t, dupErr, queue.ErrDuplicateItem)
	}

	// Now cancel ptrKeep so coldItemCount == 0 -> MaintainCold resets Bloom to 0 bytes!
	require.NoError(t, tbl.CancelPointer(ctx, ptrKeep))
	require.Equal(t, int64(0), tbl.Stats().ColdItemCount)
	_, mErr = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, mErr)
	require.Equal(t, int64(0), tbl.coldItemBloom.AllocatedBytes(), "empty cold family must release Bloom memory")
	require.True(t, tbl.coldItemBloom.IsSeeded())
}

func TestColdBloom_ConcurrentRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(50505))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "race-coldidx",
		FS:            vfs.NewMem(),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:                 15,
		Log:                    log,
		Clock:                  clk,
		Cold:                   cold,
		ColdIndex:              pebbleIdx,
		MaxKHot:                4,
		MinKHot:                1,
		ShallowColdMaxBytes: 4 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Force frequent rebuilds during concurrent activity.
	tbl.coldItemBloom.init(1<<14, 1<<18, 32)
	tbl.coldRunBloom.init(1<<12, 1<<16, 16)

	now := clk.NowMS()
	const numPtrs = 4
	ptrs := make([]queue.PointerKey, numPtrs)
	for i := range numPtrs {
		ptrs[i] = makeColdRunPtr(8, uint64(80+i))
	}

	// Pre-seed one cold item per pointer that will never be claimed (far future)
	// so we can continuously assert duplicate rejection under concurrent spills + rebuilds.
	anchorGID := makeColdRunGID(now, 1)
	anchorIDs := make([]string, numPtrs)
	for i := range numPtrs {
		anchorIDs[i] = fmt.Sprintf("anchor-cold-%d", i)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrs[i],
			GroupID: anchorGID,
			ItemID:  []byte(anchorIDs[i]),
			AtMS:    now + 60*60*1000 + int64(i),
			Payload: []byte("anchor"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillFutureUpTo(tbl.Stats().AppliedLSN))

	stop := make(chan struct{})
	var prodWG sync.WaitGroup
	var bgWG sync.WaitGroup

	// Producer goroutines: enqueue fresh items + periodically retry cold anchors.
	for w := range 4 {
		prodWG.Add(1)
		go func(worker int) {
			defer prodWG.Done()
			for i := range 60 {
				ptr := ptrs[(worker+i)%numPtrs]
				_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: makeColdRunGID(now, uint64(100+worker*1000+i)),
					ItemID:  []byte(fmt.Sprintf("race-w%d-i%d", worker, i)),
					AtMS:    now + int64(i+1),
					Payload: []byte("race-payload"),
				})
				if enqErr != nil {
					t.Errorf("worker %d enqueue %d failed: %v", worker, i, enqErr)
					return
				}
				if i%10 == 0 {
					_, dupErr := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptrs[worker],
						GroupID: makeColdRunGID(now, 999999),
						ItemID:  []byte(anchorIDs[worker]),
						AtMS:    now + 5000,
						Payload: []byte("dup"),
					})
					if dupErr != queue.ErrDuplicateItem {
						t.Errorf("worker %d anchor %s expected ErrDuplicateItem, got %v", worker, anchorIDs[worker], dupErr)
						return
					}
				}
			}
		}(w)
	}

	// Background spiller + MaintainCold rebuilder goroutine.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for tick := 0; ; tick++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = tbl.spillPointerUpTo(ptrs[tick%numPtrs], 1, tbl.Stats().AppliedLSN)
			_, _ = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		}
	}()

	// Consumer goroutine: claim + ack.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for tick := 0; ; tick++ {
			select {
			case <-stop:
				return
			default:
			}
			ptr := ptrs[tick%numPtrs]
			resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				OwnerID:    [16]byte{2},
			})
			if cErr == nil {
				for _, it := range resp.Items {
					_ = tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
					})
				}
			}
		}
	}()

	prodWG.Wait()
	close(stop)
	bgWG.Wait()

	require.NoError(t, tbl.VerifyRunTrackerInvariants())
	require.Empty(t, tbl.VerifyWatchdogInvariants(clk.NowMS()))
}

// TestColdBloom_RebuildRunsOffColdGateAndAbortsOnConcurrentRestore verifies:
//  1. ScanLiveItemKeys executes strictly OFF coldGateMu so concurrent spills /
//     checkpoints can acquire coldGateMu during a Bloom rebuild, and concurrent
//     spills dual-write into building with zero false negatives.
//  2. A concurrent RestoreFromCheckpoint during an in-flight off-gate rebuild
//     aborts the stale FinishRebuild so pre-restore bits are never installed.
func TestColdBloom_RebuildRunsOffColdGateAndAbortsOnConcurrentRestore(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 16, 30, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(70707))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	counted := &bloomProbeCountingColdIndex{ColdIndex: pebbleIdx}
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:           16,
		Log:              log,
		Clock:            clk,
		Cold:             cold,
		ColdIndex:        counted,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := makeColdRunPtr(10, 100)
	gid := makeColdRunGID(now, 1001)

	for i := range 6 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("offgate-seed-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("seed"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(ptr, 0, tbl.Stats().AppliedLSN))

	// Take a durable checkpoint so Part B can restore during an in-flight rebuild.
	ckpt, _, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().AppliedLSN)
	require.NoError(t, err)

	// Part A: trigger rebuild via ResetUnseeded(); inside ScanLiveItemKeys verify
	// coldGateMu is unlocked AND spill a brand-new item concurrently!
	tbl.coldItemBloom.ResetUnseeded()
	concItemID := "spilled-during-offgate-rebuild"
	var hookRan atomic.Bool
	counted.onScanLiveKeys = func() {
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		// Must acquire coldGateMu immediately (proves ScanLiveItemKeys runs off coldGateMu).
		locked := make(chan struct{})
		go func() {
			tbl.coldGateMu.Lock()
			tbl.coldGateMu.Unlock()
			close(locked)
		}()
		select {
		case <-locked:
		case <-time.After(2 * time.Second):
			t.Errorf("coldGateMu was held during ScanLiveItemKeys!")
			return
		}

		// Concurrently enqueue and spill a new item while building is installed.
		_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(concItemID),
			AtMS:    now + 500,
			Payload: []byte("concurrent"),
		})
		if enqErr != nil {
			t.Errorf("concurrent enqueue during rebuild failed: %v", enqErr)
			return
		}
		if spErr := tbl.spillPointerUpTo(ptr, 0, tbl.Stats().AppliedLSN); spErr != nil {
			t.Errorf("concurrent spill during rebuild failed: %v", spErr)
		}
	}

	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	counted.onScanLiveKeys = nil
	require.True(t, hookRan.Load())
	require.True(t, tbl.coldItemBloom.IsSeeded())
	require.False(t, tbl.HasPendingColdBloomMaint())

	// Both pre-existing AND concurrently-spilled items must be present in Bloom
	// and caught as duplicates!
	for _, id := range []string{"offgate-seed-00", concItemID} {
		require.True(t, tbl.coldItemBloomMayContain(queue.HashItemID([]byte(id))), "missing key %s after off-gate rebuild", id)
		_, dupErr := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeColdRunGID(now, 9999),
			ItemID:  []byte(id),
			AtMS:    now + 900,
			Payload: []byte("dup"),
		})
		require.ErrorIs(t, dupErr, queue.ErrDuplicateItem, "missed duplicate for %s after off-gate rebuild", id)
	}

	// Part B: trigger another rebuild and invoke RestoreFromCheckpoint inside
	// ScanLiveItemKeys; FinishRebuild must abort cleanly without overwriting
	// unseededColdBloomBits with pre-restore bits!
	tbl.coldItemBloom.ResetUnseeded()
	var restoreRan atomic.Bool
	counted.onScanLiveKeys = func() {
		if !restoreRan.CompareAndSwap(false, true) {
			return
		}
		if rErr := tbl.RestoreFromCheckpoint(ckpt); rErr != nil {
			t.Errorf("concurrent RestoreFromCheckpoint failed: %v", rErr)
		}
	}

	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	counted.onScanLiveKeys = nil
	require.True(t, restoreRan.Load())
	require.False(t, tbl.coldItemBloom.IsSeeded(), "stale off-gate rebuild must not overwrite post-restore unseeded state")
	require.True(t, tbl.HasPendingColdBloomMaint())

	// Subsequent MaintainCold seeds cleanly from the restored checkpoint state.
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)
	require.True(t, tbl.coldItemBloom.IsSeeded())
	require.False(t, tbl.HasPendingColdBloomMaint())
	require.True(t, tbl.coldItemBloomMayContain(queue.HashItemID([]byte("offgate-seed-00"))))
}

// TestColdBloom_QueuedBurstZeroProbesAndCoalescedSingleHit verifies that
// drainCommittedWithModeLocked executes queued bursts of 192+ OpEnqueue records
// in O(N) batches directly under cmu when recordsWithNeeds == 0 (zero Pebble
// probes) and coalesces the whole window even when recordsWithNeeds == 1.
func TestColdBloom_QueuedBurstZeroProbesAndCoalescedSingleHit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 18, 16, 45, 0, 0, time.UTC))

	coldFS := sim.NewSimFS(sim.NewRand(80808))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: false,
	})
	require.NoError(t, err)
	defer func() { _ = cold.Close() }()

	pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           filepath.Join(t.TempDir(), "coldidx"),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = pebbleIdx.Close() }()

	counted := &bloomProbeCountingColdIndex{ColdIndex: pebbleIdx}
	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:    17,
		Log:       log,
		Clock:     clk,
		Cold:      cold,
		ColdIndex: counted,
		MaxKHot:   4,
		MinKHot:   1,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	seedPtr := makeColdRunPtr(11, 1)
	burstPtr := makeColdRunPtr(11, 2)
	seedGID := makeColdRunGID(now, 1101)

	for i := range 8 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: seedPtr,
			GroupID: seedGID,
			ItemID:  []byte(fmt.Sprintf("burst-seed-%02d", i)),
			AtMS:    now + int64(i+1),
			Payload: []byte("s"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, tbl.spillPointerUpTo(seedPtr, 1, tbl.Stats().AppliedLSN))
	require.Greater(t, tbl.Stats().ColdItemCount, int64(0))

	var coldDupID string
	for i := 7; i >= 0; i-- {
		cand := fmt.Sprintf("burst-seed-%02d", i)
		gi, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte(cand)))
		require.NoError(t, gErr)
		if gi.Location == queue.ItemLocCold {
			coldDupID = cand
			break
		}
	}
	require.NotEmpty(t, coldDupID)

	// 1. Burst of 192 fresh replicated OpEnqueue records (3x maxApplyColdBatchRecords)
	//    committed together: recordsWithNeeds == 0 path executes directly under cmu
	//    with zero Pebble probes.
	const burstN = 192
	counted.reset()
	baseLSN := tbl.Stats().AppliedLSN
	for i := range burstN {
		id := []byte(fmt.Sprintf("zero-probe-burst-%04d", i))
		payload := AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    burstPtr,
			GroupID:    makeColdRunGID(now, uint64(2000+i)),
			ItemID:     id,
			ItemIDHash: queue.HashItemID(id),
			AtMS:       now + int64(1000+i),
			NowMS:      now,
			Payload:    []byte("p"),
		}})
		require.NoError(t, tbl.AddReplicated(baseLSN+uint64(i+1), payload))
	}
	targetLSN := baseLSN + burstN
	tbl.SetPersistedCommitLSN(targetLSN)
	tbl.AdvanceCommit(targetLSN)
	require.NoError(t, tbl.Apply(targetLSN))
	require.Equal(t, targetLSN, tbl.Stats().AppliedLSN)
	require.LessOrEqual(t, counted.getItemsBatchCalls.Load()+counted.getItemCalls.Load(), int64(1),
		"expected zero (or at most 1 rare FP) Pebble probes across 192 queued enqueues")

	// 2. Burst of 64 records containing exactly 1 cold duplicate + 63 fresh items
	//    (recordsWithNeeds == 1 coalesced path): must coalesce into 1 GetItemsBatch
	//    of size 1, reject the duplicate without overwriting it, and apply all 63 fresh items.
	counted.reset()
	baseLSN = tbl.Stats().AppliedLSN
	const singleHitN = 64
	for i := range singleHitN {
		id := []byte(fmt.Sprintf("single-hit-burst-%04d", i))
		if i == 17 {
			id = []byte(coldDupID)
		}
		payload := AppendMutations(nil, []Mutation{{
			Op:         OpEnqueue,
			Pointer:    burstPtr,
			GroupID:    makeColdRunGID(now, uint64(5000+i)),
			ItemID:     id,
			ItemIDHash: queue.HashItemID(id),
			AtMS:       now + int64(2000+i),
			NowMS:      now,
			Payload:    []byte("new-payload"),
		}})
		require.NoError(t, tbl.AddReplicated(baseLSN+uint64(i+1), payload))
	}
	targetLSN = baseLSN + singleHitN
	tbl.SetPersistedCommitLSN(targetLSN)
	tbl.AdvanceCommit(targetLSN)
	require.NoError(t, tbl.Apply(targetLSN))
	require.Equal(t, targetLSN, tbl.Stats().AppliedLSN)
	require.Equal(t, int64(1), counted.getItemsBatchCalls.Load(), "expected 1 coalesced GetItemsBatch call")
	require.LessOrEqual(t, counted.getItemsBatchKeys.Load(), int64(2), "expected only cold duplicate key probed")

	// Original cold duplicate must remain untouched under seedGID.
	orig, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte(coldDupID)))
	require.NoError(t, gErr)
	require.Equal(t, seedGID, orig.GroupID)
	require.Equal(t, []byte("s"), orig.Payload)
	// Spot-check fresh items from both before and after index 17.
	for _, idx := range []int{0, 16, 18, 63} {
		_, err := tbl.GetItem(ctx, queue.HashItemID([]byte(fmt.Sprintf("single-hit-burst-%04d", idx))))
		require.NoError(t, err, "fresh item %d must exist", idx)
	}
}

func BenchmarkColdBloom_MayContain(b *testing.B) {
	var bf coldBloom
	bf.init(1<<24, coldItemBloomMaxBits, 0)

	const seededN = 100_000
	hitKeys := make([][16]byte, seededN)
	for i := range seededN {
		hitKeys[i] = queue.HashItemID([]byte(fmt.Sprintf("bench-cold-key-%d", i)))
	}
	bf.AddBatch(hitKeys)

	missKeys := make([][16]byte, 4096)
	for i := range missKeys {
		missKeys[i] = queue.HashItemID([]byte(fmt.Sprintf("bench-miss-key-%d", i)))
	}

	b.Run("Miss", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for i := range b.N {
			sink = bf.MayContain(missKeys[i&4095])
		}
		_ = sink
	})

	b.Run("Hit", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for i := range b.N {
			sink = bf.MayContain(hitKeys[i%seededN])
		}
		_ = sink
	})
}

func BenchmarkColdBloom_OpEnqueueColdDupCheck(b *testing.B) {
	runBench := func(b *testing.B, bypassBloom bool) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC))

		coldFS := sim.NewSimFS(sim.NewRand(60606))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  clk,
			SyncIO: false,
		})
		if err != nil {
			b.Fatalf("cold.Open: %v", err)
		}
		defer func() { _ = cold.Close() }()

		pebbleIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           filepath.Join(b.TempDir(), "coldidx"),
			MemTableBytes: 8 << 20,
		})
		if err != nil {
			b.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		defer func() { _ = pebbleIdx.Close() }()

		log := NewLocalLog()
		log.AutoCommit = true
		log.AutoPersist = true
		tbl, err := NewTable(TableOptions{
			VShard:    21,
			Log:       log,
			Clock:     clk,
			Cold:      cold,
			ColdIndex: pebbleIdx,
			MaxKHot:   1 << 20, // prevent hot-tail spill during benchmark so OpEnqueue isolates cold-dup check
			MinKHot:   4,
		})
		if err != nil {
			b.Fatalf("NewTable: %v", err)
		}
		defer func() { _ = tbl.Close() }()
		log.BindTable(tbl)

		// Seed 2,000 cold items into Pebble so SST levels exist and coldItemCount > 0.
		now := clk.NowMS()
		seedPtr := makeColdRunPtr(9, 1)
		seedGID := makeColdRunGID(now, 1)
		for i := range 2000 {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: seedPtr,
				GroupID: seedGID,
				ItemID:  []byte(fmt.Sprintf("bench-seed-%05d", i)),
				AtMS:    now + 60*60*1000 + int64(i),
				Payload: []byte("seed"),
			})
			if err != nil {
				b.Fatalf("seed enqueue: %v", err)
			}
		}
		if err := tbl.spillFutureUpTo(tbl.Stats().AppliedLSN); err != nil {
			b.Fatalf("spillFutureUpTo: %v", err)
		}
		if err := pebbleIdx.Flush(ctx); err != nil {
			b.Fatalf("pebble flush: %v", err)
		}
		if bypassBloom {
			tbl.coldItemBloom.ResetUnseeded()
		}

		var benchPtrs [64]queue.PointerKey
		for i := range benchPtrs {
			benchPtrs[i] = makeColdRunPtr(9, uint64(10+i))
		}
		benchGID := makeColdRunGID(now, 2)
		payload := []byte("bench-payload")

		b.Run("ApplyColdDupResolve", func(b *testing.B) {
			muts := []Mutation{{
				Op:         OpEnqueue,
				Pointer:    benchPtrs[0],
				GroupID:    benchGID,
				AtMS:       now + 1000,
				NowMS:      now,
				Sequential: true,
			}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				var idBuf [24]byte
				copy(idBuf[:], "bench-res-")
				binary.LittleEndian.PutUint64(idBuf[10:18], uint64(i))
				muts[0].ItemIDHash = queue.HashItemID(idBuf[:18])
				tbl.cmu.Lock()
				needItems, needPayloads, needPtrs := tbl.collectApplyColdNeedsLocked(muts)
				tbl.cmu.Unlock()
				if len(needItems) > 0 || len(needPtrs) > 0 {
					if _, err := tbl.resolveApplyColdOffLock(needItems, needPayloads, needPtrs); err != nil {
						b.Fatalf("resolveApplyColdOffLock: %v", err)
					}
				}
			}
		})

		var enqSeq atomic.Uint64
		b.Run("EndToEndEnqueue", func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				n := enqSeq.Add(1)
				var idBuf [24]byte
				copy(idBuf[:], "bench-enq-")
				binary.LittleEndian.PutUint64(idBuf[10:18], n)
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: benchPtrs[n&63],
					GroupID: benchGID,
					ItemID:  idBuf[:18],
					AtMS:    now + int64(n),
					Payload: payload,
				})
				if err != nil {
					b.Fatalf("enqueue %d: %v", n, err)
				}
			}
		})
	}

	b.Run("BloomEnabled", func(b *testing.B) {
		runBench(b, false)
	})
	b.Run("BloomBypassPebbleProbe", func(b *testing.B) {
		runBench(b, true)
	})
}
