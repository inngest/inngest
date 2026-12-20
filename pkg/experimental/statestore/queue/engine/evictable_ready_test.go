package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"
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

func openEvictableReadyStack(
	t *testing.T,
	seed uint64,
	usePebble bool,
	mutOpts func(*TableOptions),
) (*Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore, ColdIndex, *lockAssertingColdIndex, *LocalLog) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cq, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cq.Close() })

	var rawIdx ColdIndex
	if usePebble {
		pIdx, pErr := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/evictable-ready-idx",
			FS:            vfs.NewMem(),
			Cache:         coldPtrTestCache(t, 4<<20),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, pErr)
		t.Cleanup(func() { _ = pIdx.Close() })
		rawIdx = pIdx
	} else {
		mIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = mIdx.Close() })
		rawIdx = mIdx
	}

	lockIdx := &lockAssertingColdIndex{ColdIndex: rawIdx}
	log := NewLocalLog()
	opts := TableOptions{
		VShard:           1,
		Log:              log,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        lockIdx,
		MaxKHot:          4,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	}
	if mutOpts != nil {
		mutOpts(&opts)
	}
	tbl, err := NewTable(opts)
	require.NoError(t, err)
	log.BindTable(tbl)
	lockIdx.tbl = tbl
	t.Cleanup(func() {
		lockIdx.armed.Store(false)
		_ = tbl.Close()
	})
	return tbl, clk, cq, rawIdx, lockIdx, log
}

func enqueueReadyJob(t *testing.T, tbl *Table, ptr queue.PointerKey, itemID string, gid [16]byte, atMS int64, payload []byte) queue.EnqueueResp {
	t.Helper()
	resp, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte(itemID),
		AtMS:    atMS,
		Payload: payload,
	})
	require.NoError(t, err)
	tbl.SetPersistedCommitLSN(resp.LSN)
	return resp
}

func makeULIDGroupID(tsMS int64, seq byte) [16]byte {
	var gid [16]byte
	u := uint64(tsMS)
	gid[0] = byte(u >> 40)
	gid[1] = byte(u >> 32)
	gid[2] = byte(u >> 24)
	gid[3] = byte(u >> 16)
	gid[4] = byte(u >> 8)
	gid[5] = byte(u)
	gid[15] = seq
	return gid
}

// TestZeroMinKHot_DefaultCompatibilityAndShardForwarding verifies that
// AllowZeroMinKHot is strictly opt-in and forwarded from ShardOptions.
func TestZeroMinKHot_DefaultCompatibilityAndShardForwarding(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))

	// Default MinKHot == 0 without AllowZeroMinKHot must still clamp to DefaultMinKHot (16).
	logDefault := NewLocalLog()
	tblDefault, err := NewTable(TableOptions{
		VShard:          1,
		Log:             logDefault,
		Clock:           clk,
		MaxHotDRAMBytes: 4 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = tblDefault.Close() }()
	require.Equal(t, DefaultMinKHot, tblDefault.minKHot)
	require.Equal(t, DefaultMinKHot, computeAdaptiveKHot(8<<10, 4<<10, tblDefault.minKHot, tblDefault.maxKHot))

	// With AllowZeroMinKHot == true, computeAdaptiveKHot shrinks all the way to 0.
	require.Equal(t, 0, computeAdaptiveKHot(4<<10, 4<<10, 0, 16))
	require.Equal(t, 0, computeAdaptiveKHot(8<<10, 4<<10, 0, 16))
	require.Equal(t, 16, computeAdaptiveKHot(0, 4<<10, 0, 16))

	// Verify ShardOptions forwards AllowZeroMinKHot to Table.
	walFS := sim.NewSimFS(sim.NewRand(101))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:          1,
		VShard:           1,
		WAL:              w,
		Clock:            clk,
		MaxHotDRAMBytes:  4 << 10,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()
	require.NoError(t, sh.WithTable(func(tbl *Table) error {
		require.True(t, tbl.allowZeroMinKHot)
		require.Equal(t, 0, tbl.minKHot)
		return nil
	}))
}

// TestZeroMinKHot_TightArenaRefillAndClaim verifies that under tight Arena
// pressure with AllowZeroMinKHot=true and MinKHot=0, ready pointers spill all
// items to cold, evict out of DRAM, and ClaimBatch on an evicted pointer
// succeeds by spilling other pointers out of Arena instead of returning ErrArenaFull.
func TestZeroMinKHot_TightArenaRefillAndClaim(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disableShallow bool
	}{
		{name: "ShallowFIFO", disableShallow: false},
		{name: "ODirectFIFO", disableShallow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			// Arena contains exactly 2 Class-0 chunks.
			oneChunk := int64(arenaClassSizes[0])
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 2001, true, func(o *TableOptions) {
				o.ArenaMaxBytes = 2 * oneChunk
				o.MaxHotDRAMBytes = oneChunk
				o.MaxKHot = 2
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
				o.DisableShallowColdFIFO = tc.disableShallow
			})
			lockIdx.armed.Store(true)

			pA := makeTestPointerKey(1, 2, 3, 4, 1, 1, 10)
			pB := makeTestPointerKey(1, 2, 3, 4, 1, 1, 20)
			nowMS := clk.NowMS()
			gidA := makeULIDGroupID(nowMS, 1)
			gidB := makeULIDGroupID(nowMS, 2)

			// Enqueue 2 items on pA (fills 8 KiB Arena completely -> AdaptiveKHot == 0).
			enqueueReadyJob(t, tbl, pA, "a-1", gidA, nowMS-20, []byte("payload-a1"))
			enqueueReadyJob(t, tbl, pA, "a-2", gidA, nowMS-10, []byte("payload-a2"))

			// Opportunistic spill at K_hot=0 or headroom spill frees pA and evicts it out of DRAM.
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			require.Equal(t, int64(0), tbl.Stats().AllocatedHotChunks)

			// Verify pA is completely gone from DRAM st.ptrs.
			stA := tbl.stripeOf(pA)
			stA.mu.Lock()
			_, inDRAM := stA.ptrs[pA]
			stA.mu.Unlock()
			require.False(t, inDRAM, "evicted ready pointer must be removed from DRAM st.ptrs")

			// Refill Arena completely with 2 hot items on pB (0 available Arena bytes).
			// Disable opportunistic eviction briefly only via persistedCommitLSN=0? No, keep persisted so
			// pB is spillable when pA refills! Enqueue with MaxHotDRAMBytes pressure:
			// Since Enqueue calls maybeSpillPointer, bump MaxKHot temporarily or enqueue 2 items before persisting pB's second item,
			// then persist pB so Arena is 100% full (8 KiB / 8 KiB) right when ClaimBatch(pA) runs.
			tbl.maxHotDRAMBytes = 64 << 20 // keep pB hot in Arena on Enqueue
			enqueueReadyJob(t, tbl, pB, "b-1", gidB, nowMS-5, []byte("payload-b1"))
			enqueueReadyJob(t, tbl, pB, "b-2", gidB, nowMS-4, []byte("payload-b2"))
			require.Equal(t, int64(0), tbl.arena.AvailableBytes(), "Arena must be 100% full before ClaimBatch(pA)")

			// Restore tight DRAM budget and claim from evicted pA: must spill pB down to K_hot=0 and complete!
			tbl.maxHotDRAMBytes = oneChunk
			claimResp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  pA,
				MaxItems: 2,
				OwnerID:  [16]byte{1},
			})
			require.NoError(t, err, "ClaimBatch must succeed under tight Arena pressure at K_hot=0")
			require.Len(t, claimResp.Items, 2)
			require.Equal(t, "a-1", string(claimResp.Items[0].ItemID))
			require.Equal(t, "a-2", string(claimResp.Items[1].ItemID))
			// pB was spilled and evicted to make room for pA!
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

			// Ack pA's items to release Arena chunks, then claim pB too.
			for _, it := range claimResp.Items {
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}))
			}
			claimB, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  pB,
				MaxItems: 2,
				OwnerID:  [16]byte{1},
			})
			require.NoError(t, err)
			require.Len(t, claimB.Items, 2)
			require.Equal(t, "b-1", string(claimB.Items[0].ItemID))
			require.Equal(t, "b-2", string(claimB.Items[1].ItemID))

			lockIdx.mu.Lock()
			require.Empty(t, lockIdx.errs, "no ColdIndex I/O allowed under cmu/st.mu")
			lockIdx.mu.Unlock()
		})
	}
}

// TestEvictableReady_AtomicHeadMovementAndTiePreservation verifies single-batch
// 'p'/'h'/'s'/'r' transitions across first eviction, earlier head shift,
// equal-timestamp tie preservation, last-pointer removal, mixed wheel+FIFO,
// staged abort rollback, and post-checkpoint DeleteReadyKeys draining.
func TestEvictableReady_AtomicHeadMovementAndTiePreservation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disableShallow bool
	}{
		{name: "ShallowFIFO", disableShallow: false},
		{name: "ODirectFIFO", disableShallow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tbl, clk, _, rawIdx, lockIdx, _ := openEvictableReadyStack(t, 3001, true, func(o *TableOptions) {
				o.MaxHotDRAMBytes = 1 // force AdaptiveKHot() == 0 once anything is allocated
				o.MaxKHot = 2
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
				o.DisableShallowColdFIFO = tc.disableShallow
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			p1 := makeTestPointerKey(1, 2, 3, 44, 1, 1, 1)
			p2 := makeTestPointerKey(1, 2, 3, 44, 1, 1, 2)
			p3 := makeTestPointerKey(1, 2, 3, 44, 1, 1, 3)
			gid := makeULIDGroupID(baseMS, 1)

			// Disable eviction briefly during enqueue so we control exact eviction order.
			tbl.coldPtrEvictionEnabled = false
			enqueueReadyJob(t, tbl, p1, "p1-1", gid, baseMS+200, []byte("v1"))
			enqueueReadyJob(t, tbl, p2, "p2-1", gid, baseMS+100, []byte("v2"))
			enqueueReadyJob(t, tbl, p3, "p3-1", gid, baseMS+100, []byte("v3"))
			// Also add a far-future wheel item to p1 (mixed wheel + FIFO!).
			enqueueReadyJob(t, tbl, p1, "p1-wheel", gid, baseMS+time.Hour.Milliseconds(), []byte("w1"))

			require.NoError(t, tbl.spillForArenaHeadroom())
			tbl.coldPtrEvictionEnabled = true

			scanReady := func() []ColdReadyCandidate {
				maxValid, aborted := tbl.coldIdxReadState()
				res, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
					MaxScopes:           16,
					MaxPointersPerScope: 16,
					MaxTotalPointers:    32,
					MaxPhysicalKeys:     math.MaxInt,
				}, maxValid, aborted)
				require.NoError(t, err)
				return res.Candidates
			}
			scanScopeS := func() []ColdReadyPtrEntry {
				maxValid, aborted := tbl.coldIdxReadState()
				res, err := rawIdx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
					ScopeL4:         p1.Scope.L4,
					Limit:           16,
					MaxPhysicalKeys: math.MaxInt,
				}, maxValid, aborted)
				require.NoError(t, err)
				return res.Entries
			}

			// 1. Evict p1 (mixed wheel + FIFO, MinAtMS = baseMS+200).
			tbl.coldGateMu.Lock()
			ev1, err := tbl.tryEvictPointerUnderColdGateLocked(p1)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, ev1)
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			cands := scanReady()
			require.Len(t, cands, 1)
			require.Equal(t, p1, cands[0].Pointer)
			require.Equal(t, baseMS+200, cands[0].MinAtMS)
			require.Equal(t, int64(1), cands[0].ColdCount, "'s' must store exact ready FIFO count (excluding wheel item)")

			// 2. Evict p2 at earlier timestamp (baseMS+100) -> 'r' head moves from +200 to +100.
			tbl.coldGateMu.Lock()
			ev2, err := tbl.tryEvictPointerUnderColdGateLocked(p2)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, ev2)
			require.Equal(t, int64(2), tbl.evictedReadyPtrCount.Load())
			cands = scanReady()
			require.Len(t, cands, 2)
			require.Equal(t, p2, cands[0].Pointer)
			require.Equal(t, baseMS+100, cands[0].MinAtMS)

			// 3. Evict p3 at EQUAL timestamp (baseMS+100) -> tie on 'r' head (+100).
			tbl.coldGateMu.Lock()
			ev3, err := tbl.tryEvictPointerUnderColdGateLocked(p3)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, ev3)
			require.Equal(t, int64(3), tbl.evictedReadyPtrCount.Load())
			sEntries := scanScopeS()
			require.Len(t, sEntries, 3)

			// 4. Hydrate the first tied head pointer -> 'r' MUST remain alive at baseMS+100!
			firstTiedHash := sEntries[0].PointerHash
			firstTiedPtr := p2
			secondTiedPtr := p3
			if firstTiedHash == p3.PointerHash() {
				firstTiedPtr = p3
				secondTiedPtr = p2
			}
			tbl.coldGateMu.Lock()
			hyd1, err := tbl.hydratePointerUnderColdGateLocked(firstTiedPtr)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, hyd1)
			require.Equal(t, int64(2), tbl.evictedReadyPtrCount.Load())
			cands = scanReady()
			require.Len(t, cands, 2, "tie preservation must keep 'r' alive when one of two tied head pointers hydrates")
			require.Equal(t, secondTiedPtr, cands[0].Pointer)
			require.Equal(t, baseMS+100, cands[0].MinAtMS)

			// 5. Hydrate the second tied head pointer -> 'r' shifts from +100 to +200 (p1).
			tbl.coldGateMu.Lock()
			hyd2, err := tbl.hydratePointerUnderColdGateLocked(secondTiedPtr)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, hyd2)
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			cands = scanReady()
			require.Len(t, cands, 1)
			require.Equal(t, p1, cands[0].Pointer)
			require.Equal(t, baseMS+200, cands[0].MinAtMS)

			// 6. Hydrate p1 (last pointer) -> 's' and 'r' retired completely, mixed counts restored!
			tbl.coldGateMu.Lock()
			hyd3, err := tbl.hydratePointerUnderColdGateLocked(p1)
			tbl.coldGateMu.Unlock()
			require.NoError(t, err)
			require.True(t, hyd3)
			require.Equal(t, int64(0), tbl.evictedReadyPtrCount.Load())
			require.Empty(t, scanReady())

			st1 := tbl.stripeOf(p1)
			st1.mu.Lock()
			ps1 := st1.ptrs[p1]
			require.NotNil(t, ps1)
			require.Equal(t, int64(2), ps1.coldCount)
			require.Equal(t, int64(1), ps1.coldWheelCount)
			require.True(t, ps1.isReady)
			st1.mu.Unlock()

			// 7. Checkpoint drains pending retired 's'/'r' keys via DeleteReadyKeys.
			require.True(t, tbl.hasPendingIdxDeletes.Load())
			_, ok, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.NoError(t, err)
			require.True(t, ok)
			require.False(t, tbl.hasPendingIdxDeletes.Load(), "checkpoint must drain pending ready-index deletes")

			lockIdx.mu.Lock()
			require.Empty(t, lockIdx.errs)
			lockIdx.mu.Unlock()
		})
	}
}

// TestEvictableReady_StagedAbortRollback verifies that if stateRev changes
// mid-WriteSpillBatch during ready-pointer eviction, the staged epoch is
// aborted so staged 'p'/'s'/'r' stay permanently invisible.
func TestEvictableReady_StagedAbortRollback(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(3050))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/ready-staged-abort",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = rawIdx.Close() }()

	hookIdx := &hookPutPtrMetaColdIndex{ColdIndex: rawIdx}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              log,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        hookIdx,
		MaxHotDRAMBytes:  1,
		MaxKHot:          2,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	p := makeTestPointerKey(1, 2, 3, 55, 1, 1, 9)
	tbl.coldPtrEvictionEnabled = false
	enqueueReadyJob(t, tbl, p, "r-1", makeULIDGroupID(clk.NowMS(), 1), clk.NowMS()+100, []byte("p"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	tbl.coldPtrEvictionEnabled = true

	var stagedEp uint64
	hookIdx.onPutPtrMeta = func(ep uint64, metas []ColdPointerMeta) {
		if len(metas) == 1 && metas[0].Pointer == p && stagedEp == 0 {
			stagedEp = ep
			st := tbl.stripeOf(p)
			st.mu.Lock()
			if ps := st.ptrs[p]; ps != nil {
				ps.stateRev++
			}
			st.mu.Unlock()
		}
	}

	tbl.coldGateMu.Lock()
	evicted, err := tbl.tryEvictPointerUnderColdGateLocked(p)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.False(t, evicted)
	require.NotZero(t, stagedEp)
	require.Equal(t, int64(0), tbl.evictedReadyPtrCount.Load())

	// Publish a later epoch and verify staged 'p'/'s'/'r' stay completely invisible.
	tbl.coldGateMu.Lock()
	laterEp := tbl.allocStagedEpochLocked()
	tbl.publishStagedEpochLocked(laterEp)
	tbl.coldGateMu.Unlock()

	maxValid, aborted := tbl.coldIdxReadState()
	res, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
		MaxScopes: 16, MaxPointersPerScope: 16, MaxTotalPointers: 16, MaxPhysicalKeys: math.MaxInt,
	}, maxValid, aborted)
	require.NoError(t, err)
	require.Empty(t, res.Candidates, "aborted ready eviction must leave 's'/'r' invisible")
}

type readyEventRecorder struct {
	mu     sync.Mutex
	hub    *ReadyHub
	events []queue.ReadyEvent
}

func (r *readyEventRecorder) OnPointerReady(ptr queue.PointerKey, minAtMS, count int64) {
	r.hub.OnPointerReady(ptr, minAtMS, count)
}
func (r *readyEventRecorder) OnPointerEmpty(ptr queue.PointerKey) {
	r.hub.OnPointerEmpty(ptr)
}
func (r *readyEventRecorder) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	r.hub.OnPointerParked(ptr, wakeAtMS)
}
func (r *readyEventRecorder) OnReadyEvent(ev queue.ReadyEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	r.hub.OnReadyEvent(ev)
}
func (r *readyEventRecorder) NotifyExternalReady() {
	r.hub.NotifyExternalReady()
}
func (r *readyEventRecorder) drainEvents() []queue.ReadyEvent {
	r.mu.Lock()
	out := append([]queue.ReadyEvent(nil), r.events...)
	r.events = nil
	r.mu.Unlock()
	return out
}

// TestEvictableReady_UnhydratedDeltaOverlapAndParkPreservation verifies:
//   - eviction does NOT emit ReadyEventEmpty;
//   - later hot enqueue on an unhydrated delta preserves earlier cold base minAtMS in ReadyHub;
//   - InspectItem reports PositionExact=false for hot items on unhydrated deltas;
//   - canceling the sole hot delta item does NOT emit ReadyEventEmpty;
//   - earlier hot enqueue lowers ReadyHub minAtMS immediately;
//   - parking an unhydrated delta suppresses ReadyHub and hydration preserves DRAM parked/wakeAtMS/lastUnparkedAtMS.
func TestEvictableReady_UnhydratedDeltaOverlapAndParkPreservation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()
	rec := &readyEventRecorder{hub: hub}

	tbl, tblClk, _, _, lockIdx, _ := openEvictableReadyStack(t, 4001, true, func(o *TableOptions) {
		o.Clock = clk
		o.Observer = rec
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	_ = tblClk
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	p := makeTestPointerKey(1, 2, 3, 66, 1, 1, 1)
	gid := makeULIDGroupID(baseMS, 1)

	// Enqueue cold base item at baseMS+200, then spill & evict at K_hot=0.
	enqueueReadyJob(t, tbl, p, "cold-200", gid, baseMS+200, []byte("cold"))
	rec.drainEvents()

	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
	// Eviction must NOT emit ReadyEventEmpty.
	for _, ev := range rec.drainEvents() {
		require.NotEqual(t, queue.ReadyEventEmpty, ev.Kind, "evicting a ready pointer must not emit ReadyEventEmpty")
	}

	// verify ReadyHub still contains p at minAtMS == baseMS+200.
	hub.mu.Lock()
	require.Contains(t, hub.ready, p)
	require.Equal(t, baseMS+200, hub.ready[p].minAtMS)
	hub.mu.Unlock()

	// 1. Enqueue LATER hot item at baseMS+500 (creates unhydrated delta).
	laterResp := enqueueReadyJob(t, tbl, p, "hot-500", gid, baseMS+500, []byte("later"))
	evs := rec.drainEvents()
	require.NotEmpty(t, evs)
	require.True(t, evs[len(evs)-1].IsDelta, "unhydrated delta ReadyEvent must set IsDelta=true")
	require.Equal(t, baseMS+500, evs[len(evs)-1].MinAtMS)

	// ReadyHub must preserve earlier cold base minAtMS (baseMS+200), NOT clobber with baseMS+500!
	hub.mu.Lock()
	require.Equal(t, baseMS+200, hub.ready[p].minAtMS, "later hot delta must not clobber earlier cold base minAtMS")
	hub.mu.Unlock()

	// InspectItem on hot item in an unhydrated delta must report PositionExact=false.
	insp, err := tbl.InspectItem(ctx, laterResp.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, queue.ItemLocHot, insp.Item.Location)
	require.False(t, insp.PositionExact, "hot item on unhydrated delta must have PositionExact=false")

	// 2. Cancel the sole hot delta item: must NOT emit ReadyEventEmpty!
	require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    p,
		GroupID:    gid,
		ItemIDHash: laterResp.ItemIDHash,
	}))
	for _, ev := range rec.drainEvents() {
		require.NotEqual(t, queue.ReadyEventEmpty, ev.Kind, "canceling sole hot item on unhydrated delta must not emit ReadyEventEmpty")
	}
	hub.mu.Lock()
	require.Contains(t, hub.ready, p, "ReadyHub must retain evicted cold base after hot delta item cancel")
	require.Equal(t, baseMS+200, hub.ready[p].minAtMS)
	hub.mu.Unlock()

	// 3. Enqueue EARLIER hot item at baseMS+50: ReadyHub must lower minAtMS immediately!
	enqueueReadyJob(t, tbl, p, "hot-50", gid, baseMS+50, []byte("earlier"))
	rec.drainEvents()
	hub.mu.Lock()
	require.Equal(t, baseMS+50, hub.ready[p].minAtMS, "earlier hot delta must lower ReadyHub minAtMS")
	hub.mu.Unlock()

	// 4. Park the unhydrated delta: ReadyHub removes it; ClaimBatch hydrates and preserves DRAM parked/wakeAtMS!
	wakeAt := baseMS + 3_000
	require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
		Pointer:  p,
		WakeAtMS: wakeAt,
	}))
	hub.mu.Lock()
	require.NotContains(t, hub.ready, p)
	hub.mu.Unlock()

	claimParked, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  p,
		MaxItems: 2,
		OwnerID:  [16]byte{1},
	})
	require.NoError(t, err)
	require.True(t, claimParked.Parked, "hydration must preserve newer DRAM parked state")
	require.Equal(t, wakeAt, claimParked.WakeAtMS)
	require.Equal(t, int64(2), claimParked.RemainingCount)
	require.Equal(t, int64(0), tbl.evictedReadyPtrCount.Load(), "hydration must retire 's'/'r'")

	// Re-evict after unpark & verify newer DRAM lastUnparkedAtMS survives hydration on another delta.
	clk.Advance(4 * time.Second)
	nUnpark, err := tbl.UnparkExpired(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, nUnpark)
	tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Advance clock, park & unpark via delta so DRAM lastUnparkedAtMS is strictly newer than Pebble 'p'.
	clk.Advance(5 * time.Second)
	require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: p, WakeAtMS: clk.NowMS() + 1000}))
	clk.Advance(2 * time.Second)
	newerUnparkMS := clk.NowMS()
	nUnpark2, err := tbl.UnparkExpired(ctx, newerUnparkMS)
	require.NoError(t, err)
	require.Equal(t, 1, nUnpark2)

	tbl.coldGateMu.Lock()
	_, err = tbl.hydratePointerUnderColdGateLocked(p)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)

	st := tbl.stripeOf(p)
	st.mu.Lock()
	require.NotNil(t, st.ptrs[p])
	require.Equal(t, newerUnparkMS, st.ptrs[p].lastUnparkedAtMS)
	st.mu.Unlock()
}

type failingWriteBatchColdIndex struct {
	ColdIndex
	failWriteBatch atomic.Bool
	failScanReady  atomic.Int32 // >0 fails next N ScanReadyCandidates with ErrColdIndexDraining; <0 fails always
}

func (f *failingWriteBatchColdIndex) WriteSpillBatch(ep uint64, batch ColdSpillBatch) error {
	if f.failWriteBatch.Load() && (len(batch.PtrMetas) > 0 || len(batch.RetirePtrRefs) > 0) {
		return ErrColdIndexDraining
	}
	return f.ColdIndex.WriteSpillBatch(ep, batch)
}

func (f *failingWriteBatchColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValid uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	if cur := f.failScanReady.Load(); cur != 0 {
		if cur > 0 {
			f.failScanReady.Add(-1)
		}
		return ColdReadyScanResult{}, ErrColdIndexDraining
	}
	return f.ColdIndex.ScanReadyCandidates(opts, maxValid, aborted)
}

// TestEvictableReady_EvictedHeadOnlyBulkCancelAndShallowTombSafeLSN verifies:
//   - head-only BulkCancel on evicted shallow 'q' and ODirect pointers moves 'p'/'s'/'r' atomically;
//   - retryable Pebble error retains pending FIFO dec and blocks 0x13 checkpoints until drained;
//   - conservative evictedShallowTombSafeLSN pins GCTombstones across WAL truncation and 0x13 v5 restore,
//     and advances cleanly after MaintainCold bounded sweep + Flush.
func TestEvictableReady_EvictedHeadOnlyBulkCancelAndShallowTombSafeLSN(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disableShallow bool
	}{
		{name: "ShallowFIFO", disableShallow: false},
		{name: "ODirectFIFO", disableShallow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
			coldFS := sim.NewSimFS(sim.NewRand(5001))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{
				FS:                    coldFS,
				Clock:                 clk,
				SyncIO:                true,
				PromoteThresholdBytes: 4 << 10,
			})
			require.NoError(t, err)
			defer func() { _ = cq.Close() }()

			cache := pebble.NewCache(4 << 20)
			defer cache.Unref()
			rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir:           "/evict-bulk-cancel",
				FS:            vfs.NewMem(),
				Cache:         cache,
				MemTableBytes: 2 << 20,
			})
			require.NoError(t, err)
			defer func() { _ = rawIdx.Close() }()

			faultIdx := &failingWriteBatchColdIndex{ColdIndex: rawIdx}
			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:                 1,
				Log:                    log,
				Clock:                  clk,
				Cold:                   cq,
				ColdIndex:              faultIdx,
				MaxHotDRAMBytes:        64 << 20,
				MaxKHot:                4,
				MinKHot:                0,
				AllowZeroMinKHot:       true,
				DisableShallowColdFIFO: tc.disableShallow,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			baseMS := clk.NowMS()
			p := makeTestPointerKey(1, 2, 3, 77, 1, 1, 1)
			ts1 := baseMS - 5000
			ts2 := baseMS + 5000
			gid1 := makeULIDGroupID(ts1, 1)
			gid2 := makeULIDGroupID(ts2, 2)

			// For ODirect, put ts1 and ts2 in separate promoted dedicated blocks so
			// DropBlocksInGroupTSRange deterministically drops ts1's block while keeping ts2 intact.
			headPayload := []byte("item-1")
			tailPayload := []byte("item-2")
			if tc.disableShallow {
				headPayload = make([]byte, 5<<10)
				tailPayload = make([]byte, 5<<10)
			}
			enqueueReadyJob(t, tbl, p, "head-1", gid1, baseMS+100, headPayload)
			tbl.coldPtrEvictionEnabled = false
			require.NoError(t, tbl.spillForArenaHeadroom())
			if tc.disableShallow {
				require.NoError(t, cq.FlushUpTo(ctx, 1, tbl.Stats().CommittedLSN))
			}
			enqueueReadyJob(t, tbl, p, "tail-2", gid2, baseMS+500, tailPayload)
			tbl.coldPtrEvictionEnabled = true
			require.NoError(t, tbl.spillForArenaHeadroom())

			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			require.Equal(t, int64(2), tbl.evictedColdItemCount.Load())
			if !tc.disableShallow {
				require.Equal(t, int64(1), tbl.evictedShallowPtrCount.Load())
				require.Equal(t, int64(2), tbl.evictedShallowItemCount.Load())
				require.Greater(t, tbl.minShallowTombSafeLSN(), uint64(0))
			}

			// Inject retryable failure on evicted metadata update during head-only BulkCancel!
			faultIdx.failWriteBatch.Store(true)
			require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: p.Scope.L4,
				StartMS:    ts1 - 10,
				EndMS:      ts1 + 10,
			}))
			tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

			// Drain pending cold ops under coldGateMu: underlying 'q'/ODirect drop consumes item-1,
			// while 'p'/'s'/'r' update fails with ErrColdIndexDraining and retains delta in pendingEvictedFIFODecs!
			tbl.coldGateMu.Lock()
			tbl.drainPendingColdOpsUnderGateLocked()
			tbl.coldGateMu.Unlock()

			// Underlying 'q'/ODirect drop consumes item-1 while 'p'/'s'/'r' update fails
			// with ErrColdIndexDraining and retains the delta in pendingEvictedFIFODecs.
			require.Equal(t, int64(1), tbl.pendingFIFODecCount.Load())
			// Checkpoint MUST refuse while pendingEvictedFIFODecs is non-empty!
			_, wrote, ckErr := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
			require.ErrorIs(t, ckErr, ErrColdIndexDraining)
			require.False(t, wrote)

			// Clear fault and run MaintainCold: drains pending FIFO dec (and trims ODirect head if not block-dropped).
			faultIdx.failWriteBatch.Store(false)
			_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			require.Equal(t, int64(0), tbl.pendingFIFODecCount.Load())
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			require.Equal(t, int64(1), tbl.evictedColdItemCount.Load())
			require.Equal(t, int64(1), tbl.Stats().ColdItemCount)
			require.Equal(t, int64(1), tbl.Stats().BacklogSize)
			if !tc.disableShallow {
				require.Equal(t, int64(1), tbl.evictedShallowPtrCount.Load())
				require.Equal(t, int64(1), tbl.evictedShallowItemCount.Load())
			}

			// Verify 's' and 'r' moved atomically to tail-2's timestamp (baseMS+500)!
			maxValid, aborted := tbl.coldIdxReadState()
			rRes, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes: 16, MaxPointersPerScope: 16, MaxTotalPointers: 16, MaxPhysicalKeys: math.MaxInt,
			}, maxValid, aborted)
			require.NoError(t, err)
			require.Len(t, rRes.Candidates, 1)
			require.Equal(t, p, rRes.Candidates[0].Pointer)
			require.Equal(t, baseMS+500, rRes.Candidates[0].MinAtMS)
			require.Equal(t, int64(1), rRes.Candidates[0].ColdCount)

			// For shallow tier: verify conservative evictedShallowTombSafeLSN survives checkpoint + restore
			// and blocks premature GCTombstones until MaintainCold sweeps & flushes!
			if !tc.disableShallow {
				ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
				require.NoError(t, err)
				require.True(t, wrote)
				require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(ckpt.Payload[4:6]))

				// Restore into a fresh Table sharing cq + rawIdx.
				log2 := NewLocalLog()
				tbl2, err := NewTable(TableOptions{
					VShard:           1,
					Log:              log2,
					Clock:            clk,
					Cold:             cq,
					ColdIndex:        rawIdx,
					MaxKHot:          4,
					MinKHot:          0,
					AllowZeroMinKHot: true,
				})
				require.NoError(t, err)
				log2.BindTable(tbl2)
				defer func() { _ = tbl2.Close() }()
				require.NoError(t, tbl2.RestoreFromCheckpoint(ckpt))

				require.Equal(t, int64(1), tbl2.evictedReadyPtrCount.Load())
				require.Equal(t, int64(1), tbl2.evictedShallowPtrCount.Load())
				require.Equal(t, int64(1), tbl2.evictedShallowItemCount.Load())
				safeBefore := tbl2.minShallowTombSafeLSN()
				require.Greater(t, safeBefore, uint64(0))

				// Add an item tombstone at LSN > safeBefore; GCTombstones must NOT GC it while
				// evictedShallowTombSafeLSN < walOldestRetainedLSN.
				require.NoError(t, tbl2.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    p,
					GroupID:    gid2,
					ItemIDHash: queue.HashItemID([]byte("nonexistent-item")),
				}))
				tombLSN := tbl2.Stats().CommittedLSN
				tbl2.SetPersistedCommitLSN(tombLSN)

				// Before MaintainCold advances evictedShallowTombSafeLSN, GCTombstones is pinned at safeBefore.
				_ = tbl2.GCTombstones(0, tombLSN+100, 0)
				require.True(t, tbl2.tombstones.HasAny(), "evictedShallowTombSafeLSN must pin tombstones before MaintainCold sweep")

				// Run MaintainCold with walOldestRetainedLSN > safeBefore: sweeps evicted shallow pointer,
				// flushes Pebble durably, and advances evictedShallowTombSafeLSN!
				_, err = tbl2.MaintainCold(ctx, clk.NowMS(), tombLSN+100, 0)
				require.NoError(t, err)
				require.Greater(t, tbl2.minShallowTombSafeLSN(), safeBefore, "MaintainCold sweep+flush must advance evictedShallowTombSafeLSN")

				// Claim the surviving tail-2 item cleanly!
				claim, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:     p,
					MaxItems:    2,
					LookaheadMS: 1000,
					OwnerID:     [16]byte{1},
				})
				require.NoError(t, err)
				require.Len(t, claim.Items, 1)
				require.Equal(t, "tail-2", string(claim.Items[0].ItemID))
			}
		})
	}
}

// TestEvictableReady_EvictedCancelRace_DirtyTrim_DefragAndScrubProtection verifies:
//   - evicted CancelPointer racing hydration + post-cancel enqueue;
//   - MaintainCold dirty-trimming of evicted shallow 'q' and ODirect FIFO pointers;
//   - DefragStepItems DroppedFIFOByPtr on evicted ODirect pointers;
//   - ScrubStepWithPtrMeta protection of live evicted 'q' records.
func TestEvictableReady_EvictedCancelRace_DirtyTrim_DefragAndScrubProtection(t *testing.T) {
	ctx := context.Background()

	t.Run("EvictedCancelRaceWithHydrationAndPostCancelEnqueue", func(t *testing.T) {
		tbl, clk, _, rawIdx, lockIdx, log := openEvictableReadyStack(t, 6001, true, func(o *TableOptions) {
			o.MaxHotDRAMBytes = 64 << 20
			o.MaxKHot = 4
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)

		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 88, 1, 1, 1)
		gidOld := makeULIDGroupID(baseMS, 1)

		enqueueReadyJob(t, tbl, p, "pre-cancel-1", gidOld, baseMS+10, []byte("old-1"))
		enqueueReadyJob(t, tbl, p, "pre-cancel-2", gidOld, baseMS+20, []byte("old-2"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

		// Disable AutoPersist before CancelPointer so coldOpDropPtr stays queued and hydration races it!
		log.AutoPersist = false
		require.NoError(t, tbl.CancelPointer(ctx, p))
		cancelLSN := tbl.Stats().CommittedLSN
		require.True(t, tbl.hasEvictedPtrCancelPending(p.PointerHash()))

		// Simulate pointer tombstone reclamation before coldOpDropPtr drains, then run a real
		// post-cancel Enqueue on p (creating an unhydrated delta with 1 post-cancel hot item)
		// so hydration MUST retire pre-cancel 'p' while preserving the post-cancel hot item.
		tbl.tombstones.GC(0, cancelLSN+1, 0)
		gidNew := makeULIDGroupID(baseMS+1000, 2)
		postResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: p,
			GroupID: gidNew,
			ItemID:  []byte("post-cancel-hot-1"),
			AtMS:    baseMS + 5,
			Payload: []byte("fresh"),
		})
		require.NoError(t, err)
		postLSN := postResp.LSN
		require.Equal(t, int64(1), tbl.unhydratedDeltaCount.Load())

		// Hydrate BEFORE coldOpDropPtr drains: must retire 'p'+'s'+'r', subtract pre-cancel
		// items once, and preserve the post-cancel hot item untouched!
		tbl.coldGateMu.Lock()
		hyd, err := tbl.hydratePointerUnderColdGateLocked(p)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.True(t, hyd)
		require.Equal(t, int64(0), tbl.evictedReadyPtrCount.Load())
		require.Equal(t, int64(0), tbl.evictedShallowPtrCount.Load())
		require.Equal(t, int64(0), tbl.evictedShallowItemCount.Load())
		require.Equal(t, int64(0), tbl.Stats().ColdItemCount)
		require.Equal(t, int64(1), tbl.Stats().HotItemCount)
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)
		require.False(t, tbl.hasEvictedPtrCancelPending(p.PointerHash()))

		// Now persist and drain coldOpDropPtr: must be a clean idempotent no-op (no double-decrement!).
		log.AutoPersist = true
		tbl.SetPersistedCommitLSN(postLSN)
		tbl.coldGateMu.Lock()
		tbl.drainPendingColdOpsUnderGateLocked()
		tbl.coldGateMu.Unlock()
		require.Equal(t, int64(0), tbl.Stats().ColdItemCount)
		require.Equal(t, int64(1), tbl.Stats().HotItemCount)
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)

		// Claim the surviving post-cancel item.
		claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     p,
			MaxItems:    4,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{1},
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		require.Equal(t, "post-cancel-hot-1", string(claim.Items[0].ItemID))
		_ = rawIdx
	})

	t.Run("MaintainColdDirtyTrimEvictedShallowAndODirect", func(t *testing.T) {
		for _, disableShallow := range []bool{false, true} {
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 6002, true, func(o *TableOptions) {
				o.MaxHotDRAMBytes = 64 << 20
				o.MaxKHot = 4
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
				o.DisableShallowColdFIFO = disableShallow
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			p := makeTestPointerKey(1, 2, 3, 89, 1, 1, 1)
			gid := makeULIDGroupID(baseMS, 1)

			r1 := enqueueReadyJob(t, tbl, p, "trim-1", gid, baseMS+10, []byte("a"))
			enqueueReadyJob(t, tbl, p, "trim-2", gid, baseMS+50, []byte("b"))
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

			// Cancel head item by ID (marks st.coldDirtyPtrs[p.PointerHash()] without hydrating!).
			require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    p,
				GroupID:    gid,
				ItemIDHash: r1.ItemIDHash,
			}))
			tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

			// MaintainCold trims the dead head item on the EVICTED pointer; a second pass
			// confirms 0 remaining dead head items and clears coldDirtyPtrs.
			mStats, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			require.Equal(t, 1, mStats.FIFOItemsTrimmed)
			_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
			require.Equal(t, int64(1), tbl.evictedColdItemCount.Load())
			require.Equal(t, int64(1), tbl.Stats().BacklogSize)

			st := tbl.stripeOf(p)
			st.mu.Lock()
			_, stillDirty := st.coldDirtyPtrs[p.PointerHash()]
			st.mu.Unlock()
			require.False(t, stillDirty, "dirty evicted FIFO pointer must be cleared after MaintainCold trim")

			ready, err := tbl.ReadyPointersErr()
			require.NoError(t, err)
			require.Len(t, ready, 1)
			require.Equal(t, baseMS+50, ready[0].MinAtMS)
			require.Equal(t, int64(1), ready[0].Count)
		}
	})

	t.Run("DefragDroppedFIFOOnEvictedODirectPointer", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(6003))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 8 << 10,
			MaxStagingBytes:       64 << 10,
		})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/evict-defrag-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = pIdx.Close() }()

		lockIdx := &lockAssertingColdIndex{ColdIndex: pIdx}
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cq,
			ColdIndex:              lockIdx,
			MaxHotDRAMBytes:        64 << 20,
			MaxKHot:                4,
			MinKHot:                0,
			AllowZeroMinKHot:       true,
			DisableShallowColdFIFO: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		lockIdx.tbl = tbl
		lockIdx.armed.Store(true)
		defer func() {
			lockIdx.armed.Store(false)
			_ = tbl.Close()
		}()

		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 90, 1, 1, 1)
		gid := makeULIDGroupID(baseMS, 1)

		// Enqueue 14 x 4 KiB items so ODirect promotes into a dedicated 0x10 block,
		// spill & evict p into 'p'/'s'/'r', then seal via PinSnapshotWithHandle!
		const totalItems = 14
		var ids []queue.ItemKey
		for i := range totalItems {
			r := enqueueReadyJob(t, tbl, p, string(rune('a'+i))+"-item", gid, baseMS+int64((i+1)*10), make([]byte, 4<<10))
			ids = append(ids, r.ItemIDHash)
		}
		require.NoError(t, tbl.spillForArenaHeadroom())
		ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)
		_, _, _, unpin, err := cq.PinSnapshotWithHandle(ckpt.CheckpointLSN)
		require.NoError(t, err)
		unpin()

		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
		require.Equal(t, int64(totalItems), tbl.evictedColdItemCount.Load())

		// Cancel items 1..13 (leaving head item 0 live, so live ratio < 10% and TrimDeadHead trims 0,
		// forcing DefragStepItems to rewrite the sealed dedicated block and emit DroppedFIFOByPtr!).
		for i := 1; i < totalItems; i++ {
			require.NoError(t, tbl.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    p,
				GroupID:    gid,
				ItemIDHash: ids[i],
			}))
			tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
		}

		// Run MaintainCold (step 3 DefragStepItems drops the dead non-head items via DroppedFIFOByPtr).
		var totalDefrag int
		for range 8 {
			ms, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			totalDefrag += ms.DefragReclaimed
			if tbl.evictedColdItemCount.Load() == 1 {
				break
			}
		}
		require.Greater(t, totalDefrag, 0, "expected DefragStepItems to reclaim sparse evicted dedicated block")
		require.Equal(t, int64(1), tbl.evictedColdItemCount.Load(), "DefragStepItems must decrement evicted ODirect pointer count")
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

		// Claim the single remaining live item.
		claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     p,
			MaxItems:    4,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{1},
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		require.Equal(t, ids[0], claim.Items[0].ItemIDHash)

		lockIdx.mu.Lock()
		require.Empty(t, lockIdx.errs)
		lockIdx.mu.Unlock()
	})

	t.Run("ScrubProtectsLiveEvictedShallowRecords", func(t *testing.T) {
		tbl, clk, _, rawIdx, lockIdx, _ := openEvictableReadyStack(t, 6004, true, func(o *TableOptions) {
			o.MaxHotDRAMBytes = 64 << 20
			o.MaxKHot = 4
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)

		baseMS := clk.NowMS()
		pLive := makeTestPointerKey(1, 2, 3, 91, 1, 1, 1)
		pDrop := makeTestPointerKey(1, 2, 3, 91, 1, 1, 2)
		gid := makeULIDGroupID(baseMS, 1)

		enqueueReadyJob(t, tbl, pLive, "keep-1", gid, baseMS+10, []byte("keep"))
		enqueueReadyJob(t, tbl, pDrop, "drop-1", gid, baseMS+20, []byte("drop"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(2), tbl.evictedShallowPtrCount.Load())

		// Cancel pDrop so unscrubbedDropLSN > 0 triggers a ColdIndex background scrub pass after checkpoint!
		require.NoError(t, tbl.CancelPointer(ctx, pDrop))
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

		_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)
		require.Equal(t, int64(1), tbl.evictedShallowPtrCount.Load())

		// Run MaintainCold scrub pass; scrub MUST actually complete and clear unscrubbedDropLSN,
		// while evicted pLive's 'q' record MUST survive scrub!
		require.Greater(t, tbl.unscrubbedDropLSN.Load(), uint64(0), "expected unscrubbedDropLSN > 0 before scrub")
		scrubPasses := 0
		for range 8 {
			ms, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			scrubPasses += ms.ColdIdxScrubPasses
			if tbl.unscrubbedDropLSN.Load() == 0 {
				break
			}
		}
		require.Greater(t, scrubPasses, 0, "expected MaintainCold to complete a ColdIndex scrub pass")
		require.Equal(t, uint64(0), tbl.unscrubbedDropLSN.Load(), "expected scrub pass to clear unscrubbedDropLSN")
		maxValid, aborted := tbl.coldIdxReadState()
		qItems, err := rawIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
			PointerHash: pLive.PointerHash(),
			Lane:        coldqueue.LaneNormal,
			Limit:       16,
		}, maxValid, aborted)
		require.NoError(t, err)
		require.Len(t, qItems, 1, "scrub must protect live evicted 'q' records")
		require.Equal(t, "keep-1", string(qItems[0].Item.ItemID))
	})
}

// TestEvictableReady_DiskOnlyScopePauseUnpauseWake verifies that pausing and
// unpausing L1..L4 scopes whose ready pointers are completely evicted to disk
// filters ReadyPointersErr, fast-fails ClaimBatch without hydrating, bumps
// ReadyGen, and wakes parked ReadyHub waiters via NotifyExternalReady.
func TestEvictableReady_DiskOnlyScopePauseUnpauseWake(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	tbl, _, _, _, lockIdx, _ := openEvictableReadyStack(t, 7001, true, func(o *TableOptions) {
		o.Clock = clk
		o.Observer = hub
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	p := makeTestPointerKey(11, 22, 33, 44, 1, 1, 1)
	nowMS := clk.NowMS()
	gid := makeULIDGroupID(nowMS, 1)

	enqueueReadyJob(t, tbl, p, "disk-only-1", gid, nowMS-10, []byte("body"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Clear ReadyHub so the waiter parks solely waiting for NotifyExternalReady.
	hub.SyncReady(nil)

	var pauseVer uint64
	for _, tc := range []struct {
		level   uint8
		scopeID [16]byte
	}{
		{queue.ScopeLevelL1, p.Scope.L1},
		{queue.ScopeLevelL2, p.Scope.L2},
		{queue.ScopeLevelL3, p.Scope.L3},
		{queue.ScopeLevelL4, p.Scope.L4},
	} {
		// Pause scope while pointer is evicted on disk.
		pauseVer++
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   tc.level,
			ScopeID: tc.scopeID,
			Version: pauseVer,
		}))

		// ReadyPointersErr must exclude the paused disk-only pointer.
		readyPaused, err := tbl.ReadyPointersErr()
		require.NoError(t, err)
		require.Empty(t, readyPaused)

		// ClaimBatch must fast-fail WITHOUT hydrating the evicted pointer!
		claimPaused, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:  p,
			MaxItems: 1,
			OwnerID:  [16]byte{1},
		})
		require.NoError(t, err)
		require.Empty(t, claimPaused.Items)
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load(), "paused ClaimBatch must not hydrate evicted pointer")

		// Park a waiter on ReadyHub and unpause the disk-only scope.
		waitDone := make(chan error, 1)
		go func() {
			waitDone <- hub.WaitForReady(ctx, 0, 0, 5*time.Second)
		}()
		require.Eventually(t, func() bool { return hub.WaiterCount() == 1 }, time.Second, time.Millisecond)

		genBefore := tbl.ReadyGen()
		pauseVer++
		require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
			Level:   tc.level,
			ScopeID: tc.scopeID,
			Version: pauseVer,
		}))
		require.Greater(t, tbl.ReadyGen(), genBefore, "UnpauseScope must bump ReadyGen for disk-only evicted pointers")

		select {
		case wErr := <-waitDone:
			require.NoError(t, wErr, "NotifyExternalReady must wake parked ReadyHub waiter on disk-only unpause")
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for disk-only unpause wake at level %d", tc.level)
		}

		// ReadyPointersErr must now include the evicted ready pointer again.
		readyUnpaused, err := tbl.ReadyPointersErr()
		require.NoError(t, err)
		require.Len(t, readyUnpaused, 1)
		require.Equal(t, p, readyUnpaused[0].Pointer)
	}

	// Finally ClaimBatch hydrates and claims the item.
	claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  p,
		MaxItems: 1,
		OwnerID:  [16]byte{1},
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	require.Equal(t, "disk-only-1", string(claim.Items[0].ItemID))
}

// TestReadyPointers_MergeDeltaEvicted_PeekAndFollowerClaim verifies:
//   - ReadyPointersErr merges DRAM + unhydrated deltas + evicted ready pointers cleanly;
//   - SyncReadyHub runs off-cmu ColdIndex scan and populates ReadyHub with evicted pointers;
//   - transient and persistent ErrColdIndexDraining behavior on ReadyPointersErr;
//   - PeekPointer reads evicted shallow 'q' and evicted ODirect pointers;
//   - follower applyClaimLocked works on both evicted ODirect and evicted shallow 'q' pointers.
func TestReadyPointers_MergeDeltaEvicted_PeekAndFollowerClaim(t *testing.T) {
	ctx := context.Background()

	t.Run("MergedReadyPointers_SyncReadyHub_DrainingAndPeek", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(8001))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		cache := pebble.NewCache(4 << 20)
		defer cache.Unref()
		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/merge-ready-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = rawIdx.Close() }()

		faultIdx := &failingWriteBatchColdIndex{ColdIndex: rawIdx}
		lockIdx := &lockAssertingColdIndex{ColdIndex: faultIdx}
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:              1,
			Log:                 log,
			Clock:               clk,
			Cold:                cq,
			ColdIndex:           lockIdx,
			MaxHotDRAMBytes:     64 << 20,
			MaxKHot:             4,
			MinKHot:             0,
			AllowZeroMinKHot:    true,
			ShallowColdMaxBytes: 1024, // small threshold so large payload uses ODirect
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		lockIdx.tbl = tbl
		lockIdx.armed.Store(true)
		defer func() {
			lockIdx.armed.Store(false)
			_ = tbl.Close()
		}()

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)

		pEvictShallow := makeTestPointerKey(1, 2, 3, 10, 1, 1, 1)
		pEvictODirect := makeTestPointerKey(1, 2, 3, 10, 1, 1, 2)
		pDeltaEarlierCold := makeTestPointerKey(1, 2, 3, 10, 1, 1, 3)
		pDeltaEarlierHot := makeTestPointerKey(1, 2, 3, 10, 1, 1, 4)
		pDeltaParked := makeTestPointerKey(1, 2, 3, 10, 1, 1, 5)
		pPausedEvicted := makeTestPointerKey(1, 2, 3, 99, 1, 1, 6)
		pDRAM := makeTestPointerKey(1, 2, 3, 10, 1, 1, 7)

		enqueueReadyJob(t, tbl, pEvictShallow, "sh-1", gid, baseMS+100, []byte("small"))
		enqueueReadyJob(t, tbl, pEvictODirect, "od-1", gid, baseMS+110, make([]byte, 2048))
		enqueueReadyJob(t, tbl, pDeltaEarlierCold, "dc-cold", gid, baseMS+120, []byte("small"))
		enqueueReadyJob(t, tbl, pDeltaEarlierHot, "dh-cold", gid, baseMS+300, []byte("small"))
		enqueueReadyJob(t, tbl, pDeltaParked, "dp-cold", gid, baseMS+130, []byte("small"))
		enqueueReadyJob(t, tbl, pPausedEvicted, "paused-1", gid, baseMS+140, []byte("small"))

		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(6), tbl.evictedReadyPtrCount.Load())

		// Pause pPausedEvicted's scope.
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: pPausedEvicted.Scope.L4,
			Version: 1,
		}))

		// Create deltas + pure DRAM pointer.
		enqueueReadyJob(t, tbl, pDeltaEarlierCold, "dc-hot", gid, baseMS+500, []byte("hot"))
		enqueueReadyJob(t, tbl, pDeltaEarlierHot, "dh-hot", gid, baseMS+50, []byte("hot"))
		require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: pDeltaParked, WakeAtMS: baseMS + 60_000}))
		enqueueReadyJob(t, tbl, pDRAM, "dram-1", gid, baseMS+40, []byte("dram"))

		// Verify PeekPointer on evicted shallow 'q' and evicted ODirect pointers!
		peekSh, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: pEvictShallow, MaxItems: 8})
		require.NoError(t, err)
		require.Len(t, peekSh, 1)
		require.Equal(t, "sh-1", string(peekSh[0].ItemID))

		peekOD, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: pEvictODirect, MaxItems: 8})
		require.NoError(t, err)
		require.Len(t, peekOD, 1)
		require.Equal(t, "od-1", string(peekOD[0].ItemID))

		// Verify PeekPointer on unhydrated shallow delta merges hot + evicted 'q'!
		peekDelta, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: pDeltaEarlierCold, MaxItems: 8})
		require.NoError(t, err)
		require.Len(t, peekDelta, 2)
		require.Equal(t, "dc-cold", string(peekDelta[0].ItemID))
		require.Equal(t, "dc-hot", string(peekDelta[1].ItemID))

		// Verify ReadyPointersErr merges everything accurately without duplicates!
		ready, err := tbl.ReadyPointersErr()
		require.NoError(t, err)
		byPtr := make(map[queue.PointerKey]queue.ReadyEvent, len(ready))
		for _, ev := range ready {
			require.NotContains(t, byPtr, ev.Pointer, "ReadyPointersErr must not return duplicate pointers")
			byPtr[ev.Pointer] = ev
		}
		require.Len(t, byPtr, 5, "expected 5 ready pointers (excluding paused evicted and parked delta)")
		require.Equal(t, baseMS+100, byPtr[pEvictShallow].MinAtMS)
		require.Equal(t, int64(1), byPtr[pEvictShallow].Count)
		require.Equal(t, baseMS+110, byPtr[pEvictODirect].MinAtMS)
		require.Equal(t, int64(1), byPtr[pEvictODirect].Count)
		require.Equal(t, baseMS+120, byPtr[pDeltaEarlierCold].MinAtMS, "merged delta must keep earlier cold MinAtMS")
		require.Equal(t, int64(2), byPtr[pDeltaEarlierCold].Count, "merged delta must sum hot + cold counts")
		require.Equal(t, baseMS+50, byPtr[pDeltaEarlierHot].MinAtMS, "merged delta must keep earlier hot MinAtMS")
		require.Equal(t, int64(2), byPtr[pDeltaEarlierHot].Count)
		require.Equal(t, baseMS+40, byPtr[pDRAM].MinAtMS)
		require.NotContains(t, byPtr, pDeltaParked)
		require.NotContains(t, byPtr, pPausedEvicted)

		// Verify SyncReadyHub seeds ReadyHub with all 5 pointers off-cmu!
		hub := NewReadyHub(clk, 0, 0)
		defer hub.Close()
		tbl.SyncReadyHub(hub)
		hub.mu.Lock()
		require.Len(t, hub.ready, 5)
		require.Equal(t, baseMS+100, hub.ready[pEvictShallow].minAtMS)
		require.Equal(t, baseMS+120, hub.ready[pDeltaEarlierCold].minAtMS)
		hub.mu.Unlock()

		// Transient ErrColdIndexDraining (2 failures) must retry and succeed.
		faultIdx.failScanReady.Store(2)
		readyRetry, err := tbl.ReadyPointersErr()
		require.NoError(t, err)
		require.Len(t, readyRetry, 5)

		// Persistent ErrColdIndexDraining must surface as an error from ReadyPointersErr.
		faultIdx.failScanReady.Store(-1)
		_, err = tbl.ReadyPointersErr()
		require.ErrorIs(t, err, ErrColdIndexDraining)
		faultIdx.failScanReady.Store(0)

		lockIdx.mu.Lock()
		require.Empty(t, lockIdx.errs, "ZERO ColdIndex calls may execute under cmu or stripe.mu")
		lockIdx.mu.Unlock()
	})

	t.Run("FollowerApplyClaimOnEvictedColdFIFO", func(t *testing.T) {
		for _, disableShallow := range []bool{false, true} {
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))

			mkNode := func(seed uint64) (*Table, *LocalLog) {
				coldFS := sim.NewSimFS(sim.NewRand(seed))
				coldFS.SetRequireAlignedIO(coldqueue.PageSize)
				cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
				require.NoError(t, err)
				t.Cleanup(func() { _ = cq.Close() })
				cache := pebble.NewCache(4 << 20)
				t.Cleanup(cache.Unref)
				pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/follower-claim-idx",
					FS:            vfs.NewMem(),
					Cache:         cache,
					MemTableBytes: 2 << 20,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = pIdx.Close() })
				l := NewLocalLog()
				tbl, err := NewTable(TableOptions{
					VShard:                 1,
					Log:                    l,
					Clock:                  clk,
					Cold:                   cq,
					ColdIndex:              pIdx,
					MaxHotDRAMBytes:        64 << 20,
					MaxKHot:                4,
					MinKHot:                0,
					AllowZeroMinKHot:       true,
					DisableShallowColdFIFO: disableShallow,
				})
				require.NoError(t, err)
				l.BindTable(tbl)
				t.Cleanup(func() { _ = tbl.Close() })
				return tbl, l
			}

			leader, _ := mkNode(8101)
			follower, _ := mkNode(8102)

			p := makeTestPointerKey(1, 2, 3, 50, 1, 1, 1)
			nowMS := clk.NowMS()
			gid := makeULIDGroupID(nowMS, 1)

			type walRec struct {
				lsn     uint64
				payload []byte
			}
			var records []walRec
			replicateUpTo := func(targetLSN uint64) {
				for _, r := range records {
					if r.lsn <= follower.AppliedLSN() || r.lsn > targetLSN {
						continue
					}
					require.NoError(t, follower.AddReplicated(r.lsn, r.payload))
					follower.AdvanceCommit(r.lsn)
					require.NoError(t, follower.LastApplyError())
					follower.SetPersistedCommitLSN(r.lsn)
				}
			}

			// Enqueue 2 items on leader and replicate both to follower so we verify both
			// trimming the superseded item AND preserving the surviving cold item.
			enq1, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer: p,
				GroupID: gid,
				ItemID:  []byte("evicted-claim-1"),
				AtMS:    nowMS - 20,
				Payload: []byte("hello-1"),
			})
			require.NoError(t, err)
			leader.SetPersistedCommitLSN(enq1.LSN)
			records = append(records, walRec{
				lsn: enq1.LSN,
				payload: AppendMutations(nil, []Mutation{{
					Op:         OpEnqueue,
					Pointer:    p,
					GroupID:    gid,
					ItemIDHash: enq1.ItemIDHash,
					ItemID:     []byte("evicted-claim-1"),
					Payload:    []byte("hello-1"),
					AtMS:       nowMS - 20,
					NowMS:      nowMS,
				}}),
			})
			enq2, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer: p,
				GroupID: gid,
				ItemID:  []byte("evicted-claim-2"),
				AtMS:    nowMS - 10,
				Payload: []byte("hello-2"),
			})
			require.NoError(t, err)
			leader.SetPersistedCommitLSN(enq2.LSN)
			records = append(records, walRec{
				lsn: enq2.LSN,
				payload: AppendMutations(nil, []Mutation{{
					Op:         OpEnqueue,
					Pointer:    p,
					GroupID:    gid,
					ItemIDHash: enq2.ItemIDHash,
					ItemID:     []byte("evicted-claim-2"),
					Payload:    []byte("hello-2"),
					AtMS:       nowMS - 10,
					NowMS:      nowMS,
				}}),
			})
			replicateUpTo(enq2.LSN)

			// Both leader and follower spill & evict the ready cold-FIFO pointer!
			require.NoError(t, leader.spillForArenaHeadroom())
			require.NoError(t, follower.spillForArenaHeadroom())
			require.Equal(t, int64(1), leader.evictedReadyPtrCount.Load())
			require.Equal(t, int64(1), follower.evictedReadyPtrCount.Load())
			require.Equal(t, int64(2), follower.evictedColdItemCount.Load())

			// Leader hydrates, refills, and claims item 1!
			claimResp, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  p,
				MaxItems: 1,
				OwnerID:  [16]byte{9},
			})
			require.NoError(t, err)
			require.Len(t, claimResp.Items, 1)
			ci := claimResp.Items[0]
			claimLSN := leader.AppliedLSN()

			// Follower replays OpClaim while p is STILL EVICTED (st.ptrs[p] == nil)!
			claimPayload := AppendMutations(nil, []Mutation{{
				Op:             OpClaim,
				Pointer:        p,
				GroupID:        ci.GroupID,
				ItemIDHash:     ci.ItemIDHash,
				ItemID:         ci.ItemID,
				Payload:        ci.Payload,
				AtMS:           ci.AtMS,
				EnqueueLSN:     ci.EnqueueLSN,
				ExpectedMutLSN: ci.EnqueueLSN,
				LeaseToken:     ci.LeaseToken,
				LeaseExpiresAt: ci.LeaseExpiresAtMS,
				OwnerID:        [16]byte{9},
				NowMS:          nowMS,
			}})
			records = append(records, walRec{lsn: claimLSN, payload: claimPayload})
			replicateUpTo(claimLSN)

			// Follower MUST have claimed the item into InProg, created an unhydrated delta,
			// marked pointer dirty, and recorded superseded LSN!
			require.Equal(t, int64(1), follower.Stats().InProgCount)
			_, validLease := follower.inProg.Validate(ci.ItemIDHash, ci.LeaseToken)
			require.True(t, validLease, "follower must have an active lease after replaying OpClaim on evicted FIFO pointer")
			require.Equal(t, int64(1), follower.unhydratedDeltaCount.Load())

			// Call MaintainCold DIRECTLY while follower still has the unhydrated delta (BEFORE
			// any SpillAndCheckpoint): Step 1 must hydrate the delta, trim the superseded copy,
			// preserve exact count conservation (1 surviving cold item), and retire 'p'/'s'/'r'.
			ms, err := follower.MaintainCold(ctx, clk.NowMS(), 0, 0)
			require.NoError(t, err)
			require.Equal(t, 1, ms.FIFOItemsTrimmed)
			require.Equal(t, int64(0), follower.unhydratedDeltaCount.Load())
			require.Equal(t, int64(0), follower.evictedReadyPtrCount.Load())
			require.Equal(t, int64(0), follower.evictedColdItemCount.Load())
			require.Equal(t, int64(1), follower.Stats().ColdItemCount)
			require.Equal(t, int64(1), follower.Stats().BacklogSize)
			require.Equal(t, int64(1), follower.Stats().InProgCount)

			// Verify surviving item 2 is still claimable on follower.
			claim2, err := follower.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  p,
				MaxItems: 2,
				OwnerID:  [16]byte{9},
			})
			require.NoError(t, err)
			require.Len(t, claim2.Items, 1)
			require.Equal(t, "evicted-claim-2", string(claim2.Items[0].ItemID))
			require.Equal(t, int64(0), follower.Stats().BacklogSize)
		}
	})
}

// TestCheckpointV5_RoundTripAndRestoreValidation verifies 0x13 v5 encoding,
// backward-compatible v1-v4 encoding when v5 fields are zero, v5 decode bounds
// checks, CutBinding v4 count validation, and live 'r'/'s'/'q' restore checks.
func TestCheckpointV5_RoundTripAndRestoreValidation(t *testing.T) {
	ctx := context.Background()

	// 1. Codec backward compatibility: v1-v4 encoding preserved when v5 fields are zero.
	v4Snap := ckptSnapshot{
		NextLeaseToken:        10,
		EvictedColdPtrCount:   1,
		EvictedColdItemCount:  2,
		EvictedColdWheelCount: 2,
		ColdIdxCutID:          [16]byte{1, 2, 3, 4},
	}
	rawV4 := encodeCheckpointPayload(&v4Snap)
	require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(rawV4[4:6]))
	decV4, err := decodeCheckpointPayload(rawV4)
	require.NoError(t, err)
	require.Equal(t, int64(0), decV4.EvictedReadyPtrCount)

	// 2. Codec round-trip + malformed bounds rejection.
	v5Snap := ckptSnapshot{
		NextLeaseToken:            10,
		EvictedColdPtrCount:       3,
		EvictedColdItemCount:      10,
		EvictedColdWheelCount:     2,
		ColdIdxCutID:              [16]byte{5, 6, 7, 8},
		EvictedReadyPtrCount:      2,
		EvictedShallowPtrCount:    1,
		EvictedShallowItemCount:   4,
		EvictedShallowTombSafeLSN: 42,
	}
	rawV5 := encodeCheckpointPayload(&v5Snap)
	require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(rawV5[4:6]))
	decV5, err := decodeCheckpointPayload(rawV5)
	require.NoError(t, err)
	require.Equal(t, v5Snap.EvictedReadyPtrCount, decV5.EvictedReadyPtrCount)
	require.Equal(t, v5Snap.EvictedShallowPtrCount, decV5.EvictedShallowPtrCount)
	require.Equal(t, v5Snap.EvictedShallowItemCount, decV5.EvictedShallowItemCount)
	require.Equal(t, v5Snap.EvictedShallowTombSafeLSN, decV5.EvictedShallowTombSafeLSN)

	badCases := []ckptSnapshot{
		// EvictedReadyPtrCount > EvictedColdPtrCount
		{EvictedColdPtrCount: 1, EvictedColdItemCount: 2, EvictedReadyPtrCount: 2, ColdIdxCutID: [16]byte{1}},
		// EvictedReadyPtrCount > EvictedColdItemCount - EvictedColdWheelCount
		{EvictedColdPtrCount: 3, EvictedColdItemCount: 3, EvictedColdWheelCount: 2, EvictedReadyPtrCount: 2, ColdIdxCutID: [16]byte{1}},
		// EvictedShallowPtrCount > EvictedColdPtrCount
		{EvictedColdPtrCount: 1, EvictedColdItemCount: 2, EvictedShallowPtrCount: 2, EvictedShallowItemCount: 2, ColdIdxCutID: [16]byte{1}},
		// EvictedShallowPtrCount > EvictedShallowItemCount
		{EvictedColdPtrCount: 3, EvictedColdItemCount: 5, EvictedShallowPtrCount: 3, EvictedShallowItemCount: 2, ColdIdxCutID: [16]byte{1}},
		// EvictedShallowItemCount + EvictedColdWheelCount > EvictedColdItemCount
		{EvictedColdPtrCount: 2, EvictedColdItemCount: 5, EvictedColdWheelCount: 3, EvictedShallowPtrCount: 1, EvictedShallowItemCount: 3, ColdIdxCutID: [16]byte{1}},
		// EvictedShallowPtrCount == 0 && EvictedShallowItemCount > 0
		{EvictedColdPtrCount: 1, EvictedColdItemCount: 2, EvictedShallowPtrCount: 0, EvictedShallowItemCount: 1, ColdIdxCutID: [16]byte{1}},
	}
	for i, bc := range badCases {
		rawBad := encodeCheckpointPayload(&bc)
		_, dErr := decodeCheckpointPayload(rawBad)
		require.ErrorIs(t, dErr, errBadCheckpoint, "bad v5 case %d must be rejected", i)
	}

	// 3. Full checkpoint + restore with evicted shallow + evicted ODirect + evicted wheel pointers.
	tbl, clk, cq, rawIdx, _, _ := openEvictableReadyStack(t, 9001, true, func(o *TableOptions) {
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
		o.ShallowColdMaxBytes = 1024
	})
	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)

	pSh := makeTestPointerKey(1, 2, 3, 30, 1, 1, 1)
	pOD := makeTestPointerKey(1, 2, 3, 30, 1, 1, 2)
	pWh := makeTestPointerKey(1, 2, 3, 30, 1, 1, 3)

	enqueueReadyJob(t, tbl, pSh, "ckpt-sh-1", gid, baseMS+10, []byte("small"))
	enqueueReadyJob(t, tbl, pOD, "ckpt-od-1", gid, baseMS+20, make([]byte, 2048))
	enqueueReadyJob(t, tbl, pWh, "ckpt-wh-1", gid, baseMS+time.Hour.Milliseconds(), []byte("wheel"))
	require.NoError(t, tbl.spillForArenaHeadroom())

	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, ckptVersion, binary.LittleEndian.Uint16(ckpt.Payload[4:6]))

	snapDec, err := decodeCheckpointPayload(ckpt.Payload)
	require.NoError(t, err)
	require.Equal(t, int64(3), snapDec.EvictedColdPtrCount)
	require.Equal(t, int64(2), snapDec.EvictedReadyPtrCount)
	require.Equal(t, int64(1), snapDec.EvictedShallowPtrCount)
	require.Equal(t, int64(1), snapDec.EvictedShallowItemCount)

	// Verify durable CutBinding matches all v5 fields.
	binding, found, err := rawIdx.GetCheckpointCut(snapDec.ColdIdxCommittedEpoch)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, int64(2), binding.EvictedReadyPtrCount)
	require.Equal(t, int64(1), binding.EvictedShallowPtrCount)
	require.Equal(t, int64(1), binding.EvictedShallowItemCount)

	// Clean restore into a fresh Table succeeds and preserves ReadyPointersErr + ClaimBatch.
	mkFresh := func(idx ColdIndex) *Table {
		l := NewLocalLog()
		ft, fErr := NewTable(TableOptions{
			VShard:           1,
			Log:              l,
			Clock:            clk,
			Cold:             cq,
			ColdIndex:        idx,
			MaxKHot:          4,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, fErr)
		l.BindTable(ft)
		t.Cleanup(func() { _ = ft.Close() })
		return ft
	}

	restored := mkFresh(rawIdx)
	require.NoError(t, restored.RestoreFromCheckpoint(ckpt))
	require.Equal(t, int64(2), restored.evictedReadyPtrCount.Load())
	require.Equal(t, int64(1), restored.evictedShallowPtrCount.Load())
	require.Equal(t, int64(1), restored.evictedShallowItemCount.Load())
	require.Greater(t, restored.minShallowTombSafeLSN(), uint64(0))

	ready, err := restored.ReadyPointersErr()
	require.NoError(t, err)
	require.Len(t, ready, 2)

	// 4. Restore rejection on mismatched CutBinding counts, missing 'r'/'s', or missing 'q'.
	t.Run("RejectMismatchedCutBinding", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*ColdCheckpointCutBinding)
		}{
			{
				name:   "EvictedReadyPtrCount",
				mutate: func(b *ColdCheckpointCutBinding) { b.EvictedReadyPtrCount = 1 },
			},
			{
				name:   "EvictedShallowPtrCount",
				mutate: func(b *ColdCheckpointCutBinding) { b.EvictedShallowPtrCount = 2 },
			},
			{
				name:   "EvictedShallowItemCount",
				mutate: func(b *ColdCheckpointCutBinding) { b.EvictedShallowItemCount = 2 },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				badIdx := NewMemColdIndex()
				defer func() { _ = badIdx.Close() }()
				badBinding := binding
				tc.mutate(&badBinding)
				require.NoError(t, badIdx.RecordCheckpointCut(badBinding))
				ft := mkFresh(badIdx)
				require.ErrorIs(t, ft.RestoreFromCheckpoint(ckpt), errBadCheckpoint)
			})
		}
	})

	t.Run("RejectMissingReadyIndexRecords", func(t *testing.T) {
		badIdx := NewMemColdIndex()
		defer func() { _ = badIdx.Close() }()
		// Write 'p' and CutBinding matching ckpt, but ZERO 's'/'r' records!
		require.NoError(t, badIdx.PutPointerMeta(snapDec.ColdIdxCommittedEpoch, []ColdPointerMeta{{
			Pointer:     pSh,
			ColdCount:   1,
			ColdFloorMS: baseMS + 10,
			StorageTier: ColdStorageTierPebble,
		}}))
		require.NoError(t, badIdx.RecordCheckpointCut(binding))
		ft := mkFresh(badIdx)
		err := ft.RestoreFromCheckpoint(ckpt)
		require.ErrorIs(t, err, errBadCheckpoint)
		require.Contains(t, err.Error(), "zero live ready records")
	})

	t.Run("RejectMissingEvictedShallowQRecords", func(t *testing.T) {
		badIdx := NewMemColdIndex()
		defer func() { _ = badIdx.Close() }()
		// Write 'p' + 's' + 'r' + matching CutBinding, but ZERO 'q' records!
		require.NoError(t, badIdx.WriteSpillBatch(snapDec.ColdIdxCommittedEpoch, ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{{
				Pointer:     pSh,
				ColdCount:   1,
				ColdFloorMS: baseMS + 10,
				StorageTier: ColdStorageTierPebble,
			}},
			ReadyPtrs: []ColdReadyPtrEntry{{
				ScopeL4:     pSh.Scope.L4,
				MinAtMS:     baseMS + 10,
				PointerHash: pSh.PointerHash(),
				ColdCount:   1,
			}},
			ReadyScopes: []ColdReadyScopeEntry{{
				Scope:   pSh.Scope,
				MinAtMS: baseMS + 10,
			}},
		}))
		require.NoError(t, badIdx.RecordCheckpointCut(binding))
		ft := mkFresh(badIdx)
		err := ft.RestoreFromCheckpoint(ckpt)
		require.ErrorIs(t, err, errBadCheckpoint)
		require.Contains(t, err.Error(), "zero live shallow FIFO records")
	})
}

// TestEvictableReady_ShallowTombSafeLSNConcurrentEvictHydrateOrdering stresses
// lock-free minShallowTombSafeLSN() concurrently with repeated eviction,
// hydration, and MaintainCold sweeps of the sole shallow pointer under -race.
func TestEvictableReady_ShallowTombSafeLSNConcurrentEvictHydrateOrdering(t *testing.T) {
	ctx := context.Background()
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 9101, true, func(o *TableOptions) {
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	p := makeTestPointerKey(1, 2, 3, 40, 1, 1, 1)
	gid := makeULIDGroupID(baseMS, 1)

	enqueueReadyJob(t, tbl, p, "sole-shallow", gid, baseMS+100, []byte("small"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedShallowPtrCount.Load())
	require.Greater(t, tbl.minShallowTombSafeLSN(), uint64(0))

	var stop atomic.Bool
	var sawZero atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if tbl.minShallowTombSafeLSN() == 0 {
					sawZero.Store(true)
					return
				}
			}
		}()
	}

	for range 40 {
		tbl.coldGateMu.Lock()
		_, err := tbl.hydratePointerUnderColdGateLocked(p)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)

		// Exercise MaintainCold reset check while sole shallow pointer is resident in DRAM.
		_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.NoError(t, err)

		tbl.coldGateMu.Lock()
		_, err = tbl.tryEvictPointerUnderColdGateLocked(p)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
	}
	stop.Store(true)
	wg.Wait()

	require.False(t, sawZero.Load(), "minShallowTombSafeLSN() must never observe 0 while the sole shallow pointer transitions between DRAM and Pebble")
}

// TestEvictableReady_PendingFIFODecsClearedOnCancelAndReconciledOnHydrate
// verifies that pendingEvictedFIFODecs entries retained across a retryable
// ColdIndex fault are cleared on CancelPointer (never double-decrementing
// post-cancel spills) and reconciled immediately on Hydrate (before ClaimBatch).
func TestEvictableReady_PendingFIFODecsClearedOnCancelAndReconciledOnHydrate(t *testing.T) {
	ctx := context.Background()

	setupFaultedBulkCancel := func(t *testing.T, seed uint64) (*Table, *sim.SimClock, *failingWriteBatchColdIndex, queue.PointerKey, [16]byte) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cq.Close() })

		cache := pebble.NewCache(4 << 20)
		t.Cleanup(cache.Unref)
		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/pending-fifo-dec-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawIdx.Close() })

		faultIdx := &failingWriteBatchColdIndex{ColdIndex: rawIdx}
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:           1,
			Log:              log,
			Clock:            clk,
			Cold:             cq,
			ColdIndex:        faultIdx,
			MaxHotDRAMBytes:  64 << 20,
			MaxKHot:          4,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		t.Cleanup(func() { _ = tbl.Close() })

		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 41, 1, 1, 1)
		gid1 := makeULIDGroupID(baseMS-5000, 1)
		gid2 := makeULIDGroupID(baseMS+5000, 2)

		enqueueReadyJob(t, tbl, p, "pre-1", gid1, baseMS+100, []byte("item-1"))
		enqueueReadyJob(t, tbl, p, "pre-2", gid2, baseMS+500, []byte("item-2"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

		faultIdx.failWriteBatch.Store(true)
		require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: p.Scope.L4,
			StartMS:    baseMS - 5010,
			EndMS:      baseMS - 4990,
		}))
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)
		tbl.coldGateMu.Lock()
		tbl.drainPendingColdOpsUnderGateLocked()
		tbl.coldGateMu.Unlock()
		require.Equal(t, int64(1), tbl.pendingFIFODecCount.Load())
		faultIdx.failWriteBatch.Store(false)
		return tbl, clk, faultIdx, p, gid2
	}

	t.Run("CancelPointerClearsPendingDecsBeforePostCancelSpill", func(t *testing.T) {
		tbl, clk, _, p, gid2 := setupFaultedBulkCancel(t, 9201)

		// CancelPointer on the evicted pointer while pendingEvictedFIFODecs is non-empty.
		require.NoError(t, tbl.CancelPointer(ctx, p))
		cancelLSN := tbl.Stats().CommittedLSN
		tbl.SetPersistedCommitLSN(cancelLSN)

		// Drain coldOpDropPtr: must clear pendingEvictedFIFODecs for p!
		tbl.coldGateMu.Lock()
		tbl.drainPendingColdOpsUnderGateLocked()
		tbl.coldGateMu.Unlock()
		require.Equal(t, int64(0), tbl.pendingFIFODecCount.Load())
		require.Equal(t, int64(0), tbl.Stats().BacklogSize)
		require.Equal(t, int64(0), tbl.Stats().ColdItemCount)

		// Reclaim the pointer tombstone cleanly via checkpoint + MaintainCold, then perform
		// a real post-cancel Enqueue + spill + MaintainCold (drainPendingFIFODecs):
		// post-cancel item count must NOT be double-decremented!
		_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
		require.NoError(t, err)
		require.True(t, wrote)
		// Pass 1 clears unscrubbedDropLSN (Step 4); pass 2 resets evictedShallowTombSafeLSN
		// (Step 3b) and reclaims all pointer/bulk tombstones via GCTombstones (Step 5).
		_, err = tbl.MaintainCold(ctx, clk.NowMS(), cancelLSN+100, 0)
		require.NoError(t, err)
		_, err = tbl.MaintainCold(ctx, clk.NowMS(), cancelLSN+100, 0)
		require.NoError(t, err)
		require.False(t, tbl.tombstones.HasAny(), "pointer tombstone must GC cleanly after checkpoint and scrub")

		enqueueReadyJob(t, tbl, p, "post-cancel-spill-1", gid2, clk.NowMS()+50, []byte("fresh"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		_, err = tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.NoError(t, err)
		require.Equal(t, int64(1), tbl.Stats().ColdItemCount)
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)

		claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     p,
			MaxItems:    2,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{1},
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		require.Equal(t, "post-cancel-spill-1", string(claim.Items[0].ItemID))
	})

	t.Run("HydrateReconcilesPendingDecsImmediately", func(t *testing.T) {
		tbl, _, _, p, _ := setupFaultedBulkCancel(t, 9202)

		// hydrate p while pendingEvictedFIFODecs[p] contains the 1 dropped item.
		tbl.coldGateMu.Lock()
		hyd, err := tbl.hydratePointerUnderColdGateLocked(p)
		tbl.coldGateMu.Unlock()
		require.NoError(t, err)
		require.True(t, hyd)
		require.Equal(t, int64(0), tbl.pendingFIFODecCount.Load(), "hydration must reconcile and clear pendingEvictedFIFODecs")
		require.Equal(t, int64(1), tbl.Stats().ColdItemCount)
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)

		st := tbl.stripeOf(p)
		st.mu.Lock()
		ps := st.ptrs[p]
		require.NotNil(t, ps)
		require.Equal(t, int64(1), ps.coldCount)
		require.Greater(t, ps.shallowFIFOBytes, int64(0))
		st.mu.Unlock()

		claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     p,
			MaxItems:    4,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{1},
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		require.Equal(t, "pre-2", string(claim.Items[0].ItemID))
		require.Equal(t, int64(0), claim.RemainingCount)
	})
}

// TestEvictableReady_ConcurrentReEvictionPinnedDuringClaimWork verifies that
// ps.evictPinCount prevents a background eviction loop from racing ClaimBatch /
// ClaimWork between hydration, refill, and claim staging (which would otherwise
// yield RemainingCount=0 and strand the pointer out of ReadyHub).
func TestEvictableReady_ConcurrentReEvictionPinnedDuringClaimWork(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	tbl, _, _, _, lockIdx, _ := openEvictableReadyStack(t, 9301, true, func(o *TableOptions) {
		o.Clock = clk
		o.Observer = hub
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	const numPtrs = 8
	const itemsPerPtr = 6
	totalItems := numPtrs * itemsPerPtr

	for pIdx := range numPtrs {
		ptr := makeTestPointerKey(1, 2, 3, 42, 1, 1, uint64(pIdx+1))
		for j := range itemsPerPtr {
			enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("pin-%d-%d", pIdx, j), gid, baseMS-100+int64(j), []byte("work"))
		}
	}
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(numPtrs), tbl.evictedReadyPtrCount.Load())

	var stopEvict atomic.Bool
	var evictWG sync.WaitGroup
	evictWG.Add(1)
	go func() {
		defer evictWG.Done()
		for !stopEvict.Load() {
			tbl.coldGateMu.Lock()
			_, _ = tbl.evictEligibleColdPointersUnderColdGateLocked(0)
			tbl.coldGateMu.Unlock()
		}
	}()

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		Margin: -1,
	}

	claimed := 0
	for claimed < totalItems {
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			OwnerID:  [16]byte{7},
			MaxItems: 1,
			MaxWait:  200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.NotEmpty(t, resp.Items, "pointer must not be stranded out of ReadyHub after claiming %d/%d items", claimed, totalItems)
		claimed += len(resp.Items)
		for _, it := range resp.Items {
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}))
		}
	}

	stopEvict.Store(true)
	evictWG.Wait()
	require.Equal(t, totalItems, claimed)
	require.Equal(t, int64(0), tbl.Stats().BacklogSize)
	require.Equal(t, int64(0), tbl.evictedReadyPtrCount.Load())
}

// TestEvictableReady_UnparkEvictedDeltaWakesReadyHubAndClaimWork verifies that
// unparking an evicted pointer's parked delta (via UnparkBucket or UnparkExpired)
// bumps ReadyGen, wakes parked ReadyHub waiters via NotifyExternalReady, and
// lets ClaimWork discover and claim the disk-only item.
func TestEvictableReady_UnparkEvictedDeltaWakesReadyHubAndClaimWork(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	tbl, _, _, _, lockIdx, _ := openEvictableReadyStack(t, 9401, true, func(o *TableOptions) {
		o.Clock = clk
		o.Observer = hub
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	p := makeTestPointerKey(1, 2, 3, 43, 1, 1, 1)
	gid := makeULIDGroupID(baseMS, 1)

	enqueueReadyJob(t, tbl, p, "unpark-wake-1", gid, baseMS-10, []byte("body"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Park the evicted pointer (creates a parked unhydrated delta and removes p from ReadyHub).
	require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
		Pointer:  p,
		WakeAtMS: baseMS + 10_000,
	}))
	hub.mu.Lock()
	require.NotContains(t, hub.ready, p)
	hub.mu.Unlock()

	// Park a ReadyHub waiter and unpark via WakeGroup.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- hub.WaitForReady(ctx, 0, 0, 5*time.Second)
	}()
	require.Eventually(t, func() bool { return hub.WaiterCount() == 1 }, time.Second, time.Millisecond)

	genBefore := tbl.ReadyGen()
	require.NoError(t, tbl.WakeGroup(ctx, queue.WakeGroupReq{
		GroupScope: p.Scope.L4,
		Pointer:    &p,
	}))
	require.Greater(t, tbl.ReadyGen(), genBefore, "unparking an unhydrated delta must bump ReadyGen")

	select {
	case wErr := <-waitDone:
		require.NoError(t, wErr, "unparking an unhydrated delta must wake parked ReadyHub waiters")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for unparked evicted delta ReadyHub wake")
	}

	// Re-park the evicted pointer, advance past WakeAtMS, and verify UnparkExpired
	// ALSO bumps ReadyGen and wakes a parked ReadyHub waiter!
	require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
		Pointer:  p,
		WakeAtMS: clk.NowMS() + 2_000,
	}))
	waitDone2 := make(chan error, 1)
	go func() {
		waitDone2 <- hub.WaitForReady(ctx, 0, 0, 5*time.Second)
	}()
	require.Eventually(t, func() bool { return hub.WaiterCount() == 1 }, time.Second, time.Millisecond)

	clk.Advance(3 * time.Second)
	genBefore2 := tbl.ReadyGen()
	nUnpark, err := tbl.UnparkExpired(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Equal(t, 1, nUnpark)
	require.Greater(t, tbl.ReadyGen(), genBefore2, "UnparkExpired on an unhydrated delta must bump ReadyGen")

	select {
	case wErr := <-waitDone2:
		require.NoError(t, wErr, "UnparkExpired on an unhydrated delta must wake parked ReadyHub waiters")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for UnparkExpired evicted delta ReadyHub wake")
	}

	// ClaimWork must discover and claim the unparked disk-only item cleanly.
	resp, err := RunClaimWork(ctx, ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		Margin: -1,
	}, queue.ClaimWorkReq{
		OwnerID:  [16]byte{3},
		MaxItems: 1,
		MaxWait:  0,
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, "unpark-wake-1", string(resp.Items[0].ItemID))
}

// TestEvictableReady_SyncReadyHubErrPreservesHubOnDraining verifies that
// SyncReadyHubErr surfaces ErrColdIndexDraining without calling hub.SyncReady
// or wiping existing ReadyHub entries.
func TestEvictableReady_SyncReadyHubErrPreservesHubOnDraining(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9501))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/sync-hub-err-idx",
		FS:            vfs.NewMem(),
		Cache:         coldPtrTestCache(t, 4<<20),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = rawIdx.Close() }()

	faultIdx := &failingWriteBatchColdIndex{ColdIndex: rawIdx}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              log,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        faultIdx,
		MaxHotDRAMBytes:  64 << 20,
		MaxKHot:          4,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	pEvicted := makeTestPointerKey(1, 2, 3, 45, 1, 1, 1)
	pExisting := makeTestPointerKey(1, 2, 3, 45, 1, 1, 2)

	enqueueReadyJob(t, tbl, pEvicted, "ev-1", gid, baseMS+10, []byte("v"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: pExisting,
		MinAtMS: baseMS + 5,
		Count:   1,
	})

	faultIdx.failScanReady.Store(-1)
	err = tbl.SyncReadyHubErr(hub)
	require.ErrorIs(t, err, ErrColdIndexDraining)
	hub.mu.Lock()
	require.Contains(t, hub.ready, pExisting, "failed SyncReadyHubErr must not wipe existing ReadyHub entries")
	hub.mu.Unlock()

	faultIdx.failScanReady.Store(0)
	require.NoError(t, tbl.SyncReadyHubErr(hub))
	hub.mu.Lock()
	require.Contains(t, hub.ready, pEvicted)
	require.NotContains(t, hub.ready, pExisting)
	hub.mu.Unlock()
}

// TestEvictableReady_ODirectBulkCancelWatermarkRefreshAndSharedBlock verifies
// both non-fault evicted ODirect BulkCancel paths:
//   - separate dedicated blocks drained via tryDrainPendingColdOps() (readWMFn == nil)
//     followed by MaintainCold Step 1 watermark-only refresh;
//   - shared ODirect block where DropBlocksInGroupTSRange drops 0 blocks, marking
//     the evicted pointer dirty so MaintainCold Step 1 trims the dead head and
//     advances ColdFloorMS/'s'/'r' to the surviving item's timestamp.
func TestEvictableReady_ODirectBulkCancelWatermarkRefreshAndSharedBlock(t *testing.T) {
	ctx := context.Background()

	openODirectStack := func(t *testing.T, seed uint64, promoteBytes int64) (*Table, *sim.SimClock, *coldqueue.ODirectFIFOWheelStore, ColdIndex) {
		t.Helper()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: promoteBytes,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cq.Close() })

		cache := pebble.NewCache(4 << 20)
		t.Cleanup(cache.Unref)
		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/odirect-bc-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rawIdx.Close() })

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:                 1,
			Log:                    log,
			Clock:                  clk,
			Cold:                   cq,
			ColdIndex:              rawIdx,
			MaxHotDRAMBytes:        64 << 20,
			MaxKHot:                4,
			MinKHot:                0,
			AllowZeroMinKHot:       true,
			DisableShallowColdFIFO: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		t.Cleanup(func() { _ = tbl.Close() })
		return tbl, clk, cq, rawIdx
	}

	t.Run("SeparateBlocksDrainedViaTryDrainPendingColdOps", func(t *testing.T) {
		tbl, clk, cq, rawIdx := openODirectStack(t, 9601, 4<<10)
		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 46, 1, 1, 1)
		ts1 := baseMS - 5000
		ts2 := baseMS + 5000
		gid1 := makeULIDGroupID(ts1, 1)
		gid2 := makeULIDGroupID(ts2, 2)

		tbl.coldPtrEvictionEnabled = false
		enqueueReadyJob(t, tbl, p, "sep-head", gid1, baseMS+100, make([]byte, 5<<10))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.NoError(t, cq.FlushUpTo(ctx, 1, tbl.Stats().CommittedLSN))
		enqueueReadyJob(t, tbl, p, "sep-tail", gid2, baseMS+500, make([]byte, 5<<10))
		tbl.coldPtrEvictionEnabled = true
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
		require.Equal(t, int64(2), tbl.evictedColdItemCount.Load())

		require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: p.Scope.L4,
			StartMS:    ts1 - 10,
			EndMS:      ts1 + 10,
		}))
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

		// Drain via tryDrainPendingColdOps (readWMFn == nil): drops sep-head's block
		// and marks pointer dirty for watermark refresh.
		tbl.tryDrainPendingColdOps()
		require.Equal(t, int64(1), tbl.evictedColdItemCount.Load())

		// MaintainCold Step 1 trims 0 items but refreshes ColdFloorMS/'s'/'r' to baseMS+500!
		_, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.NoError(t, err)

		maxValid, aborted := tbl.coldIdxReadState()
		meta, found, err := rawIdx.GetPointerMeta(p.Scope.L4, p.PointerHash(), maxValid, aborted)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(1), meta.ColdCount)
		require.Equal(t, baseMS+500, meta.ColdFloorMS)

		rRes, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 16, MaxPointersPerScope: 16, MaxTotalPointers: 16, MaxPhysicalKeys: math.MaxInt,
		}, maxValid, aborted)
		require.NoError(t, err)
		require.Len(t, rRes.Candidates, 1)
		require.Equal(t, baseMS+500, rRes.Candidates[0].MinAtMS)
		require.Equal(t, int64(1), rRes.Candidates[0].ColdCount)
	})

	t.Run("SharedBlockMarkedDirtyAndTrimmedByMaintainCold", func(t *testing.T) {
		tbl, clk, _, rawIdx := openODirectStack(t, 9602, 64<<10)
		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 47, 1, 1, 1)
		ts1 := baseMS - 5000
		ts2 := baseMS + 5000
		gid1 := makeULIDGroupID(ts1, 1)
		gid2 := makeULIDGroupID(ts2, 2)

		// Spill both small items in one batch into a single shared staging block, then evict.
		enqueueReadyJob(t, tbl, p, "shared-head", gid1, baseMS+100, []byte("small-1"))
		enqueueReadyJob(t, tbl, p, "shared-tail", gid2, baseMS+500, []byte("small-2"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())
		require.Equal(t, int64(2), tbl.evictedColdItemCount.Load())

		require.NoError(t, tbl.BulkCancel(ctx, queue.BulkCancelReq{
			GroupScope: p.Scope.L4,
			StartMS:    ts1 - 10,
			EndMS:      ts1 + 10,
		}))
		tbl.SetPersistedCommitLSN(tbl.Stats().CommittedLSN)

		// Drain pending cold ops: DropBlocksInGroupTSRange drops 0 blocks (shared block),
		// but coldOpDropScopeGroupTS marks p dirty so MaintainCold Step 1 trims shared-head!
		tbl.coldGateMu.Lock()
		tbl.drainPendingColdOpsUnderGateLocked()
		tbl.coldGateMu.Unlock()
		require.Equal(t, int64(2), tbl.evictedColdItemCount.Load())

		ms, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
		require.NoError(t, err)
		require.Equal(t, 1, ms.FIFOItemsTrimmed)
		require.Equal(t, int64(1), tbl.evictedColdItemCount.Load())
		require.Equal(t, int64(1), tbl.Stats().BacklogSize)

		maxValid, aborted := tbl.coldIdxReadState()
		rRes, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
			MaxScopes: 16, MaxPointersPerScope: 16, MaxTotalPointers: 16, MaxPhysicalKeys: math.MaxInt,
		}, maxValid, aborted)
		require.NoError(t, err)
		require.Len(t, rRes.Candidates, 1)
		require.Equal(t, baseMS+500, rRes.Candidates[0].MinAtMS)
		require.Equal(t, int64(1), rRes.Candidates[0].ColdCount)
	})
}

// TestEvictableReady_UnpersistedCancelPointerDoesNotTrimShallowQ verifies that
// trimDeadShallowFIFOUnderColdGateLocked / MaintainCold never retire shallow
// 'q' records for an unpersisted CancelPointer (ptrCancelLSN > safeLSN).
func TestEvictableReady_UnpersistedCancelPointerDoesNotTrimShallowQ(t *testing.T) {
	ctx := context.Background()
	tbl, clk, _, rawIdx, lockIdx, log := openEvictableReadyStack(t, 9701, true, func(o *TableOptions) {
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	p := makeTestPointerKey(1, 2, 3, 48, 1, 1, 1)
	gid := makeULIDGroupID(baseMS, 1)

	enqueueReadyJob(t, tbl, p, "unp-1", gid, baseMS+10, []byte("a"))
	r2 := enqueueReadyJob(t, tbl, p, "unp-2", gid, baseMS+20, []byte("b"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedShallowPtrCount.Load())

	// Commit CancelPointer WITHOUT advancing persistedCommitLSN past r2.LSN.
	log.AutoPersist = false
	require.NoError(t, tbl.CancelPointer(ctx, p))
	require.Greater(t, tbl.Stats().CommittedLSN, r2.LSN)
	require.Equal(t, r2.LSN, tbl.persistedCommitLSN.Load())

	// Mark dirty and invoke MaintainCold and direct trim at safeLSN = r2.LSN:
	// neither may retire 'q' records while CancelPointer is unpersisted!
	st := tbl.stripeOf(p)
	st.mu.Lock()
	st.markColdDirtyLocked(p.PointerHash())
	st.mu.Unlock()

	_, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0)
	require.NoError(t, err)

	tbl.coldGateMu.Lock()
	trimmed, _, _, empty, err := tbl.trimDeadShallowFIFOUnderColdGateLocked(p, p.PointerHash(), r2.LSN)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.Equal(t, int64(0), trimmed)
	require.False(t, empty)

	maxValid, aborted := tbl.coldIdxReadState()
	qItems, err := rawIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: p.PointerHash(),
		Lane:        coldqueue.LaneNormal,
		Limit:       16,
	}, maxValid, aborted)
	require.NoError(t, err)
	require.Len(t, qItems, 2, "unpersisted CancelPointer must not retire shallow 'q' records")
}

type hookScanReadyColdIndex struct {
	ColdIndex
	onScanReady func()
	calls       atomic.Int32
}

func (h *hookScanReadyColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValid uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	n := h.calls.Add(1)
	if n == 1 && h.onScanReady != nil {
		h.onScanReady()
	}
	return h.ColdIndex.ScanReadyCandidates(opts, maxValid, aborted)
}

// TestReadyPointers_PtrOwnerSeqMidScanOwnershipRetry verifies that
// ReadyPointersErr detects a mid-scan pointer ownership change via ptrOwnerSeq,
// retries, and returns the exact duplicate-free ready set.
func TestReadyPointers_PtrOwnerSeqMidScanOwnershipRetry(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(9801))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
	require.NoError(t, err)
	defer func() { _ = cq.Close() }()

	cache := pebble.NewCache(4 << 20)
	defer cache.Unref()
	rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/owner-seq-retry-idx",
		FS:            vfs.NewMem(),
		Cache:         cache,
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = rawIdx.Close() }()

	hookIdx := &hookScanReadyColdIndex{ColdIndex: rawIdx}
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              log,
		Clock:            clk,
		Cold:             cq,
		ColdIndex:        hookIdx,
		MaxHotDRAMBytes:  64 << 20,
		MaxKHot:          4,
		MinKHot:          0,
		AllowZeroMinKHot: true,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	pEvicted := makeTestPointerKey(1, 2, 3, 49, 1, 1, 1)
	pMidEvict := makeTestPointerKey(1, 2, 3, 49, 1, 1, 2)

	tbl.coldPtrEvictionEnabled = false
	enqueueReadyJob(t, tbl, pEvicted, "a-1", gid, baseMS+10, []byte("a"))
	enqueueReadyJob(t, tbl, pMidEvict, "b-1", gid, baseMS+20, []byte("b"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	tbl.coldPtrEvictionEnabled = true

	// Evict only pEvicted initially; pMidEvict remains DRAM-owned.
	tbl.coldGateMu.Lock()
	ok, err := tbl.tryEvictPointerUnderColdGateLocked(pEvicted)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.True(t, ok)

	// On the first ScanReadyCandidates call inside ReadyPointersErr, evict pMidEvict
	// concurrently so ptrOwnerSeq advances mid-scan and forces a retry!
	hookIdx.onScanReady = func() {
		tbl.coldGateMu.Lock()
		ev, evErr := tbl.tryEvictPointerUnderColdGateLocked(pMidEvict)
		tbl.coldGateMu.Unlock()
		require.NoError(t, evErr)
		require.True(t, ev)
	}

	ready, err := tbl.ReadyPointersErr()
	require.NoError(t, err)
	require.GreaterOrEqual(t, hookIdx.calls.Load(), int32(2), "ReadyPointersErr must retry when ptrOwnerSeq changes mid-scan")
	seen := make(map[queue.PointerKey]bool, len(ready))
	for _, ev := range ready {
		require.False(t, seen[ev.Pointer], "duplicate ready pointer %+v", ev.Pointer)
		seen[ev.Pointer] = true
	}
	require.Len(t, seen, 2)
	require.True(t, seen[pEvicted])
	require.True(t, seen[pMidEvict])
}

// TestEvictableReady_EvictedShallowSweepMultiBatchFoldDownAndReset verifies
// cursor-resumable >64-pointer evicted shallow sweeps, mid-sweep eviction
// fold-down preventing premature tombstone GC advance, subsequent full-sweep
// advance, and final reset to 0 once zero evicted shallow pointers remain.
func TestEvictableReady_EvictedShallowSweepMultiBatchFoldDownAndReset(t *testing.T) {
	ctx := context.Background()
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 9901, true, func(o *TableOptions) {
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)

	// Keep eviction disabled while spilling so pEarly stays resident with LSN 1
	// and sits strictly before pBatch[0..69] in (ScopeL4, PointerHash) order.
	tbl.coldPtrEvictionEnabled = false
	pEarly := makeTestPointerKey(1, 2, 3, 1, 1, 1, 1)
	rEarly := enqueueReadyJob(t, tbl, pEarly, "early-1", gid, baseMS+10, []byte("e"))
	require.NoError(t, tbl.spillForArenaHeadroom())

	const batchCount = 70
	pBatch := make([]queue.PointerKey, batchCount)
	for i := range batchCount {
		pBatch[i] = makeTestPointerKey(1, 2, 3, 2, 1, 1, uint64(i+1))
		enqueueReadyJob(t, tbl, pBatch[i], fmt.Sprintf("sw-%d", i), gid, baseMS+20+int64(i), []byte("x"))
	}
	require.NoError(t, tbl.spillForArenaHeadroom())

	tbl.coldPtrEvictionEnabled = true
	tbl.coldGateMu.Lock()
	for _, p := range pBatch {
		ok, err := tbl.tryEvictPointerUnderColdGateLocked(p)
		require.NoError(t, err)
		require.True(t, ok)
	}
	tbl.coldGateMu.Unlock()
	require.Equal(t, int64(batchCount), tbl.evictedShallowPtrCount.Load())
	require.Greater(t, tbl.evictedShallowTombSafeLSNAtomic.Load(), rEarly.LSN)

	walRetained := tbl.Stats().CommittedLSN + 100

	// Pass 1: sweeps first 64 of 70 evicted shallow pointers (sweep stays active mid-cursor).
	_, err := tbl.MaintainCold(ctx, clk.NowMS(), walRetained, 0)
	require.NoError(t, err)
	tbl.coldGateMu.Lock()
	require.True(t, tbl.evictedShallowSweepActive, "70 pointers must require >1 64-pointer batch")
	require.False(t, tbl.evictedShallowSweepReadyToFlush)
	tbl.coldGateMu.Unlock()

	// Mid-sweep: evict pEarly (ScopeL4=1 < cursor ScopeL4=2) with lower shallowTombSafeLSN!
	// foldEvictedShallowTombSafeLSNLocked must fold rEarly.LSN into evictedShallowSweepMinSafeLSN.
	tbl.coldGateMu.Lock()
	okEarly, err := tbl.tryEvictPointerUnderColdGateLocked(pEarly)
	tbl.coldGateMu.Unlock()
	require.NoError(t, err)
	require.True(t, okEarly)
	require.Equal(t, rEarly.LSN, tbl.evictedShallowTombSafeLSNAtomic.Load())

	// Pass 2: finishes remaining 6 pointers of sweep 1 and flushes, but because pEarly was
	// folded in at rEarly.LSN behind the cursor, evictedShallowTombSafeLSN MUST stay <= rEarly.LSN!
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), walRetained, 0)
	require.NoError(t, err)
	require.Equal(t, rEarly.LSN, tbl.evictedShallowTombSafeLSNAtomic.Load(), "mid-sweep fold-down must prevent premature advance past pEarly")

	// Passes 3 & 4: fresh 2-batch sweep covers ALL 71 pointers (including pEarly) and advances bound!
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), walRetained, 0)
	require.NoError(t, err)
	_, err = tbl.MaintainCold(ctx, clk.NowMS(), walRetained, 0)
	require.NoError(t, err)
	require.Greater(t, tbl.evictedShallowTombSafeLSNAtomic.Load(), rEarly.LSN)

	// Hydrate all 71 pointers so evictedShallowPtrCount == 0, then MaintainCold resets floor to 0.
	tbl.coldGateMu.Lock()
	_, err = tbl.hydratePointerUnderColdGateLocked(pEarly)
	require.NoError(t, err)
	for _, p := range pBatch {
		_, err = tbl.hydratePointerUnderColdGateLocked(p)
		require.NoError(t, err)
	}
	tbl.coldGateMu.Unlock()
	require.Equal(t, int64(0), tbl.evictedShallowPtrCount.Load())

	_, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	// Keep all pointers hydrated (disable eviction so checkpoint didn't re-evict anything).
	tbl.coldPtrEvictionEnabled = false
	tbl.coldGateMu.Lock()
	_, _ = tbl.hydratePointerUnderColdGateLocked(pEarly)
	for _, p := range pBatch {
		_, _ = tbl.hydratePointerUnderColdGateLocked(p)
	}
	tbl.coldGateMu.Unlock()
	_, wrote, err = tbl.SpillAndCheckpoint(ctx, tbl.Stats().CommittedLSN)
	require.NoError(t, err)
	require.True(t, wrote)
	require.Equal(t, int64(0), tbl.evictedShallowPtrCount.Load())

	_, err = tbl.MaintainCold(ctx, clk.NowMS(), walRetained, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(0), tbl.evictedShallowTombSafeLSNAtomic.Load(), "evictedShallowTombSafeLSN must reset to 0 when zero evicted shallow pointers remain")
}

// TestEvictableReady_ClaimWorkRediscoversDiskOnlyAfterUnpauseAndFutureWake
// verifies that ClaimWork discovers disk-only evicted ready pointers after a
// pause-evict-unpause cycle AND carries future evicted wake timestamps into
// parking so future disk-only pointers wake and claim when due.
func TestEvictableReady_ClaimWorkRediscoversDiskOnlyAfterUnpauseAndFutureWake(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHub(clk, 0, 0)
	defer hub.Close()

	tbl, _, _, _, lockIdx, _ := openEvictableReadyStack(t, 10001, true, func(o *TableOptions) {
		o.Clock = clk
		o.Observer = hub
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		Margin: -1,
	}

	t.Run("RediscoversAfterPauseAndUnpause", func(t *testing.T) {
		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 51, 1, 1, 1)
		gid := makeULIDGroupID(baseMS, 1)

		enqueueReadyJob(t, tbl, p, "unpause-claim-1", gid, baseMS-10, []byte("disk"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

		// Pause scope while evicted, then run ClaimWork which drops p from ReadyHub!
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: p.Scope.L4,
			Version: 1,
		}))
		pausedResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			OwnerID:  [16]byte{1},
			MaxItems: 1,
			MaxWait:  0,
		})
		require.NoError(t, err)
		require.Empty(t, pausedResp.Items)
		hub.mu.Lock()
		require.NotContains(t, hub.ready, p)
		hub.mu.Unlock()

		// Unpause scope and immediately call ClaimWork (no SyncReadyHub):
		// must probe 'r'/'s', seed p into ReadyHub, hydrate, and claim the item!
		require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: p.Scope.L4,
			Version: 2,
		}))
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			OwnerID:  [16]byte{1},
			MaxItems: 1,
			MaxWait:  0,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, "unpause-claim-1", string(resp.Items[0].ItemID))
	})

	t.Run("FutureEvictedCarriesNextWakeAtMS", func(t *testing.T) {
		baseMS := clk.NowMS()
		p := makeTestPointerKey(1, 2, 3, 52, 1, 1, 1)
		gid := makeULIDGroupID(baseMS, 2)

		enqueueReadyJob(t, tbl, p, "future-disk-1", gid, baseMS+500, []byte("later"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

		// Wipe ReadyHub so p exists ONLY in ColdIndex ('r'/'s') in the future (+500ms).
		hub.SyncReady(nil)

		done := make(chan queue.ClaimWorkResp, 1)
		errCh := make(chan error, 1)
		go func() {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				OwnerID:  [16]byte{2},
				MaxItems: 1,
				MaxWait:  5 * time.Second,
			})
			if cErr != nil {
				errCh <- cErr
				return
			}
			done <- r
		}()
		require.Eventually(t, func() bool { return hub.WaiterCount() == 1 }, time.Second, time.Millisecond)

		// Advance clock past +500ms: parked ClaimWork timer fires from coldNextWakeMS,
		// re-probes 'r'/'s', seeds p, and claims the item!
		clk.Advance(600 * time.Millisecond)
		select {
		case cErr := <-errCh:
			t.Fatalf("ClaimWork failed: %v", cErr)
		case resp := <-done:
			require.Len(t, resp.Items, 1)
			require.Equal(t, "future-disk-1", string(resp.Items[0].ItemID))
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for future evicted ClaimWork wake")
		}
	})
}

// TestReadyPointers_LargeSingleScopeExceeds256OnMemAndPebble verifies that
// ReadyPointersErr and SyncReadyHubErr enumerate all 300 evicted ready pointers
// within a single L4 scope without truncating at 256 on both MemColdIndex and
// PebbleColdIndex.
func TestReadyPointers_LargeSingleScopeExceeds256OnMemAndPebble(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "MemColdIndex"
		if usePebble {
			name = "PebbleColdIndex"
		}
		t.Run(name, func(t *testing.T) {
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 10101, usePebble, func(o *TableOptions) {
				o.MaxHotDRAMBytes = 64 << 20
				o.MaxKHot = 4
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			lockIdx.armed.Store(true)

			const numPtrs = 300
			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			expected := make(map[queue.PointerKey]bool, numPtrs)

			for i := range numPtrs {
				ptr := makeTestPointerKey(1, 2, 3, 777, 1, 1, uint64(i+1))
				expected[ptr] = true
				enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("large-scope-%d", i), gid, baseMS+int64(i), []byte("p"))
			}
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(numPtrs), tbl.evictedReadyPtrCount.Load())

			ready, err := tbl.ReadyPointersErr()
			require.NoError(t, err)
			require.Len(t, ready, numPtrs)
			got := make(map[queue.PointerKey]bool, len(ready))
			for _, ev := range ready {
				require.False(t, got[ev.Pointer], "duplicate pointer %+v", ev.Pointer)
				got[ev.Pointer] = true
			}
			require.Equal(t, expected, got)

			hub := NewReadyHub(clk, 0, 0)
			defer hub.Close()
			require.NoError(t, tbl.SyncReadyHubErr(hub))
			hub.mu.Lock()
			require.Len(t, hub.ready, numPtrs)
			for ptr := range expected {
				require.Contains(t, hub.ready, ptr)
			}
			hub.mu.Unlock()
		})
	}
}

// TestZeroMinKHot_ArenaPressurePreservesSequentialClaimOrder verifies that when
// Arena is full with a newer hot item (AtMS=200) and an older item (AtMS=100)
// sits in cold, ClaimBatch(Sequential: true) returns ErrArenaFull rather than
// leasing the newer item out of order, and claims 100 before 200 once Arena
// space becomes available.
func TestZeroMinKHot_ArenaPressurePreservesSequentialClaimOrder(t *testing.T) {
	ctx := context.Background()
	// Arena contains exactly 2 Class-0 chunks.
	tbl, clk, _, _, lockIdx, lLog := openEvictableReadyStack(t, 10201, true, func(o *TableOptions) {
		o.ArenaMaxBytes = 2 * int64(arenaClassSizes[0])
		o.MaxHotDRAMBytes = 64 << 20
		o.MaxKHot = 4
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	pBlocker := makeTestPointerKey(1, 2, 3, 53, 1, 1, 1)
	pSeq := makeTestPointerKey(1, 2, 3, 53, 1, 1, 2)

	// Occupy chunk 1 with an active in-progress lease on pBlocker (non-spillable).
	enqueueReadyJob(t, tbl, pBlocker, "blocker-1", gid, baseMS-10, []byte("blk"))
	blkClaim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  pBlocker,
		MaxItems: 1,
		OwnerID:  [16]byte{1},
	})
	require.NoError(t, err)
	require.Len(t, blkClaim.Items, 1)

	// Enqueue older item (AtMS=baseMS+100) on pSeq and spill it to cold (frees chunk 2).
	tbl.coldPtrEvictionEnabled = false
	enqueueReadyJob(t, tbl, pSeq, "seq-older-100", gid, baseMS+100, []byte("older"))
	require.NoError(t, tbl.spillForArenaHeadroom())

	// Enqueue newer item (AtMS=baseMS+200) on pSeq WITHOUT persisting its
	// commit LSN yet so it occupies chunk 2 and cannot be self-spilled.
	lLog.mu.Lock()
	lLog.AutoPersist = false
	lLog.mu.Unlock()
	newerResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: pSeq,
		GroupID: gid,
		ItemID:  []byte("seq-newer-200"),
		AtMS:    baseMS + 200,
		Payload: []byte("newer"),
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), tbl.arena.AvailableBytes())

	// While seq-newer-200 is unpersisted (unspillable) and Arena is 100% full,
	// sequential ClaimBatch MUST refuse with ErrArenaFull instead of leasing
	// newer-200 ahead of older-100.
	_, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     pSeq,
		MaxItems:    1,
		Sequential:  true,
		LookaheadMS: 1000,
		OwnerID:     [16]byte{2},
	})
	require.ErrorIs(t, err, queue.ErrArenaFull, "sequential ClaimBatch must not lease unspillable newer hot item ahead of older cold item under Arena pressure")

	// Once seq-newer-200 is persisted, self-tail spill frees chunk 2 (even while
	// pBlocker still contains chunk 1) so sequential ClaimBatch claims 100 then 200.
	lLog.mu.Lock()
	lLog.AutoPersist = true
	lLog.mu.Unlock()
	tbl.SetPersistedCommitLSN(newerResp.LSN)
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     pSeq,
		MaxItems:    1,
		Sequential:  true,
		LookaheadMS: 1000,
		OwnerID:     [16]byte{2},
	})
	require.NoError(t, err)
	require.Len(t, c1.Items, 1)
	require.Equal(t, "seq-older-100", string(c1.Items[0].ItemID))

	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c1.Items[0].ItemIDHash,
		LeaseToken: c1.Items[0].LeaseToken,
	}))
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     pSeq,
		MaxItems:    1,
		Sequential:  true,
		LookaheadMS: 1000,
		OwnerID:     [16]byte{2},
	})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)
	require.Equal(t, "seq-newer-200", string(c2.Items[0].ItemID))

	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: blkClaim.Items[0].ItemIDHash,
		LeaseToken: blkClaim.Items[0].LeaseToken,
	}))
	require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: c2.Items[0].ItemIDHash,
		LeaseToken: c2.Items[0].LeaseToken,
	}))
}

// TestEvictableReady_ScanReadyCandidatesMidScopeContinuationFilters verifies on
// both MemColdIndex and PebbleColdIndex that:
//   - mid-scope resume re-checks SkipScope so a scope paused between page 1 and
//     page 2 yields zero pointers from the paused scope and advances to the next;
//   - ColdReadyScanStagePtrHash and ColdReadyScanStageReadyPtr resume re-check
//     CutoffMS so tightening CutoffMS never returns a candidate beyond cutoff
//     and reports HasNextWakeAtMS/NextWakeAtMS accurately.
func TestEvictableReady_ScanReadyCandidatesMidScopeContinuationFilters(t *testing.T) {
	openIndices := func(t *testing.T) ([]ColdIndex, []string) {
		t.Helper()
		mIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = mIdx.Close() })
		cache := pebble.NewCache(4 << 20)
		t.Cleanup(cache.Unref)
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/midscope-filter-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pIdx.Close() })
		return []ColdIndex{mIdx, pIdx}, []string{"MemColdIndex", "PebbleColdIndex"}
	}

	t.Run("MidScopePauseSkipsRestOfScopeAndAdvances", func(t *testing.T) {
		idxs, names := openIndices(t)
		pA1 := makeTestPointerKey(1, 2, 3, 100, 1, 1, 1)
		pA2 := makeTestPointerKey(1, 2, 3, 100, 1, 1, 2)
		pB1 := makeTestPointerKey(1, 2, 3, 200, 1, 1, 1)

		batch := ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: pA1, ColdCount: 1, ColdFloorMS: 1000},
				{Pointer: pA2, ColdCount: 1, ColdFloorMS: 1010},
				{Pointer: pB1, ColdCount: 1, ColdFloorMS: 1020},
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: pA1.Scope.L4, MinAtMS: 1000, PointerHash: pA1.PointerHash(), ColdCount: 1},
				{ScopeL4: pA2.Scope.L4, MinAtMS: 1010, PointerHash: pA2.PointerHash(), ColdCount: 1},
				{ScopeL4: pB1.Scope.L4, MinAtMS: 1020, PointerHash: pB1.PointerHash(), ColdCount: 1},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: pA1.Scope, MinAtMS: 1000},
				{Scope: pB1.Scope, MinAtMS: 1020},
			},
		}

		var basePage2 ColdReadyScanResult
		for i, idx := range idxs {
			require.NoError(t, idx.WriteSpillBatch(1, batch))

			// Page 1: cap at 1 candidate -> returns pA1 with mid-scope cursor in scope A.
			page1, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           10,
				MaxPointersPerScope: 10,
				MaxTotalPointers:    1,
				MaxPhysicalKeys:     256,
			}, 1, nil)
			require.NoError(t, err)
			require.Len(t, page1.Candidates, 1)
			require.Equal(t, pA1, page1.Candidates[0].Pointer)
			require.True(t, page1.HasNextCursor)
			require.True(t, page1.HasNextPtrCursor)

			// Pause scope A between page 1 and page 2!
			page2, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCursor:           true,
				AfterMinAtMS:        page1.NextAfterMinAtMS,
				AfterScopeL4:        page1.NextAfterScopeL4,
				HasPtrCursor:        page1.HasNextPtrCursor,
				AfterPtrMinAtMS:     page1.NextAfterPtrMinAtMS,
				AfterPointerHash:    page1.NextAfterPointerHash,
				ResumeStage:         page1.NextResumeStage,
				BeforeEpoch:         page1.NextBeforeEpoch,
				ResumeColdCount:     page1.NextResumeColdCount,
				ResumeSpillEpoch:    page1.NextResumeSpillEpoch,
				MaxScopes:           10,
				MaxPointersPerScope: 10,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     256,
				SkipScope: func(sc queue.ScopePath) bool {
					return sc.L4 == pA1.Scope.L4
				},
			}, 1, nil)
			require.NoError(t, err, names[i])
			require.True(t, page2.Exhausted, names[i])
			require.Len(t, page2.Candidates, 1, "%s must skip paused scope A remainder and return only pB1", names[i])
			require.Equal(t, pB1, page2.Candidates[0].Pointer, names[i])

			if i == 0 {
				basePage2 = page2
			} else {
				require.Equal(t, basePage2, page2, "%s diverged from MemColdIndex on mid-scope SkipScope", names[i])
			}
		}
	})

	t.Run("PtrHashAndReadyPtrResumeReChecksTighterCutoffMS", func(t *testing.T) {
		idxs, names := openIndices(t)
		pA1 := makeTestPointerKey(1, 2, 3, 300, 1, 1, 1)
		pB1 := makeTestPointerKey(1, 2, 3, 400, 1, 1, 1)

		// Write live data at epoch 1 and an aborted 'h' version at epoch 2 so a tight
		// MaxPhysicalKeys budget stops at ColdReadyScanStagePtrHash on pA1!
		ep1 := ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: pA1, ColdCount: 1, ColdFloorMS: 2000},
				{Pointer: pB1, ColdCount: 1, ColdFloorMS: 3000},
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: pA1.Scope.L4, MinAtMS: 2000, PointerHash: pA1.PointerHash(), ColdCount: 1},
				{ScopeL4: pB1.Scope.L4, MinAtMS: 3000, PointerHash: pB1.PointerHash(), ColdCount: 1},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: pA1.Scope, MinAtMS: 2000},
				{Scope: pB1.Scope, MinAtMS: 3000},
			},
		}
		ep2Aborted := ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: pA1, ColdCount: 2, ColdFloorMS: 2000},
			},
		}
		aborted := []EpochRange{{From: 2, To: 2}}

		var basePtrHashRes, baseReadyPtrRes ColdReadyScanResult
		for i, idx := range idxs {
			require.NoError(t, idx.WriteSpillBatch(1, ep1))
			require.NoError(t, idx.WriteSpillBatch(2, ep2Aborted))

			// Page 1 with MaxPhysicalKeys=3: consumes 1 ('r') + 1 ('s') + 1 (aborted 'h' at ep2),
			// hitting budget at ColdReadyScanStagePtrHash for pA1 (MinAtMS=2000).
			page1, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            2500,
				MaxScopes:           10,
				MaxPointersPerScope: 10,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     3,
			}, 2, aborted)
			require.NoError(t, err, names[i])
			require.Empty(t, page1.Candidates, names[i])
			require.True(t, page1.HasNextCursor, names[i])
			require.True(t, page1.HasNextPtrCursor, names[i])
			require.Equal(t, ColdReadyScanStagePtrHash, page1.NextResumeStage, names[i])

			// Resume with TIGHTENED CutoffMS=1500 (< pA1's 2000): must NOT return pA1,
			// and must preserve NextWakeAtMS=2000 (not overwritten by pB1's 3000)!
			resPtrHash, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            1500,
				HasCursor:           true,
				AfterMinAtMS:        page1.NextAfterMinAtMS,
				AfterScopeL4:        page1.NextAfterScopeL4,
				HasPtrCursor:        true,
				AfterPtrMinAtMS:     page1.NextAfterPtrMinAtMS,
				AfterPointerHash:    page1.NextAfterPointerHash,
				ResumeStage:         ColdReadyScanStagePtrHash,
				BeforeEpoch:         page1.NextBeforeEpoch,
				ResumeColdCount:     page1.NextResumeColdCount,
				ResumeSpillEpoch:    page1.NextResumeSpillEpoch,
				MaxScopes:           10,
				MaxPointersPerScope: 10,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     256,
			}, 2, aborted)
			require.NoError(t, err, names[i])
			require.Empty(t, resPtrHash.Candidates, "%s must not return PtrHash candidate past tightened CutoffMS", names[i])
			require.True(t, resPtrHash.Exhausted, names[i])
			require.True(t, resPtrHash.HasNextWakeAtMS, names[i])
			require.Equal(t, int64(2000), resPtrHash.NextWakeAtMS, names[i])

			// Also test ColdReadyScanStageReadyPtr resume with tightened CutoffMS=1500.
			resReadyPtr, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            1500,
				HasCursor:           true,
				AfterMinAtMS:        2000,
				AfterScopeL4:        pA1.Scope.L4,
				HasPtrCursor:        true,
				AfterPtrMinAtMS:     2000,
				AfterPointerHash:    pA1.PointerHash(),
				ResumeStage:         ColdReadyScanStageReadyPtr,
				BeforeEpoch:         math.MaxUint64,
				MaxScopes:           10,
				MaxPointersPerScope: 10,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     256,
			}, 2, aborted)
			require.NoError(t, err, names[i])
			require.Empty(t, resReadyPtr.Candidates, names[i])
			require.True(t, resReadyPtr.Exhausted, names[i])
			require.True(t, resReadyPtr.HasNextWakeAtMS, names[i])
			require.Equal(t, int64(2000), resReadyPtr.NextWakeAtMS, names[i])

			if i == 0 {
				basePtrHashRes = resPtrHash
				baseReadyPtrRes = resReadyPtr
			} else {
				require.Equal(t, basePtrHashRes, resPtrHash, "%s diverged on PtrHash cutoff resume", names[i])
				require.Equal(t, baseReadyPtrRes, resReadyPtr, "%s diverged on ReadyPtr cutoff resume", names[i])
			}
		}
	})
}

// TestEvictableReady_LargeScopeSuppressedPrefixAndPauseUnpause verifies across
// MemColdIndex/PebbleColdIndex and ShallowFIFO/ODirect that >16 parked evicted
// pointers ahead of an unparked due pointer in the same L4 scope never hide
// pointer #21 during SeedEvictedReadyIntoHub or ClaimWork after Pause/Unpause.
func TestEvictableReady_LargeScopeSuppressedPrefixAndPauseUnpause(t *testing.T) {
	ctx := context.Background()
	for _, usePebble := range []bool{false, true} {
		for _, forceODirect := range []bool{false, true} {
			idxName := "MemColdIndex"
			if usePebble {
				idxName = "PebbleColdIndex"
			}
			tierName := "ShallowFIFO"
			if forceODirect {
				tierName = "ODirect"
			}
			t.Run(idxName+"/"+tierName, func(t *testing.T) {
				var hub *ReadyHub
				tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7101, usePebble, func(o *TableOptions) {
					hub = NewReadyHub(o.Clock, 0, 0)
					t.Cleanup(hub.Close)
					o.Observer = hub
					o.MaxKHot = 2
					o.MinKHot = 0
					o.AllowZeroMinKHot = true
					if forceODirect {
						o.ShallowColdMaxBytes = 1
					}
				})
				lockIdx.armed.Store(true)

				baseMS := clk.NowMS()
				gid := makeULIDGroupID(baseMS, 1)
				payload := bytes.Repeat([]byte("a"), 64)

				// Enqueue 20 earlier pointers + 1 later pointer (#21) in the SAME L4 scope.
				const parkedCount = 20
				ptrs := make([]queue.PointerKey, parkedCount+1)
				for i := range ptrs {
					ptrs[i] = makeTestPointerKey(1, 2, 3, 77, 1, 1, uint64(i+1))
					enqueueReadyJob(t, tbl, ptrs[i], fmt.Sprintf("item-%02d", i), gid, baseMS-1000+int64(i)*10, payload)
				}
				require.NoError(t, tbl.spillForArenaHeadroom())
				require.Equal(t, int64(parkedCount+1), tbl.evictedReadyPtrCount.Load())

				// Park the first 20 pointers (creating parked unhydrated deltas in DRAM
				// while 's'/'r' retain their earlier timestamps ahead of pointer #21).
				for i := 0; i < parkedCount; i++ {
					require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
						Pointer: ptrs[i],
						TTLMS:   60_000,
					}))
				}

				// PauseScope -> ClaimWork drains ReadyHub -> UnpauseScope -> ClaimWork.
				scopeL4 := ptrs[0].Scope.L4
				require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
					Level:   queue.ScopeLevelL4,
					ScopeID: scopeL4,
				}))

				deps := ClaimWorkDeps{
					Hub:   hub,
					Clock: clk,
					WithTable: func(fn func(*Table) error) error {
						return fn(tbl)
					},
				}
				// Drain ReadyHub while paused.
				emptyResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{1},
				})
				require.NoError(t, err)
				require.Empty(t, emptyResp.Items)

				// Unpause scope: pointer #21 sits behind 20 parked pointers in the same L4 scope!
				require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
					Level:   queue.ScopeLevelL4,
					ScopeID: scopeL4,
				}))

				claimed, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{2},
				})
				require.NoError(t, err)
				require.Len(t, claimed.Items, 1, "ClaimWork must skip >16 parked pointers in the same scope and claim pointer #21")
				require.Equal(t, ptrs[parkedCount], claimed.Pointer)
				require.Equal(t, fmt.Sprintf("item-%02d", parkedCount), string(claimed.Items[0].ItemID))
			})
		}
	}
}

// TestEvictableReady_SelfHeldArenaDeadlockRecoveryAndEqualAtMS verifies:
//   - single-pointer self-held Arena full (hw=[200,300], cold=[100], 0 leases)
//     breaks deadlock via self-tail spill for both Sequential=true and false;
//   - 20 equal-AtMS items on a sequential pointer with K_hot=4 drain cleanly
//     in exact ItemIDHash order without deadlocking;
//   - equal-AtMS smaller ItemIDHash in cold is protected under tight Arena.
func TestEvictableReady_SelfHeldArenaDeadlockRecoveryAndEqualAtMS(t *testing.T) {
	ctx := context.Background()

	t.Run("SinglePointerSelfHeldArena", func(t *testing.T) {
		for _, sequential := range []bool{true, false} {
			for _, forceODirect := range []bool{false, true} {
				name := fmt.Sprintf("seq=%v/odirect=%v", sequential, forceODirect)
				t.Run(name, func(t *testing.T) {
					tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7201, true, func(o *TableOptions) {
						o.ArenaMaxBytes = 8 << 10 // exactly 2 Class-0 chunks
						o.MaxHotDRAMBytes = 64 << 20
						o.MaxKHot = 2
						o.MinKHot = 0
						o.AllowZeroMinKHot = true
						if forceODirect {
							o.ShallowColdMaxBytes = 1
						}
					})
					lockIdx.armed.Store(true)
					tbl.coldPtrEvictionEnabled = false

					baseMS := clk.NowMS()
					gid := makeULIDGroupID(baseMS, 1)
					ptr := makeTestPointerKey(1, 2, 3, 78, 1, 1, 1)
					bigPayload := bytes.Repeat([]byte("p"), 2500) // ~1 Class-0 chunk per item

					// Enqueue 100 and spill to cold -> cold=[100], Arena free = 8 KiB.
					enqueueReadyJob(t, tbl, ptr, "item-100", gid, baseMS+100, bigPayload)
					require.NoError(t, tbl.spillForArenaHeadroom())

					// Enqueue 200 and 300 into hw -> fills 100% of Arena (0 active leases).
					enqueueReadyJob(t, tbl, ptr, "item-200", gid, baseMS+200, bigPayload)
					enqueueReadyJob(t, tbl, ptr, "item-300", gid, baseMS+300, bigPayload)
					require.Equal(t, int64(0), tbl.arena.AvailableBytes())

					var got []string
					for i := 0; i < 3; i++ {
						cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
							Pointer:     ptr,
							MaxItems:    1,
							Sequential:  sequential,
							LookaheadMS: 1000,
							OwnerID:     [16]byte{3},
						})
						require.NoError(t, err, "step %d must recover via self-tail spill", i)
						require.Len(t, cl.Items, 1)
						got = append(got, string(cl.Items[0].ItemID))
						require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
							ItemIDHash: cl.Items[0].ItemIDHash,
							LeaseToken: cl.Items[0].LeaseToken,
						}))
					}
					require.Equal(t, []string{"item-100", "item-200", "item-300"}, got)
				})
			}
		}
	})

	t.Run("SequentialTwentyEqualAtMSDrainsInHashOrder", func(t *testing.T) {
		tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7202, true, func(o *TableOptions) {
			o.ArenaMaxBytes = 32 << 10
			o.MaxHotDRAMBytes = 64 << 20
			o.MaxKHot = 4
			o.MinKHot = 4
		})
		lockIdx.armed.Store(true)

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 2)
		ptr := makeTestPointerKey(1, 2, 3, 79, 1, 1, 1)
		payload := bytes.Repeat([]byte("q"), 1024)

		type itemRec struct {
			id   string
			hash queue.ItemKey
		}
		var want []itemRec
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("eq-item-%02d", i)
			resp := enqueueReadyJob(t, tbl, ptr, id, gid, baseMS+100, payload)
			want = append(want, itemRec{id: id, hash: resp.ItemIDHash})
			if (i+1)%4 == 0 {
				require.NoError(t, tbl.spillForArenaHeadroom())
			}
		}
		require.NoError(t, tbl.spillForArenaHeadroom())

		sort.Slice(want, func(i, j int) bool {
			return want[i].hash.Less(want[j].hash)
		})

		var got []queue.ItemKey
		for i := 0; i < 20; i++ {
			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    1,
				Sequential:  true,
				LookaheadMS: 1000,
				OwnerID:     [16]byte{4},
			})
			require.NoError(t, err, "equal-AtMS sequential claim %d must not deadlock", i)
			require.Len(t, cl.Items, 1)
			got = append(got, cl.Items[0].ItemIDHash)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
			}))
		}
		for i := range want {
			require.Equal(t, want[i].hash, got[i], "item %d order mismatch", i)
		}
	})

	t.Run("SequentialEqualAtMSSmallerColdHashProtected", func(t *testing.T) {
		tbl, clk, _, _, lockIdx, lLog := openEvictableReadyStack(t, 7203, true, func(o *TableOptions) {
			o.ArenaMaxBytes = 4 << 10 // exactly 1 Class-0 chunk
			o.MaxHotDRAMBytes = 64 << 20
			o.MaxKHot = 1
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)
		tbl.coldPtrEvictionEnabled = false

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 3)
		ptr := makeTestPointerKey(1, 2, 3, 80, 1, 1, 1)
		payload := bytes.Repeat([]byte("r"), 2500)

		// Find two item IDs with deterministic ItemIDHash ordering (smallID < largeID).
		idA, idB := "hash-cand-a", "hash-cand-b"
		hA, hB := queue.HashItemID([]byte(idA)), queue.HashItemID([]byte(idB))
		smallID, largeID := idA, idB
		if hB.Less(hA) {
			smallID, largeID = idB, idA
		}

		// Put smaller hash into cold at AtMS=baseMS+100.
		enqueueReadyJob(t, tbl, ptr, smallID, gid, baseMS+100, payload)
		require.NoError(t, tbl.spillForArenaHeadroom())

		// Enqueue larger hash at the SAME AtMS=baseMS+100 WITHOUT persisting so it cannot self-spill.
		lLog.mu.Lock()
		lLog.AutoPersist = false
		lLog.mu.Unlock()
		largeResp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(largeID),
			AtMS:    baseMS + 100,
			Payload: payload,
		})
		require.NoError(t, err)
		require.Equal(t, int64(0), tbl.arena.AvailableBytes())

		// Must refuse with ErrArenaFull instead of leasing largeID ahead of smallID!
		_, err = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Sequential:  true,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{5},
		})
		require.ErrorIs(t, err, queue.ErrArenaFull)

		// Persist largeID -> self-tail spill spills largeID and claims smallID then largeID!
		lLog.mu.Lock()
		lLog.AutoPersist = true
		lLog.mu.Unlock()
		tbl.SetPersistedCommitLSN(largeResp.LSN)
		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Sequential:  true,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{5},
		})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)
		require.Equal(t, smallID, string(c1.Items[0].ItemID))
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: c1.Items[0].ItemIDHash,
			LeaseToken: c1.Items[0].LeaseToken,
		}))

		c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Sequential:  true,
			LookaheadMS: 1000,
			OwnerID:     [16]byte{5},
		})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1)
		require.Equal(t, largeID, string(c2.Items[0].ItemID))
	})
}

// TestEvictableReady_UnparkAndUnpauseDeltaProbesEarlierColdWhileOtherDue
// verifies that unparking or unpausing an evicted pointer with a later hot
// delta (5000) immediately probes ColdIndex and claims its earlier cold item
// (100) even while another pointer Q @ 150 is already due in ReadyHub.
func TestEvictableReady_UnparkAndUnpauseDeltaProbesEarlierColdWhileOtherDue(t *testing.T) {
	ctx := context.Background()
	for _, usePebble := range []bool{false, true} {
		for _, mode := range []string{"ParkUnpark", "PauseUnpause"} {
			idxName := "MemColdIndex"
			if usePebble {
				idxName = "PebbleColdIndex"
			}
			t.Run(idxName+"/"+mode, func(t *testing.T) {
				var hub *ReadyHub
				tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7301, usePebble, func(o *TableOptions) {
					hub = NewReadyHub(o.Clock, 0, 0)
					t.Cleanup(hub.Close)
					o.Observer = hub
					o.MaxKHot = 2
					o.MinKHot = 0
					o.AllowZeroMinKHot = true
				})
				lockIdx.armed.Store(true)

				baseMS := clk.NowMS()
				gid := makeULIDGroupID(baseMS, 1)
				ptrP := makeTestPointerKey(1, 2, 3, 81, 1, 1, 1)
				ptrQ := makeTestPointerKey(1, 2, 3, 82, 1, 1, 1)

				// Evict ptrP with an early due item @ baseMS+100.
				enqueueReadyJob(t, tbl, ptrP, "p-cold-100", gid, baseMS+100, []byte("cold"))
				require.NoError(t, tbl.spillForArenaHeadroom())
				require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

				deps := ClaimWorkDeps{
					Hub:   hub,
					Clock: clk,
					WithTable: func(fn func(*Table) error) error {
						return fn(tbl)
					},
				}

				if mode == "ParkUnpark" {
					require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
						Pointer: ptrP,
						TTLMS:   60_000,
					}))
					// Add later hot item @ baseMS+5000 on parked delta ptrP.
					enqueueReadyJob(t, tbl, ptrP, "p-hot-5000", gid, baseMS+5000, []byte("hot"))
					// Keep ptrQ due in ReadyHub @ baseMS+150.
					enqueueReadyJob(t, tbl, ptrQ, "q-due-150", gid, baseMS+150, []byte("q"))
					clk.Advance(200 * time.Millisecond)

					// Unpark ptrP -> ReadyEventReady(5000) + NotifyExternalReady.
					require.NoError(t, tbl.WakeGroup(ctx, queue.WakeGroupReq{
						GroupScope: ptrP.Scope.L4,
						Pointer:    &ptrP,
					}))
				} else {
					// Pause ptrP's scope, drain ptrP from ReadyHub, add hot @ 5000,
					// enqueue due ptrQ @ 150, then unpause ptrP's scope.
					require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
						Level:   queue.ScopeLevelL4,
						ScopeID: ptrP.Scope.L4,
					}))
					clk.Advance(200 * time.Millisecond)
					emptyResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
						MaxItems: 1,
						MaxWait:  0,
						OwnerID:  [16]byte{1},
					})
					require.NoError(t, err)
					require.Empty(t, emptyResp.Items)

					enqueueReadyJob(t, tbl, ptrP, "p-hot-5000", gid, baseMS+5000, []byte("hot"))
					enqueueReadyJob(t, tbl, ptrQ, "q-due-150", gid, baseMS+150, []byte("q"))

					require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
						Level:   queue.ScopeLevelL4,
						ScopeID: ptrP.Scope.L4,
					}))
				}

				// First ClaimWork pick (EarliestDuePickInterval cycle start) MUST
				// probe ptrP's earlier cold item (100) and claim it ahead of Q (150)!
				cl, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{2},
				})
				require.NoError(t, err)
				require.Len(t, cl.Items, 1)
				require.Equal(t, ptrP, cl.Pointer, "must claim ptrP's earlier cold item instead of hiding it behind hot 5000 while Q is due")
				require.Equal(t, "p-cold-100", string(cl.Items[0].ItemID))
			})
		}
	}
}

// TestEvictableReady_FuturePointerInsideDueScopePreservesNextWake verifies on
// both MemColdIndex and PebbleColdIndex that a live future evicted pointer
// inside an already-due scope reports NextWakeAtMS accurately while deleted
// 's' markers past CutoffMS are skipped without reporting a spurious wake.
func TestEvictableReady_FuturePointerInsideDueScopePreservesNextWake(t *testing.T) {
	ctx := context.Background()
	for _, usePebble := range []bool{false, true} {
		idxName := "MemColdIndex"
		if usePebble {
			idxName = "PebbleColdIndex"
		}
		t.Run(idxName, func(t *testing.T) {
			var hub *ReadyHub
			tbl, clk, _, rawIdx, lockIdx, _ := openEvictableReadyStack(t, 7401, usePebble, func(o *TableOptions) {
				hub = NewReadyHub(o.Clock, 0, 0)
				t.Cleanup(hub.Close)
				o.Observer = hub
				o.MaxKHot = 2
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			pHead := makeTestPointerKey(1, 2, 3, 83, 1, 1, 1)
			pDeleted := makeTestPointerKey(1, 2, 3, 83, 1, 1, 2)
			pFuture := makeTestPointerKey(1, 2, 3, 83, 1, 1, 3)

			// Same L4 scope: head due at baseMS-100, mid deleted at baseMS+200, future live at baseMS+500.
			enqueueReadyJob(t, tbl, pHead, "head-due", gid, baseMS-100, []byte("a"))
			enqueueReadyJob(t, tbl, pDeleted, "mid-del", gid, baseMS+200, []byte("b"))
			enqueueReadyJob(t, tbl, pFuture, "tail-future", gid, baseMS+500, []byte("c"))
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(3), tbl.evictedReadyPtrCount.Load())

			// Park head pointer and cancel mid pointer (leaving a deleted 's' tombstone at baseMS+200).
			require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
				Pointer: pHead,
				TTLMS:   60_000,
			}))
			require.NoError(t, tbl.CancelPointer(ctx, pDeleted))
			_, err := tbl.MaintainCold(ctx, baseMS, 0, 0)
			require.NoError(t, err)

			// Direct ScanReadyCandidates with CutoffMS=baseMS must return pHead
			// (due) AND HasNextWakeAtMS=true, NextWakeAtMS=baseMS+500 (skipping deleted baseMS+200!).
			maxValid, aborted := tbl.coldIdxReadState()
			scanRes, err := rawIdx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            baseMS,
				MaxScopes:           16,
				MaxPointersPerScope: math.MaxInt,
				MaxTotalPointers:    16,
				MaxPhysicalKeys:     4096,
			}, maxValid, aborted)
			require.NoError(t, err)
			require.Len(t, scanRes.Candidates, 1)
			require.Equal(t, pHead, scanRes.Candidates[0].Pointer)
			require.True(t, scanRes.HasNextWakeAtMS)
			require.Equal(t, baseMS+500, scanRes.NextWakeAtMS)

			// SeedEvictedReadyIntoHub skips parked pHead and returns nextWakeAtMS=baseMS+500.
			foundDue, seeded, nextWake, hasWake, err := tbl.SeedEvictedReadyIntoHub(hub, baseMS, 64)
			require.NoError(t, err)
			require.Equal(t, 0, foundDue)
			require.Equal(t, 0, seeded)
			require.True(t, hasWake)
			require.Equal(t, baseMS+500, nextWake)
		})
	}
}

// TestEvictableReady_DiskOnlyWaitHonorsLookaheadMS verifies using SimClock that
// an evicted disk-only item due at now+2000ms with LookaheadMS=500ms wakes and
// is claimed when the clock advances by 1500ms (exact parity with resident work).
func TestEvictableReady_DiskOnlyWaitHonorsLookaheadMS(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7501, true, func(o *TableOptions) {
		hub = NewReadyHub(o.Clock, 0, 0)
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	ptr := makeTestPointerKey(1, 2, 3, 84, 1, 1, 1)

	// Enqueue item due at baseMS+2000ms, spill & evict.
	enqueueReadyJob(t, tbl, ptr, "future-2000", gid, baseMS+2000, []byte("lookahead"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Remove ptr from ReadyHub so ClaimWork must discover its wake purely from ColdIndex ('r'/'s').
	hub.SyncReady(nil)

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	type claimRes struct {
		resp queue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimRes, 1)
	go func() {
		r, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems:    1,
			LookaheadMS: 500,
			MaxWait:     5 * time.Second,
			OwnerID:     [16]byte{6},
		})
		resCh <- claimRes{resp: r, err: err}
	}()

	// Wait until the worker parks on ReadyHub.
	deadline := time.Now().Add(2 * time.Second)
	for hub.WaiterCount() == 0 {
		require.True(t, time.Now().Before(deadline), "worker did not park on ReadyHub")
		time.Sleep(1 * time.Millisecond)
	}

	// Advance +1400ms (still 100ms before lookahead horizon): must NOT wake yet.
	clk.Advance(1400 * time.Millisecond)
	select {
	case r := <-resCh:
		t.Fatalf("ClaimWork woke prematurely at +1400ms: resp=%+v err=%v", r.resp, r.err)
	case <-time.After(20 * time.Millisecond):
	}

	// Advance another +100ms (total +1500ms == 2000ms - 500ms lookahead): MUST wake & claim!
	clk.Advance(100 * time.Millisecond)
	select {
	case r := <-resCh:
		require.NoError(t, r.err)
		require.Len(t, r.resp.Items, 1)
		require.Equal(t, "future-2000", string(r.resp.Items[0].ItemID))
	case <-time.After(2 * time.Second):
		t.Fatalf("ClaimWork did not wake at +1500ms (disk-only wait ignored LookaheadMS)")
	}
}

// TestEvictableReady_ConcurrentClaimWorkZeroMaxWaitPeerSeeded verifies that
// when a peer worker has already seeded ReadyHub (so SeedEvictedReadyIntoHub
// returns seeded==0 while foundDue>0), ClaimWork with MaxWait==0 still retries
// SelectNext and claims due work instead of returning empty.
func TestEvictableReady_ConcurrentClaimWorkZeroMaxWaitPeerSeeded(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7601, true, func(o *TableOptions) {
		hub = NewReadyHub(o.Clock, 0, 0)
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	p1 := makeTestPointerKey(1, 2, 3, 85, 1, 1, 1)
	p2 := makeTestPointerKey(1, 2, 3, 85, 1, 1, 2)

	enqueueReadyJob(t, tbl, p1, "peer-1", gid, baseMS-50, []byte("one"))
	enqueueReadyJob(t, tbl, p2, "peer-2", gid, baseMS-40, []byte("two"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(2), tbl.evictedReadyPtrCount.Load())

	// Clear hub so both pointers are disk-only.
	hub.SyncReady(nil)

	// Verify SeedEvictedReadyIntoHub reports foundDue=2, seeded=2 on first call
	// and foundDue=2, seeded=0 on second call (peer already seeded hub).
	found1, seeded1, _, _, err := tbl.SeedEvictedReadyIntoHub(hub, baseMS, 64)
	require.NoError(t, err)
	require.Equal(t, 2, found1)
	require.Equal(t, 2, seeded1)

	found2, seeded2, _, _, err := tbl.SeedEvictedReadyIntoHub(hub, baseMS, 64)
	require.NoError(t, err)
	require.Equal(t, 2, found2)
	require.Equal(t, 0, seeded2)

	// Deterministically exercise the race where a peer seeds ReadyHub right after
	// this ClaimWork(MaxWait=0) misses SelectNext and before it calls
	// SeedEvictedReadyIntoHub (so SeedEvictedReadyIntoHub observes foundDue=2, seeded=0).
	hub.SyncReady(nil)
	var peerSeededOnce sync.Once
	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			// On the cold-ready probe step (when hub is still empty after SelectNext
			// missed), let a peer seed ReadyHub first so our own SeedEvictedReadyIntoHub
			// returns seeded==0 while foundDue>0.
			peerSeededOnce.Do(func() {
				_, _, _, _, _ = tbl.SeedEvictedReadyIntoHub(hub, baseMS, 64)
			})
			return fn(tbl)
		},
	}

	r1, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
		OwnerID:  [16]byte{10},
	})
	require.NoError(t, err)
	require.Len(t, r1.Items, 1, "MaxWait=0 ClaimWork must retry SelectNext when foundDue>0 even if peer already seeded hub")

	r2, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
		OwnerID:  [16]byte{11},
	})
	require.NoError(t, err)
	require.Len(t, r2.Items, 1)
	require.NotEqual(t, r1.Items[0].ItemIDHash, r2.Items[0].ItemIDHash)
}

// TestEvictableReady_MidScopeResumeBudgetAndMaxScopes verifies on both
// MemColdIndex and PebbleColdIndex that:
//   - mid-scope resume with MaxScopes=1 does not consume a scope slot when the
//     resumed scope yields 0 candidates (paused or remaining pointers > CutoffMS);
//   - mid-scope resume with MaxPhysicalKeys=1 and SkipScope!=nil never exceeds
//     MaxPhysicalKeys and makes strict forward progress without spinning.
func TestEvictableReady_MidScopeResumeBudgetAndMaxScopes(t *testing.T) {
	openIndices := func(t *testing.T) ([]ColdIndex, []string) {
		t.Helper()
		mIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = mIdx.Close() })
		cache := pebble.NewCache(4 << 20)
		t.Cleanup(cache.Unref)
		pIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/midscope-budget-idx",
			FS:            vfs.NewMem(),
			Cache:         cache,
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pIdx.Close() })
		return []ColdIndex{mIdx, pIdx}, []string{"MemColdIndex", "PebbleColdIndex"}
	}

	t.Run("MaxScopesOneNotBurnedByPastCutoffResumedScope", func(t *testing.T) {
		idxs, names := openIndices(t)
		pA1 := makeTestPointerKey(1, 2, 3, 91, 1, 1, 1)
		pA2 := makeTestPointerKey(1, 2, 3, 91, 1, 1, 2)
		pB1 := makeTestPointerKey(1, 2, 3, 92, 1, 1, 1)

		batch := ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: pA1, ColdCount: 1, ColdFloorMS: 1000},
				{Pointer: pA2, ColdCount: 1, ColdFloorMS: 5000}, // past cutoff 2000
				{Pointer: pB1, ColdCount: 1, ColdFloorMS: 1500}, // due <= 2000
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: pA1.Scope.L4, MinAtMS: 1000, PointerHash: pA1.PointerHash(), ColdCount: 1},
				{ScopeL4: pA2.Scope.L4, MinAtMS: 5000, PointerHash: pA2.PointerHash(), ColdCount: 1},
				{ScopeL4: pB1.Scope.L4, MinAtMS: 1500, PointerHash: pB1.PointerHash(), ColdCount: 1},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: pA1.Scope, MinAtMS: 1000},
				{Scope: pB1.Scope, MinAtMS: 1500},
			},
		}

		for i, idx := range idxs {
			require.NoError(t, idx.WriteSpillBatch(1, batch))

			// Page 1 returns pA1 with mid-scope cursor in scope A.
			p1, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            2000,
				MaxScopes:           1,
				MaxPointersPerScope: math.MaxInt,
				MaxTotalPointers:    1,
				MaxPhysicalKeys:     256,
			}, 1, nil)
			require.NoError(t, err, names[i])
			require.Len(t, p1.Candidates, 1, names[i])
			require.Equal(t, pA1, p1.Candidates[0].Pointer, names[i])
			require.True(t, p1.HasNextPtrCursor, names[i])

			// Page 2 with MaxScopes=1: pA2 is past cutoff (5000 > 2000), so scope A
			// yields 0 candidates and MUST NOT consume the 1 scope slot -> pB1 returned!
			p2, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				HasCutoffMS:         true,
				CutoffMS:            2000,
				HasCursor:           true,
				AfterMinAtMS:        p1.NextAfterMinAtMS,
				AfterScopeL4:        p1.NextAfterScopeL4,
				HasPtrCursor:        p1.HasNextPtrCursor,
				AfterPtrMinAtMS:     p1.NextAfterPtrMinAtMS,
				AfterPointerHash:    p1.NextAfterPointerHash,
				ResumeStage:         p1.NextResumeStage,
				BeforeEpoch:         p1.NextBeforeEpoch,
				MaxScopes:           1,
				MaxPointersPerScope: math.MaxInt,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     256,
			}, 1, nil)
			require.NoError(t, err, names[i])
			require.Len(t, p2.Candidates, 1, "%s burned MaxScopes=1 on empty resumed scope", names[i])
			require.Equal(t, pB1, p2.Candidates[0].Pointer, names[i])
			require.True(t, p2.HasNextWakeAtMS, names[i])
			require.Equal(t, int64(5000), p2.NextWakeAtMS, names[i])
		}
	})

	t.Run("MaxPhysicalKeysOneWithSkipScopeMakesProgress", func(t *testing.T) {
		idxs, names := openIndices(t)
		pA1 := makeTestPointerKey(1, 2, 3, 93, 1, 1, 1)
		pA2 := makeTestPointerKey(1, 2, 3, 93, 1, 1, 2)
		pB1 := makeTestPointerKey(1, 2, 3, 94, 1, 1, 1)

		batch1 := ColdSpillBatch{
			PtrMetas: []ColdPointerMeta{
				{Pointer: pA1, ColdCount: 1, ColdFloorMS: 1000},
				{Pointer: pA2, ColdCount: 1, ColdFloorMS: 1010},
				{Pointer: pB1, ColdCount: 1, ColdFloorMS: 1020},
			},
			ReadyPtrs: []ColdReadyPtrEntry{
				{ScopeL4: pA1.Scope.L4, MinAtMS: 1000, PointerHash: pA1.PointerHash(), ColdCount: 1},
				{ScopeL4: pA2.Scope.L4, MinAtMS: 1010, PointerHash: pA2.PointerHash(), ColdCount: 1},
				{ScopeL4: pB1.Scope.L4, MinAtMS: 1020, PointerHash: pB1.PointerHash(), ColdCount: 1},
			},
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: pA1.Scope, MinAtMS: 1000},
				{Scope: pB1.Scope, MinAtMS: 1020},
			},
		}
		// Add aborted 'r' epochs on scope A so Pebble's 'r' lookup would span multiple keys.
		abortedBatch := ColdSpillBatch{
			ReadyScopes: []ColdReadyScopeEntry{
				{Scope: pA1.Scope, MinAtMS: 1000},
			},
		}
		aborted := []EpochRange{{From: 2, To: 4}}

		for i, idx := range idxs {
			require.NoError(t, idx.WriteSpillBatch(1, batch1))
			for ep := uint64(2); ep <= 4; ep++ {
				require.NoError(t, idx.WriteSpillBatch(ep, abortedBatch))
			}

			// Get mid-scope cursor after pA1.
			p1, err := idx.ScanReadyCandidates(ColdReadyScanOptions{
				MaxScopes:           10,
				MaxPointersPerScope: math.MaxInt,
				MaxTotalPointers:    1,
				MaxPhysicalKeys:     256,
			}, 4, aborted)
			require.NoError(t, err, names[i])
			require.Len(t, p1.Candidates, 1)
			require.True(t, p1.HasNextPtrCursor)

			// Step with MaxPhysicalKeys=1 and SkipScope skipping scope A.
			opts := ColdReadyScanOptions{
				HasCursor:           true,
				AfterMinAtMS:        p1.NextAfterMinAtMS,
				AfterScopeL4:        p1.NextAfterScopeL4,
				HasPtrCursor:        p1.HasNextPtrCursor,
				AfterPtrMinAtMS:     p1.NextAfterPtrMinAtMS,
				AfterPointerHash:    p1.NextAfterPointerHash,
				ResumeStage:         p1.NextResumeStage,
				BeforeEpoch:         p1.NextBeforeEpoch,
				ResumeColdCount:     p1.NextResumeColdCount,
				ResumeSpillEpoch:    p1.NextResumeSpillEpoch,
				MaxScopes:           1,
				MaxPointersPerScope: math.MaxInt,
				MaxTotalPointers:    10,
				MaxPhysicalKeys:     1,
				SkipScope: func(sc queue.ScopePath) bool {
					return sc.L4 == pA1.Scope.L4
				},
			}
			var got []queue.PointerKey
			exhausted := false
			for step := 0; step < 32; step++ {
				res, err := idx.ScanReadyCandidates(opts, 4, aborted)
				require.NoError(t, err, "%s step %d", names[i], step)
				require.LessOrEqual(t, res.PhysicalKeysExamined, 1, "%s exceeded MaxPhysicalKeys=1 at step %d", names[i], step)
				for _, c := range res.Candidates {
					got = append(got, c.Pointer)
				}
				if res.Exhausted || !res.HasNextCursor {
					exhausted = res.Exhausted
					break
				}
				opts.HasCursor = true
				opts.AfterMinAtMS = res.NextAfterMinAtMS
				opts.AfterScopeL4 = res.NextAfterScopeL4
				opts.HasPtrCursor = res.HasNextPtrCursor
				opts.AfterPtrMinAtMS = res.NextAfterPtrMinAtMS
				opts.AfterPointerHash = res.NextAfterPointerHash
				opts.ResumeStage = res.NextResumeStage
				opts.BeforeEpoch = res.NextBeforeEpoch
				opts.ResumeColdCount = res.NextResumeColdCount
				opts.ResumeSpillEpoch = res.NextResumeSpillEpoch
			}
			require.True(t, exhausted, "%s did not converge under MaxPhysicalKeys=1", names[i])
			require.Equal(t, []queue.PointerKey{pB1}, got, names[i])
		}
	})
}

// TestEvictableReady_CancelFilterStatsAndV5DecodeCutID verifies:
//   - ScopeStatsErr, ListPointersErr, and InspectBucket hide evicted pointers
//     that have pending CancelPointer before coldOpDropPtr drains;
//   - Stats().ReadyPointerCount includes evicted ready pointers;
//   - decodeCheckpointPayload rejects v5 payloads with zero ColdIdxCutID when
//     evicted/shallow counts are non-zero.
func TestEvictableReady_CancelFilterStatsAndV5DecodeCutID(t *testing.T) {
	ctx := context.Background()
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 7701, true, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	ptr := makeTestPointerKey(1, 2, 3, 95, 1, 1, 1)

	enqueueReadyJob(t, tbl, ptr, "cancel-target", gid, baseMS-10, []byte("x"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Stats().ReadyPointerCount must include evicted ready pointers!
	require.Equal(t, int64(1), tbl.Stats().ReadyPointerCount)

	// lock coldGateMu in a background goroutine (simulating a concurrent
	// checkpoint or MaintainCold) so CancelPointer leaves coldOpDropPtr queued
	// and evictedCancelPending remains set during the read-API assertions.
	gateHeld := make(chan struct{})
	releaseGate := make(chan struct{})
	gateDone := make(chan struct{})
	go func() {
		defer close(gateDone)
		tbl.coldGateMu.Lock()
		close(gateHeld)
		<-releaseGate
		tbl.coldGateMu.Unlock()
	}()
	<-gateHeld

	require.NoError(t, tbl.CancelPointer(ctx, ptr))
	require.True(t, tbl.hasEvictedPtrCancelPending(ptr.PointerHash()))

	scStats, err := tbl.ScopeStatsErr(ptr.Scope, queue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(0), scStats.PointerCount)
	require.Equal(t, int64(0), scStats.ColdCount)

	ptrs, err := tbl.ListPointersErr(ptr.Scope, queue.ScopeLevelL4)
	require.NoError(t, err)
	require.Empty(t, ptrs)

	_, found := tbl.InspectBucket(ptr)
	require.False(t, found)

	close(releaseGate)
	<-gateDone

	// Drain pending cold ops and confirm ReadyPointerCount drops to 0.
	_, err = tbl.MaintainCold(ctx, baseMS, 0, 0)
	require.NoError(t, err)
	require.Equal(t, int64(0), tbl.Stats().ReadyPointerCount)

	// Verify v5 checkpoint decode rejects zero ColdIdxCutID when evicted/shallow counts > 0.
	badSnap := &ckptSnapshot{
		EvictedColdItemCount:    1,
		EvictedColdPtrCount:     1,
		EvictedReadyPtrCount:    1,
		EvictedShallowPtrCount:  1,
		EvictedShallowItemCount: 1,
		ColdIdxCutID:            [16]byte{}, // corrupt zero CutID!
	}
	encoded := encodeCheckpointPayload(badSnap)
	_, err = decodeCheckpointPayload(encoded)
	require.ErrorIs(t, err, errBadCheckpoint)
}

// TestEvictableReady_FollowerReplayLifecycleMutations verifies across both
// MemColdIndex/PebbleColdIndex and ShallowFIFO/ODirect that follower replay of
// OpParkBucket, OpUnparkBucket, OpCancelPointer, and OpBulkCancel against
// evicted ready pointers keeps leader and follower state identical.
func TestEvictableReady_FollowerReplayLifecycleMutations(t *testing.T) {
	ctx := context.Background()
	for _, usePebble := range []bool{false, true} {
		for _, forceODirect := range []bool{false, true} {
			idxName := "MemColdIndex"
			if usePebble {
				idxName = "PebbleColdIndex"
			}
			tierName := "ShallowFIFO"
			if forceODirect {
				tierName = "ODirect"
			}
			t.Run(idxName+"/"+tierName, func(t *testing.T) {
				optsFn := func(o *TableOptions) {
					o.MaxKHot = 2
					o.MinKHot = 0
					o.AllowZeroMinKHot = true
					if forceODirect {
						o.ShallowColdMaxBytes = 1
					}
				}
				leader, clk, _, _, lLock, lLog := openEvictableReadyStack(t, 7801, usePebble, optsFn)
				follower, _, _, _, fLock, _ := openEvictableReadyStack(t, 7802, usePebble, optsFn)
				lLock.armed.Store(true)
				fLock.armed.Store(true)

				var syncedLSN uint64
				replicateAll := func() {
					t.Helper()
					recs := lLog.RecordsAfter(syncedLSN)
					for _, rec := range recs {
						require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
						syncedLSN = rec.LSN
					}
					if syncedLSN > 0 {
						leader.SetPersistedCommitLSN(syncedLSN)
						follower.AdvanceCommit(syncedLSN)
						follower.SetPersistedCommitLSN(syncedLSN)
					}
				}

				baseMS := clk.NowMS()
				gidPark := makeULIDGroupID(baseMS, 1)
				gidCancel := makeULIDGroupID(baseMS, 2)
				gidBulk := makeULIDGroupID(baseMS, 3)
				pPark := makeTestPointerKey(1, 2, 3, 96, 1, 1, 1)
				pCancel := makeTestPointerKey(1, 2, 3, 96, 1, 1, 2)
				pBulk := makeTestPointerKey(1, 2, 3, 97, 1, 1, 3)
				payload := bytes.Repeat([]byte("m"), 64)

				enqueueReadyJob(t, leader, pPark, "park-item", gidPark, baseMS-30, payload)
				enqueueReadyJob(t, leader, pCancel, "cancel-item", gidCancel, baseMS-20, payload)
				enqueueReadyJob(t, leader, pBulk, "bulk-item-1", gidBulk, baseMS-10, payload)
				enqueueReadyJob(t, leader, pBulk, "bulk-item-2", gidBulk, baseMS-5, payload)
				replicateAll()

				// Spill and evict all 3 pointers on BOTH leader and follower.
				require.NoError(t, leader.spillForArenaHeadroom())
				require.NoError(t, follower.spillForArenaHeadroom())
				require.Equal(t, int64(3), leader.evictedReadyPtrCount.Load())
				require.Equal(t, int64(3), follower.evictedReadyPtrCount.Load())

				// Replicate ParkBucket -> WakeGroup(unpark) on evicted pPark.
				require.NoError(t, leader.ParkBucket(ctx, queue.ParkBucketReq{Pointer: pPark, TTLMS: 30_000}))
				replicateAll()
				require.Equal(t, leader.Stats().ParkedPointerCount, follower.Stats().ParkedPointerCount)

				require.NoError(t, leader.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: pPark.Scope.L4, Pointer: &pPark}))
				replicateAll()
				require.Equal(t, int64(0), follower.Stats().ParkedPointerCount)

				// Replicate CancelPointer on evicted pCancel.
				require.NoError(t, leader.CancelPointer(ctx, pCancel))
				replicateAll()

				// Replicate BulkCancel targeting pBulk's L4 scope (leaving pPark intact).
				require.NoError(t, leader.BulkCancel(ctx, queue.BulkCancelReq{
					GroupScope: pBulk.Scope.L4,
					StartMS:    baseMS - 1000,
					EndMS:      baseMS + 1000,
				}))
				replicateAll()

				// Drain maintenance on both and verify exact parity.
				_, err := leader.MaintainCold(ctx, baseMS, 0, 0)
				require.NoError(t, err)
				_, err = follower.MaintainCold(ctx, baseMS, 0, 0)
				require.NoError(t, err)

				lStats := leader.Stats()
				fStats := follower.Stats()
				require.Equal(t, int64(1), lStats.BacklogSize)
				require.Equal(t, int64(1), lStats.ReadyPointerCount)
				require.Equal(t, lStats.BacklogSize, fStats.BacklogSize)
				require.Equal(t, lStats.ColdItemCount, fStats.ColdItemCount)
				require.Equal(t, lStats.ReadyPointerCount, fStats.ReadyPointerCount)
				require.Equal(t, lStats.ParkedPointerCount, fStats.ParkedPointerCount)

				lReady, err := leader.ReadyPointersErr()
				require.NoError(t, err)
				fReady, err := follower.ReadyPointersErr()
				require.NoError(t, err)
				require.Len(t, lReady, 1)
				require.Equal(t, lReady[0].Pointer, pPark)
				require.Equal(t, len(lReady), len(fReady))
				require.Equal(t, fReady[0].Pointer, pPark)
			})
		}
	}
}
