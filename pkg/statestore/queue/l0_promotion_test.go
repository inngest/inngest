package queue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// ============================================================================
// L0 promotion concurrent Checkpoint & Cancel during queue.l0.after_detach,
// plus Cold wheel AdvanceWheel ErrArenaFull preserving wheel segment.
// ============================================================================

func TestL0PromotionConcurrentCheckpointAndCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("checkpoint_during_l0_after_detach_survives_power_loss", func(t *testing.T) {
		env := openRealEnv(t, 1004, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue into L0 (20s in the future -> inside 5s..60s DRAM L0 wheel).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("l0-ckpt-item"),
			GroupID: gid,
			AtMS:    now + 20_000,
			Payload: []byte("must-survive"),
		}); err != nil {
			t.Fatalf("Enqueue L0: %v", err)
		}
		if tbl.Stats().L0ItemCount != 1 {
			t.Fatalf("expected item in L0, got stats=%+v", tbl.Stats())
		}

		// Advance clock so item is due and run FlushAndCheckpoint INSIDE queue.l0.after_detach!
		env.clk.Advance(20 * time.Second)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hookFired.CompareAndSwap(false, true) {
				if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
					t.Errorf("FlushAndCheckpoint during l0.after_detach: %v", err)
				}
			}
		})
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		sim.SetPointHook(nil)
		if err != nil || promoted != 1 || !hookFired.Load() {
			t.Fatalf("PromoteDue: promoted=%d hookFired=%v err=%v", promoted, hookFired.Load(), err)
		}

		// Power-loss crash and reopen from the checkpoint written mid-detach!
		env.crashAndReopen(ctx)
		tbl = env.sh.Table()
		if _, err := tbl.PromoteDue(ctx, env.clk.NowMS()); err != nil {
			t.Fatalf("post-crash PromoteDue: %v", err)
		}
		resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "l0-ckpt-item" {
			t.Fatalf("L0 item lost across checkpoint during l0.after_detach: items=%+v err=%v", resp.Items, err)
		}
	})

	t.Run("cancel_during_l0_after_detach_no_double_free_or_resurrection", func(t *testing.T) {
		env := openRealEnv(t, 1005, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("l0-cancel-item"),
			GroupID: gid,
			AtMS:    now + 20_000,
			Payload: []byte("cancel-me"),
		}); err != nil {
			t.Fatalf("Enqueue L0: %v", err)
		}
		env.clk.Advance(20 * time.Second)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.l0.after_detach" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.CancelItem(ctx, CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: HashItemID([]byte("l0-cancel-item")),
					GroupID:    gid,
				}); err != nil {
					t.Errorf("CancelItem during l0.after_detach: %v", err)
				}
			}
		})
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		sim.SetPointHook(nil)
		if err != nil || promoted != 0 || !hookFired.Load() {
			t.Fatalf("PromoteDue after cancel: promoted=%d hookFired=%v err=%v", promoted, hookFired.Load(), err)
		}
		st := tbl.Stats()
		if st.BacklogSize != 0 || st.L0ItemCount != 0 || st.HotItemCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected clean zero state after cancel during l0.after_detach, got %+v", st)
		}
	})

	t.Run("cold_wheel_advance_arena_full_does_not_drop_segment", func(t *testing.T) {
		// 1-chunk arena (4 KiB): far-future item spills to cold wheel, then a hot
		// blocker fills the single arena chunk so AdvanceWheel hits ErrArenaFull
		// and MUST preserve the wheel segment for retry after blocker is acked!
		env := openRealEnv(t, 1006, nil, func(o *ShardOptions) {
			o.ArenaMaxBytes = 4 << 10 // exactly 1 chunk of 4 KiB
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(4, 0, 4003)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		// Enqueue far-future item (+120s -> > L0MaxHorizonMS -> spills to cold wheel on checkpoint).
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("wheel-future-1"),
			GroupID: gid,
			AtMS:    now + 120_000,
			Payload: []byte("preserve-me"),
		}); err != nil {
			t.Fatalf("Enqueue far-future: %v", err)
		}
		if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint (spill to wheel): %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 || tbl.Stats().AllocatedHotChunks != 0 {
			t.Fatalf("expected far-future item spilled to cold wheel: stats=%+v", tbl.Stats())
		}

		// Fill the single 4 KiB arena chunk with a hot blocker item.
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-blocker"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("blk"),
		}); err != nil {
			t.Fatalf("Enqueue hot-blocker: %v", err)
		}

		// Advance clock past +120s so wheel-future-1 is due; PromoteDue MUST fail
		// with ErrArenaFull and MUST NOT consume/drop the cold wheel segment!
		env.clk.Advance(125 * time.Second)
		if _, err := tbl.PromoteDue(ctx, env.clk.NowMS()); !errors.Is(err, ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull from PromoteDue when arena full, got %v", err)
		}
		if tbl.Stats().ColdItemCount != 1 {
			t.Fatalf("wheel item count corrupted on ErrArenaFull: %+v", tbl.Stats())
		}

		// Claim + ack hot-blocker to free the 4 KiB chunk.
		clm, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm.Items) != 1 || string(clm.Items[0].ItemID) != "hot-blocker" {
			t.Fatalf("Claim hot-blocker: items=%+v err=%v", clm.Items, err)
		}
		if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: clm.Items[0].ItemIDHash, LeaseToken: clm.Items[0].LeaseToken}); err != nil {
			t.Fatalf("Ack hot-blocker: %v", err)
		}

		// Retry PromoteDue: wheel-future-1 MUST still be in the cold wheel and promote cleanly!
		promoted, err := tbl.PromoteDue(ctx, env.clk.NowMS())
		if err != nil || promoted != 1 {
			t.Fatalf("retry PromoteDue failed (wheel segment dropped on prior ErrArenaFull!): promoted=%d err=%v", promoted, err)
		}
		clm2, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(clm2.Items) != 1 || string(clm2.Items[0].ItemID) != "wheel-future-1" || string(clm2.Items[0].Payload) != "preserve-me" {
			t.Fatalf("Claim wheel-future-1: items=%+v err=%v", clm2.Items, err)
		}
	})
}

func TestL0PerPointerIndexAndShortCircuit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		MaxKHot: 256,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	// Seed 2,000 unrelated future jobs across 50 pointers in L0 + farFuture.
	for i := 0; i < 2000; i++ {
		ptr := perfTestPtr(1, 1, 1, uint64(100+i%50), uint64(100+i%50))
		atMS := now + 15_000 + int64(i%50_000)
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("unrelated-l0-%d", i)),
			AtMS:    atMS,
			Payload: []byte("u"),
		}); err != nil {
			t.Fatalf("seed L0 %d: %v", i, err)
		}
	}

	// Pointer A has 0 L0 items and 1 immediate hot item (exercises ps.l0Count == 0 short-circuit).
	ptrA := perfTestPtr(1, 1, 1, 1, 1)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrA,
		GroupID: makeGroupIDWithTS(now, 9001),
		ItemID:  []byte("hot-a"),
		AtMS:    now,
		Payload: []byte("pa"),
	}); err != nil {
		t.Fatalf("Enqueue hot-a: %v", err)
	}
	respA, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 5000})
	if err != nil || len(respA.Items) != 1 || string(respA.Items[0].ItemID) != "hot-a" {
		t.Fatalf("ClaimBatch ptrA: items=%d err=%v", len(respA.Items), err)
	}

	// Pointer B has 2 L0 items: one due at +10s, one later at +40s.
	ptrB := perfTestPtr(1, 1, 1, 2, 2)
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrB,
		GroupID: makeGroupIDWithTS(now, 9002),
		ItemID:  []byte("l0-b-soon"),
		AtMS:    now + 10_000,
		Payload: []byte("pb1"),
	}); err != nil {
		t.Fatalf("Enqueue l0-b-soon: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, EnqueueReq{
		Pointer: ptrB,
		GroupID: makeGroupIDWithTS(now, 9003),
		ItemID:  []byte("l0-b-later"),
		AtMS:    now + 40_000,
		Payload: []byte("pb2"),
	}); err != nil {
		t.Fatalf("Enqueue l0-b-later: %v", err)
	}

	clk.Advance(11 * time.Second)
	respB, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrB, MaxItems: 4, LeaseTTLMS: 5000})
	if err != nil || len(respB.Items) != 1 || string(respB.Items[0].ItemID) != "l0-b-soon" {
		t.Fatalf("ClaimBatch ptrB: items=%+v err=%v", respB.Items, err)
	}

	// Cancel ptrB and verify its empty byPtr map is cleaned up.
	if err := tbl.CancelPointer(ctx, ptrB); err != nil {
		t.Fatalf("CancelPointer ptrB: %v", err)
	}
	tbl.l0.mu.Lock()
	_, stillIndexed := tbl.l0.byPtr[ptrB]
	tbl.l0.mu.Unlock()
	if stillIndexed {
		t.Fatalf("expected empty byPtr map for ptrB to be deleted after removal")
	}
	if got := tbl.l0.Len(); got != 2000 {
		t.Fatalf("expected 2000 unrelated L0 items to remain untouched, got %d", got)
	}
}

func TestStormPromotionCapsHotArenaAndSurvivesCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(601))
	coldFS := sim.NewSimFS(sim.NewRand(602))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	open := func() (*wal.WAL, *coldqueue.ODirectFIFOWheelStore, *Shard) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:                  coldFS,
			Clock:               clk,
			SyncIO:              true,
			StormThresholdBytes: 32 << 10,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		sh, err := OpenShard(ctx, ShardOptions{
			ShardID:     6,
			VShard:      6,
			WAL:         w,
			Cold:        cold,
			Clock:       clk,
			AutoPersist: true,
			MaxKHot:     16,
			MinKHot:     16,
		})
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		return w, cold, sh
	}

	w, cold, sh := open()
	defer func() {
		if sh != nil {
			_ = sh.Close()
		}
		if cold != nil {
			_ = cold.Close()
		}
		if w != nil {
			_ = w.Close()
		}
	}()

	now := clk.NowMS()
	dueMS := now + 120_000
	ptr := perfTestPtr(1, 1, 1, 6, 6)
	gid := makeGroupIDWithTS(now, 1)
	const nStorm = 256
	payload := bytes.Repeat([]byte("S"), 256)

	for i := 0; i < nStorm; i++ {
		if _, err := sh.Table().Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("storm-%04d", i)),
			AtMS:    dueMS,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	if got := sh.Table().arena.AllocatedBytes(); got != 0 {
		t.Fatalf("expected 0 hot arena bytes after spilling far-future storm to cold wheel, got %d", got)
	}

	// Advance clock past storm deadline and promote!
	clk.Advance(125 * time.Second)
	promoted, err := sh.Table().PromoteDue(ctx, clk.NowMS())
	if err != nil {
		t.Fatalf("PromoteDue: %v", err)
	}
	if promoted != nStorm {
		t.Fatalf("PromoteDue promoted=%d want %d", promoted, nStorm)
	}
	// Peak hot arena MUST be capped at K_hot (16 * 4 KiB = 64 KiB), NOT 256 * 4 KiB = 1 MiB!
	if arenaBytes := sh.Table().arena.AllocatedBytes(); arenaBytes > 16*4096 {
		t.Fatalf("storm promotion exceeded K_hot arena cap: got %d bytes, want <= %d", arenaBytes, 16*4096)
	}
	st := sh.Table().Stats()
	if st.HotItemCount != 16 || st.ColdItemCount != nStorm-16 || st.BacklogSize != nStorm {
		t.Fatalf("unexpected post-storm counts: hot=%d cold=%d backlog=%d", st.HotItemCount, st.ColdItemCount, st.BacklogSize)
	}

	// Checkpoint + abrupt crash + recovery via Shard must preserve all 256 items!
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("post-storm FlushAndCheckpoint: %v", err)
	}
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)
	sh, cold, w = nil, nil, nil

	w, cold, sh = open()
	if sh.NeedsCatchup() {
		t.Fatal("unexpected NeedsCatchup after storm crash recovery")
	}
	drained := 0
	for {
		resp, err := sh.Table().ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 10_000})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) == 0 {
			break
		}
		for _, it := range resp.Items {
			if !bytes.Equal(it.Payload, payload) {
				t.Fatalf("storm item %q payload mismatch", it.ItemID)
			}
			if err := sh.Table().AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			drained++
		}
	}
	if drained != nStorm {
		t.Fatalf("post-crash storm drain got %d items, want %d", drained, nStorm)
	}
}

type injectAppendFailColdStore struct {
	coldqueue.ColdQueueStore
	mu          sync.Mutex
	armed       bool
	failPtr     coldqueue.PointerHash
	failLane    coldqueue.LaneID
	failedOnce  bool
	failErr     error
	prioHints   []coldqueue.ColdLocHint
	decLiveRecs map[uint32]int32
}

func (s *injectAppendFailColdStore) AppendFIFO(
	vshard coldqueue.VShardID,
	ptr coldqueue.PointerHash,
	lane coldqueue.LaneID,
	parked bool,
	items []coldqueue.ColdItem,
) ([]coldqueue.ColdLocHint, error) {
	s.mu.Lock()
	shouldFail := s.armed && !s.failedOnce && ptr == s.failPtr && lane == s.failLane
	if shouldFail {
		s.failedOnce = true
	}
	err := s.failErr
	s.mu.Unlock()
	if shouldFail {
		return nil, err
	}
	hints, appendErr := s.ColdQueueStore.AppendFIFO(vshard, ptr, lane, parked, items)
	if appendErr == nil {
		s.mu.Lock()
		if s.armed && !s.failedOnce && ptr == s.failPtr && lane == coldqueue.LanePriority {
			s.prioHints = append(s.prioHints, hints...)
		}
		s.mu.Unlock()
	}
	return hints, appendErr
}

func (s *injectAppendFailColdStore) DecrementBlockLiveItems(blockID uint32, expectedEpoch uint64, count int32) bool {
	s.mu.Lock()
	if s.decLiveRecs == nil {
		s.decLiveRecs = make(map[uint32]int32)
	}
	s.decLiveRecs[blockID] += count
	s.mu.Unlock()
	return s.ColdQueueStore.DecrementBlockLiveItems(blockID, expectedEpoch, count)
}

func TestStormPromotePartialAppendFIFOFailureNoDupOrLeak(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(1201))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	rawCold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		StormThresholdBytes:   16 << 10,
		PromoteThresholdBytes: 4 << 10,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = rawCold.Close() }()

	ptrA := perfTestPtr(1, 1, 1, 91, 91)
	ptrB := perfTestPtr(1, 1, 1, 92, 92)
	injectedErr := errors.New("injected AppendFIFO LaneNormal failure")
	wrappedCold := &injectAppendFailColdStore{
		ColdQueueStore: rawCold,
		failPtr:        ptrB.PointerHash(),
		failLane:       coldqueue.LaneNormal,
		failErr:        injectedErr,
	}

	log := NewLocalLog()
	log.AutoCommit = true
	log.AutoPersist = true
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    wrappedCold,
		MaxKHot: 4,
		MinKHot: 4,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	// Align dueMS inside a 60s L1 wheel bucket so dueMS and dueMS+1000 share
	// the exact same storm wheel bucket!
	dueMS := ((now+120_000)/60_000)*60_000 + 10_000
	gid := makeGroupIDWithTS(now, 1)
	// 4 KiB payload × 20 LanePriority items = 80 KiB > 64 KiB shared slab cap,
	// forcing AppendFIFO(LanePriority) to flush/allocate real blocks with valid
	// ColdLocHints so DecrementBlockLiveItems rollback is deterministically verified.
	payload := bytes.Repeat([]byte("Z"), 4<<10)

	expectedIDs := make(map[string]int)

	// 1. Seed ptrB with 5 immediate items (AtMS <= now + 5s) so 1 item spills
	//    into ColdFIFO LaneNormal and sets coldFloorMS / coldTailMaxAtMS.
	//    Wait: we want coldFloorMS = dueMS + 500 so ptrB's storm items at dueMS
	//    route to LanePriority (< coldFloorMS) and storm items at dueMS+1000
	//    route to LaneNormal (>= coldTailMaxAtMS)!
	//    To get an item at dueMS+500 into ColdFIFO LaneNormal: temporarily
	//    advance or use coldFloorMS set by spilling items at dueMS+500 after
	//    enqueuing at now+5000? Even simpler: seed ptrB with 5 items at now+100..now+500
	//    first? No: dueMS > now+500, so all storm items would be > coldTailMaxAtMS!
	//    Instead: seed ptrB with 5 immediate items when clock is near dueMS+500?
	//    No, keep clock at `now` for storm enqueue, then BEFORE PromoteDue
	//    (after advancing clock to dueMS+2000!) enqueue 5 items on ptrB at
	//    dueMS+400..dueMS+500 so the 5th item spills to LaneNormal with
	//    coldFloorMS = coldTailMaxAtMS = dueMS+500!
	const perPtrStorm = 40
	// Enqueue ptrA first so ptrA precedes ptrB in ptrOrder inside PromoteDue
	// and has already committed hotSlice + coldSlice to ColdFIFO before ptrB fails!
	for i := 0; i < perPtrStorm; i++ {
		id := fmt.Sprintf("ptrA-storm-%03d", i)
		expectedIDs[id] = 1
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrA,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    dueMS + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}
	for i := 0; i < perPtrStorm; i++ {
		id := fmt.Sprintf("ptrB-storm-%03d", i)
		expectedIDs[id] = 1
		// Interleave priority (< dueMS+500) and normal (> dueMS+500) items so
		// the same wheel batch routes items to BOTH LanePriority and LaneNormal!
		atMS := dueMS + int64(i)
		if i%2 == 1 {
			atMS = dueMS + 1000 + int64(i)
		}
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrB,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    atMS,
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	// Spill all far-future storm items into the cold timing wheel.
	if _, _, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load()); err != nil {
		t.Fatalf("SpillAndCheckpoint storm wheel: %v", err)
	}

	// Advance clock past dueMS+2000 and seed 2*MaxKHot+1 (=9) immediate items on
	// ptrB at dueMS+492..dueMS+500 so HeadWindow exceeds the 2*K_hot Priority
	// Flood Guard and spills dueMS+500 into ColdFIFO LaneNormal (setting
	// coldFloorMS = coldTailMaxAtMS = dueMS+500 and leaving hotRoom == 0).
	clk.Advance(time.Duration(dueMS+2000-now) * time.Millisecond)
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("ptrB-seed-%d", i)
		expectedIDs[id] = 1
		if _, err := tbl.Enqueue(ctx, EnqueueReq{
			Pointer: ptrB,
			GroupID: gid,
			ItemID:  []byte(id),
			AtMS:    dueMS + 492 + int64(i),
			Payload: payload,
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	// Arm the one-shot AppendFIFO(ptrB, LaneNormal) failure right before
	// PromoteDue (after ptrB-seed has already spilled to LaneNormal).
	wrappedCold.mu.Lock()
	wrappedCold.armed = true
	wrappedCold.mu.Unlock()

	// First PromoteDue MUST fail on ptrB's LaneNormal AppendFIFO after ptrA
	// succeeded AND ptrB's LanePriority AppendFIFO succeeded.
	_, err = tbl.PromoteDue(ctx, clk.NowMS())
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected AppendFIFO error from first PromoteDue, got %v", err)
	}

	// Verify every valid LanePriority hint on ptrB was immediately rolled back
	// via DecrementBlockLiveItems so BlockTable.LiveItems never leaks!
	wrappedCold.mu.Lock()
	validPrioByBlock := make(map[uint32]int32)
	validPrioTotal := 0
	for _, h := range wrappedCold.prioHints {
		if h.Valid {
			validPrioByBlock[h.BlockID]++
			validPrioTotal++
		}
	}
	if validPrioTotal == 0 {
		wrappedCold.mu.Unlock()
		t.Fatal("test setup bug: expected >=1 valid prioHint on ptrB to exercise rollback")
	}
	for bid, wantDec := range validPrioByBlock {
		if gotDec := wrappedCold.decLiveRecs[bid]; gotDec < wantDec {
			wrappedCold.mu.Unlock()
			t.Fatalf("LiveItems leak on block %d: rolled back %d, want >= %d", bid, gotDec, wantDec)
		}
	}
	wrappedCold.mu.Unlock()

	// Retry PromoteDue: MUST succeed, skip ptrA's already-promoted items (no
	// duplicates!), and promote all of ptrB's storm items!
	if _, err := tbl.PromoteDue(ctx, clk.NowMS()); err != nil {
		t.Fatalf("retry PromoteDue failed: %v", err)
	}

	// Drain ALL items from ptrA and ptrB and verify exact once delivery!
	seen := make(map[string]int)
	for _, ptr := range []PointerKey{ptrA, ptrB} {
		for {
			resp, err := tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 16, LeaseTTLMS: 10_000})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				seen[string(it.ItemID)]++
				if err := tbl.AckLease(ctx, AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
					t.Fatalf("AckLease %s: %v", it.ItemID, err)
				}
			}
		}
	}
	if len(seen) != len(expectedIDs) {
		t.Fatalf("claimed unique items=%d want %d", len(seen), len(expectedIDs))
	}
	for id, cnt := range seen {
		if cnt != 1 {
			t.Fatalf("item %q claimed %d times (duplicate!)", id, cnt)
		}
	}
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 || st.InProgCount != 0 {
		t.Fatalf("expected empty table after full drain, got %+v", st)
	}
}
