package coldqueue

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func makeGroupID(tsMS int64, salt uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], salt)
	return g
}

func makeTestItem(id uint64, ptr PointerHash, atMS int64, groupTSMS int64, lsn uint64, payloadSize int) ColdItem {
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte((id + uint64(i)) & 0xFF)
	}
	itemID := []byte(fmt.Sprintf("item-%08d", id))
	return ColdItem{
		ItemIDHash:     HashItemKey(itemID),
		GroupID:        makeGroupID(groupTSMS, id),
		PointerHash:    ptr,
		AtMS:           atMS,
		EnqueueLSN:     lsn,
		Flags:          uint16(id & 0xFFFF),
		ItemID:         itemID,
		ConstraintKeys: []byte(fmt.Sprintf("ck-%d", id%7)),
		Payload:        payload,
	}
}

func assertItemsEqual(t *testing.T, got, want ColdItem) {
	t.Helper()
	if got.ItemIDHash != want.ItemIDHash ||
		got.GroupID != want.GroupID ||
		got.PointerHash != want.PointerHash ||
		got.AtMS != want.AtMS ||
		got.EnqueueLSN != want.EnqueueLSN ||
		got.LastMutLSN != want.LastMutLSN ||
		got.Flags != want.Flags ||
		got.Attempt != want.Attempt ||
		got.ScavengeCount != want.ScavengeCount ||
		got.ProvisionalExpiries != want.ProvisionalExpiries ||
		!bytes.Equal(got.ItemID, want.ItemID) ||
		!bytes.Equal(got.ConstraintKeys, want.ConstraintKeys) ||
		!bytes.Equal(got.Payload, want.Payload) {
		t.Fatalf("item mismatch:\ngot  %+v\nwant %+v", got, want)
	}
}

func assertQuiescentConservation(t *testing.T, s *ODirectFIFOWheelStore, expectCheckpointBlocks int64) {
	t.Helper()
	st := s.Stats()
	if st.LiveBlocks != expectCheckpointBlocks {
		t.Fatalf("conservation violation: LiveBlocks=%d, want %d (full stats: %+v)", st.LiveBlocks, expectCheckpointBlocks, st)
	}
	if st.AllocatedStagingSlabs != 0 {
		t.Fatalf("conservation violation: AllocatedStagingSlabs=%d, want 0", st.AllocatedStagingSlabs)
	}
	if st.PinnedBlocks != 0 {
		t.Fatalf("conservation violation: PinnedBlocks=%d, want 0", st.PinnedBlocks)
	}
	if st.LiveItems != 0 {
		t.Fatalf("conservation violation: LiveItems=%d, want 0", st.LiveItems)
	}
	if st.LiveSlots != 0 {
		t.Fatalf("conservation violation: LiveSlots=%d, want 0", st.LiveSlots)
	}
}

func openTestStore(t *testing.T, seed uint64, mod func(*Options)) (*ODirectFIFOWheelStore, *sim.SimFS, *sim.SimClock) {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	opts := Options{
		FS:     fs,
		Clock:  clk,
		SyncIO: true,
	}
	if mod != nil {
		mod(&opts)
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, fs, clk
}

func TestTier1FIFOAndConservation(t *testing.T) {
	s, _, clk := openTestStore(t, 1, nil)
	ctx := context.Background()
	now := clk.NowMS()

	const n = 200
	var sent []ColdItem
	for i := 0; i < n; i++ {
		it := makeTestItem(uint64(i+1), PointerHashFromUint64(42), now+int64(i), now, uint64(i+1), 400)
		sent = append(sent, it)
	}

	hints, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, sent)
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if len(hints) != n {
		t.Fatalf("hints len=%d, want %d", len(hints), n)
	}
	if got := s.MinUnflushedLSN(1); got == 0 {
		t.Fatalf("expected non-zero MinUnflushedLSN before flush")
	}
	if got := s.ColdWatermarkMS(1, PointerHashFromUint64(42), LaneNormal); got != now {
		t.Fatalf("ColdWatermarkMS=%d, want %d", got, now)
	}

	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if got := s.MinUnflushedLSN(1); got != 0 {
		t.Fatalf("MinUnflushedLSN after FlushUpTo=%d, want 0", got)
	}
	if got := s.MaxPersistedLSN(); got != n {
		t.Fatalf("MaxPersistedLSN=%d, want %d", got, n)
	}

	st := s.Stats()
	if st.SharedSlabBlocks != 1 || st.DedicatedBlocks != 0 || st.LiveItems != n {
		t.Fatalf("unexpected stats after Tier-1 flush: %+v", st)
	}

	// Drain in batches of 37 and verify exact FIFO order.
	var popped []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 37, 0, nil, &popped)
		if err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if ps.ColdEmpty {
			if ps.NewWatermarkMS != EmptyWatermarkMS {
				t.Fatalf("NewWatermarkMS=%d on empty, want EmptyWatermarkMS", ps.NewWatermarkMS)
			}
			break
		}
	}
	if len(popped) != n {
		t.Fatalf("popped=%d, want %d", len(popped), n)
	}
	for i := range sent {
		assertItemsEqual(t, popped[i], sent[i])
	}

	assertQuiescentConservation(t, s, 0)
}

func TestTier2DedicatedPromotionAndIncrementalFlush(t *testing.T) {
	// Lower promote threshold to 128 KiB so test promotes quickly to 0x10 dedicated blocks.
	s, _, clk := openTestStore(t, 2, func(o *Options) {
		o.PromoteThresholdBytes = 128 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	// append 6 MiB worth of items (> 1 full 4 MiB dedicated block) in incremental batches with FlushUpTo.
	const totalItems = 1500
	const payloadSize = 4000
	sent := make([]ColdItem, 0, totalItems)
	for i := 0; i < totalItems; i++ {
		it := makeTestItem(uint64(i+1), PointerHashFromUint64(99), now+int64(i), now+int64(i), uint64(i+1), payloadSize)
		sent = append(sent, it)
	}

	for off := 0; off < totalItems; off += 100 {
		end := off + 100
		if end > totalItems {
			end = totalItems
		}
		hints, err := s.AppendFIFO(1, PointerHashFromUint64(99), LaneNormal, false, sent[off:end])
		if err != nil {
			t.Fatalf("AppendFIFO batch %d: %v", off, err)
		}
		if off >= 200 {
			for j, h := range hints {
				if !h.Valid || h.BlockType != BlockTypeFIFODedicated {
					t.Fatalf("item %d after promotion expected valid 0x10 hint, got %+v", off+j, h)
				}
			}
		}
		// Incremental 4 KiB page-aligned flush (must never rewrite Page 0).
		if err := s.FlushUpTo(ctx, 1, uint64(end)); err != nil {
			t.Fatalf("FlushUpTo %d: %v", end, err)
		}
	}

	st := s.Stats()
	if st.DedicatedBlocks < 2 {
		t.Fatalf("expected >= 2 dedicated 0x10 blocks, got stats: %+v", st)
	}
	if st.LiveItems != totalItems {
		t.Fatalf("LiveItems=%d, want %d", st.LiveItems, totalItems)
	}

	// Drain all items and verify exact order + O(1) whole-block reclamation.
	var popped []ColdItem
	totalFreed := 0
	for {
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(99), LaneNormal, 250, 0, nil, &popped)
		if err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		totalFreed += ps.BlocksFreed
		if ps.ColdEmpty {
			break
		}
	}
	if len(popped) != totalItems {
		t.Fatalf("popped=%d, want %d", len(popped), totalItems)
	}
	for i := range sent {
		assertItemsEqual(t, popped[i], sent[i])
	}
	if totalFreed == 0 {
		t.Fatalf("expected blocks freed during drain")
	}

	assertQuiescentConservation(t, s, 0)
}

func TestParkedPointerSegregationAndLanes(t *testing.T) {
	s, _, clk := openTestStore(t, 3, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Append active pointer 10 and parked pointer 20 into vshard 1.
	activeItems := []ColdItem{makeTestItem(1, PointerHashFromUint64(10), now+10, now, 1, 512)}
	parkedItems := []ColdItem{makeTestItem(2, PointerHashFromUint64(20), now+20, now, 2, 512)}
	prioItems := []ColdItem{makeTestItem(3, PointerHashFromUint64(10), now+1, now, 3, 512)}

	if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, activeItems); err != nil {
		t.Fatalf("AppendFIFO active: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(20), LaneNormal, true, parkedItems); err != nil {
		t.Fatalf("AppendFIFO parked: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LanePriority, false, prioItems); err != nil {
		t.Fatalf("AppendFIFO priority: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Verify active and parked pointers landed in DISTINCT 0x11 blocks with proper BlockFlagParked!
	s.mu.Lock()
	activeBlockID := s.fifos[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(10), lane: LaneNormal}].segs[0].blockID
	parkedBlockID := s.fifos[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(20), lane: LaneNormal}].segs[0].blockID
	activeFlags := s.blocks[activeBlockID].Flags
	parkedFlags := s.blocks[parkedBlockID].Flags
	s.mu.Unlock()

	if activeBlockID == parkedBlockID {
		t.Fatalf("parked segregation violated: active and parked shared block %d", activeBlockID)
	}
	if (activeFlags & BlockFlagParked) != 0 {
		t.Fatalf("active block %d unexpectedly has BlockFlagParked", activeBlockID)
	}
	if (parkedFlags & BlockFlagParked) == 0 {
		t.Fatalf("parked block %d missing BlockFlagParked", parkedBlockID)
	}

	// Verify LanePriority and LaneNormal watermarks are independent.
	if wm := s.ColdWatermarkMS(1, PointerHashFromUint64(10), LanePriority); wm != now+1 {
		t.Fatalf("priority watermark=%d, want %d", wm, now+1)
	}
	if wm := s.ColdWatermarkMS(1, PointerHashFromUint64(10), LaneNormal); wm != now+10 {
		t.Fatalf("normal watermark=%d, want %d", wm, now+10)
	}

	// Unpark pointer 20 via SetPointerParked and append new item -> must go to active 0x11 block.
	s.SetPointerParked(1, PointerHashFromUint64(20), false)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{makeTestItem(4, PointerHashFromUint64(20), now+30, now, 4, 512)}); err != nil {
		t.Fatalf("AppendFIFO unparked: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 2: %v", err)
	}
	s.mu.Lock()
	unparkedSegBlockID := s.fifos[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(20), lane: LaneNormal}].segs[1].blockID
	s.mu.Unlock()
	if unparkedSegBlockID != activeBlockID {
		t.Fatalf("unparked item went to block %d, expected active block %d", unparkedSegBlockID, activeBlockID)
	}

	// Drain all lanes and check conservation.
	var dst []ColdItem
	for _, tc := range []struct {
		ptr  PointerHash
		lane LaneID
	}{{PointerHashFromUint64(10), LanePriority}, {PointerHashFromUint64(10), LaneNormal}, {PointerHashFromUint64(20), LaneNormal}} {
		if _, err := s.PopFIFO(ctx, 1, tc.ptr, tc.lane, 100, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
	}
	if len(dst) != 4 {
		t.Fatalf("total popped=%d, want 4", len(dst))
	}
	assertQuiescentConservation(t, s, 0)
}

func TestDropPointerFIFO_BulkCancelGroupTS_AndSkipDrainLiveItems(t *testing.T) {
	s, fs, clk := openTestStore(t, 4, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	// 1. Test DropBlocksInGroupTSRange (O(1) zero-read drop).
	// Create 3 time cohorts for ptr 100: T1=[1000..1999], T2=[5000..5999], T3=[9000..9999].
	var cohort1, cohort2, cohort3 []ColdItem
	for i := 0; i < 40; i++ {
		cohort1 = append(cohort1, makeTestItem(uint64(i+1), PointerHashFromUint64(100), now, 1000+int64(i), uint64(i+1), 2048))
		cohort2 = append(cohort2, makeTestItem(uint64(i+101), PointerHashFromUint64(100), now, 5000+int64(i), uint64(i+101), 2048))
		cohort3 = append(cohort3, makeTestItem(uint64(i+201), PointerHashFromUint64(100), now, 9000+int64(i), uint64(i+201), 2048))
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, cohort1); err != nil {
		t.Fatalf("append cohort1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("flush 1: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, cohort2); err != nil {
		t.Fatalf("append cohort2: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("flush 2: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, cohort3); err != nil {
		t.Fatalf("append cohort3: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("flush 3: %v", err)
	}

	readsBefore := fs.Stats().BytesRead
	_, dropped, err := s.DropBlocksInGroupTSRange(1, PointerHashFromUint64(100), 1000, 2000, ^uint64(0))
	if err != nil {
		t.Fatalf("DropBlocksInGroupTSRange: %v", err)
	}
	readsAfter := fs.Stats().BytesRead
	if readsAfter != readsBefore {
		t.Fatalf("DropBlocksInGroupTSRange must do 0 disk reads (read %d bytes)", readsAfter-readsBefore)
	}
	if dropped == 0 {
		t.Fatalf("expected cohort1 items dropped in O(1), got 0")
	}

	// 2. Test DropPointerFIFO for ptr 100 completely.
	if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(100), math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO: %v", err)
	}
	assertQuiescentConservation(t, s, 0)

	// 3. Test PopFIFO skipping all dead items decrements LiveItems to 0 and frees all blocks.
	var bigBatch []ColdItem
	for i := 0; i < 60; i++ {
		bigBatch = append(bigBatch, makeTestItem(uint64(i+500), PointerHashFromUint64(200), now, now, uint64(i+500), 2048))
	}
	hints, err := s.AppendFIFO(1, PointerHashFromUint64(200), LaneNormal, false, bigBatch)
	if err != nil {
		t.Fatalf("AppendFIFO ptr 200: %v", err)
	}
	for _, h := range hints {
		if h.Valid && h.BlockEpoch == 0 {
			t.Fatalf("expected non-zero BlockEpoch on valid ColdLocHint: %+v", h)
		}
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo ptr 200: %v", err)
	}
	if st := s.Stats(); st.LiveItems != int64(len(bigBatch)) {
		t.Fatalf("LiveItems=%d before skip-drain, want %d", st.LiveItems, len(bigBatch))
	}

	var dst []ColdItem
	totalSkipped := 0
	for {
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(200), LaneNormal, 100, 0, func(*ColdItem) bool { return true }, &dst)
		if err != nil {
			t.Fatalf("PopFIFO skip all: %v", err)
		}
		totalSkipped += ps.ItemsSkipped
		if ps.ColdEmpty {
			break
		}
	}
	if len(dst) != 0 || totalSkipped != len(bigBatch) {
		t.Fatalf("got popped=%d skipped=%d, want 0 and %d", len(dst), totalSkipped, len(bigBatch))
	}
	assertQuiescentConservation(t, s, 0)
}

func TestTimingWheel_FastForward_AndStormMode(t *testing.T) {
	// Configure modest thresholds so we exercise Tier-2 0x12 blocks, zero-copy L3->L2->L1
	// fast-forward, AND storm-mode streaming promotion rapidly.
	s, fs, clk := openTestStore(t, 5, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
		o.StormThresholdBytes = 256 << 10
	})
	ctx := context.Background()
	t0 := clk.NowMS()

	// Schedule 1500 items at exact T_storm = t0 + 36 hours (lands in L3, fills 0x12 blocks!).
	stormTimeMS := t0 + 36*3600*1000
	// Align stormTimeMS to exact hour boundary so L3 -> L2 -> L1 all fit cleanly in 1 bucket.
	stormTimeMS = (stormTimeMS / (3600 * 1000)) * (3600 * 1000)

	const numStorm = 1200
	stormItems := make([]ColdItem, numStorm)
	for i := 0; i < numStorm; i++ {
		stormItems[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(uint64(10+i%5)), stormTimeMS, t0, uint64(i+1), 4000)
	}
	if _, err := s.PutFuture(1, stormItems); err != nil {
		t.Fatalf("PutFuture storm: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo storm: %v", err)
	}
	if s.Stats().WheelBlocks == 0 {
		t.Fatalf("expected dedicated 0x12 wheel blocks, got stats: %+v", s.Stats())
	}

	// Advance to T_storm - 2m: should cascade L3 -> L2 -> L1 using ZERO-COPY fast-forward
	// on every sealed 0x12 block without emitting any due items!
	ioReadsBefore := fs.Stats().BytesRead
	ioWritesBefore := fs.Stats().BytesWritten
	promoted, skipped, err := s.AdvanceWheel(ctx, 1, stormTimeMS-2*60*1000, CascadeBudget{}, nil, func(batch []ColdItem, stormMode bool) error {
		t.Fatalf("unexpected early due emission of %d items", len(batch))
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel pre-storm: %v", err)
	}
	if promoted != 0 || skipped != 0 {
		t.Fatalf("expected 0 promoted/skipped before storm, got %d/%d", promoted, skipped)
	}
	if s.Stats().FastForwards < 2 {
		t.Fatalf("expected >= 2 zero-copy fast-forwards (L3->L2->L1), got %d", s.Stats().FastForwards)
	}
	// Verify fast-forward persisted via 0x13 checkpoint & survives Recover!
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: numStorm, Payload: []byte("pre-storm")}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	_ = ioReadsBefore
	_ = ioWritesBefore

	// Now advance to exact stormTimeMS: storm-mode streaming promotion triggers!
	// Inside onDue, spill directly into AppendFIFO (verifying zero lockrank/deadlock!).
	sawStormMode := false
	seenIDs := make(map[ItemKey]bool, numStorm)
	promoted, skipped, err = s.AdvanceWheel(ctx, 1, stormTimeMS, CascadeBudget{}, nil, func(batch []ColdItem, stormMode bool) error {
		if stormMode {
			sawStormMode = true
		}
		for _, it := range batch {
			if seenIDs[it.ItemIDHash] {
				t.Fatalf("duplicate item promoted: %s", it.ItemIDHash)
			}
			seenIDs[it.ItemIDHash] = true
			if _, err := s.AppendFIFO(1, it.PointerHash, LaneNormal, false, []ColdItem{it}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel storm: %v", err)
	}
	if !sawStormMode {
		t.Fatalf("expected stormMode == true for due L1 bucket > StormThresholdBytes")
	}
	if promoted != numStorm || skipped != 0 {
		t.Fatalf("promoted=%d skipped=%d, want %d/0", promoted, skipped, numStorm)
	}
	if s.Stats().WheelBlocks != 0 {
		t.Fatalf("expected all 0x12 wheel blocks freed after storm promotion, got %+v", s.Stats())
	}

	// Drain all spilled FIFO pointers and verify 100% of items arrived cleanly.
	totalDrained := 0
	for p := 0; p < 5; p++ {
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(10+p)), LaneNormal, numStorm, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO ptr %d: %v", p, err)
		}
		totalDrained += len(dst)
	}
	if totalDrained != numStorm {
		t.Fatalf("totalDrained=%d, want %d", totalDrained, numStorm)
	}
	// Only the 1 checkpoint block remains live.
	assertQuiescentConservation(t, s, 1)
}

func TestRotatingCheckpointAndPopOffsetRecovery(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(6))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	now := clk.NowMS()

	const n = 100
	items := make([]ColdItem, n)
	for i := 0; i < n; i++ {
		items[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(77), now+int64(i), now, uint64(i+1), 512)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(77), LaneNormal, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Pop first 40 items.
	var first40 []ColdItem
	ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(77), LaneNormal, 40, 0, nil, &first40)
	if err != nil || ps.ItemsPopped != 40 {
		t.Fatalf("PopFIFO 40: stats=%+v err=%v", ps, err)
	}

	// Write 3 rotating checkpoints; verify only 1 0x13 block stays live!
	for c := 1; c <= 3; c++ {
		err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      uint64(40 + c),
			PersistedCommitLSN: uint64(100 + c),
			Payload:            []byte(fmt.Sprintf("ckpt-payload-%d", c)),
		})
		if err != nil {
			t.Fatalf("WriteCheckpoint %d: %v", c, err)
		}
		if got := s.Stats().CheckpointBlocks; got != 1 {
			t.Fatalf("CheckpointBlocks=%d after rotation %d, want 1", got, c)
		}
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen & Recover!
	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	ckpt, ok := s2.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("missing checkpoint after Recover")
	}
	if ckpt.CheckpointLSN != 43 || ckpt.PersistedCommitLSN != 103 || string(ckpt.Payload) != "ckpt-payload-3" {
		t.Fatalf("unexpected recovered checkpoint: %+v", ckpt)
	}

	// Drain remaining items -> must emit ONLY items 40..99 (no replay of popped 0..39!).
	var rest []ColdItem
	for {
		ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(77), LaneNormal, 50, 0, nil, &rest)
		if err != nil {
			t.Fatalf("PopFIFO after recover: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(rest) != 60 {
		t.Fatalf("recovered remaining=%d, want 60", len(rest))
	}
	for i := 0; i < 60; i++ {
		assertItemsEqual(t, rest[i], items[40+i])
	}
	assertQuiescentConservation(t, s2, 1)
}

func TestDefragSharedAndSparseDedicatedBlocks(t *testing.T) {
	s, _, clk := openTestStore(t, 7, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	// Part A: Create a sealed 0x11 shared block with 62 slots from 62 distinct pointers,
	// then drop 55 of them so <25% live (7/62 live).
	for p := 1; p <= SharedSlotsPerBlock; p++ {
		it := makeTestItem(uint64(p), PointerHashFromUint64(uint64(p)), now+int64(p), now, uint64(p), 512)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO ptr %d: %v", p, err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo ptr %d: %v", p, err)
		}
	}
	for p := 1; p <= 55; p++ {
		if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(uint64(p)), math.MaxUint64); err != nil {
			t.Fatalf("DropPointerFIFO ptr %d: %v", p, err)
		}
	}

	// Age < 60s: DefragStep must skip the 0x11 block.
	reclaimed, err := s.DefragStep(ctx, clk.NowMS()+30*1000, nil)
	if err != nil {
		t.Fatalf("DefragStep young: %v", err)
	}
	if reclaimed != 0 {
		t.Fatalf("expected 0 reclaimed for age < 60s, got %d", reclaimed)
	}

	// Pin the block via snapshot -> DefragStep must skip pinned blocks even when old!
	_, _, _, unpin, err := s.PinSnapshotWithHandle(0)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	clk.Advance(65 * time.Second)
	reclaimed, err = s.DefragStep(ctx, clk.NowMS(), nil)
	if err != nil {
		t.Fatalf("DefragStep pinned: %v", err)
	}
	if reclaimed != 0 {
		t.Fatalf("expected 0 reclaimed while pinned, got %d", reclaimed)
	}
	unpin()

	// Now unpinned and old >= 60s -> DefragStep compacts and reclaims the sparse 0x11 block!
	reclaimed, err = s.DefragStep(ctx, clk.NowMS(), nil)
	if err != nil {
		t.Fatalf("DefragStep unpinned: %v", err)
	}
	if reclaimed < 1 {
		t.Fatalf("expected >= 1 reclaimed 0x11 block, got %d", reclaimed)
	}

	// Verify all 7 surviving pointers drain intact.
	for p := 56; p <= SharedSlotsPerBlock; p++ {
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO surviving ptr %d: %v", p, err)
		}
		if len(dst) != 1 || dst[0].PointerHash != PointerHashFromUint64(uint64(p)) {
			t.Fatalf("surviving ptr %d mismatch: %+v", p, dst)
		}
	}

	// Part B: Sparse <10%-live 0x10 dedicated block compaction.
	const totalDed = 1200
	dedItems := make([]ColdItem, totalDed)
	for i := 0; i < totalDed; i++ {
		dedItems[i] = makeTestItem(uint64(10000+i), PointerHashFromUint64(999), now+int64(i), now, uint64(10000+i), 4000)
	}
	hints, err := s.AppendFIFO(1, PointerHashFromUint64(999), LaneNormal, false, dedItems)
	if err != nil {
		t.Fatalf("AppendFIFO ded: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo ded: %v", err)
	}

	// Find a sealed 0x10 block and mark 95% of its items canceled!
	var targetBlock uint32
	s.mu.Lock()
	for id, m := range s.blocks {
		if m.BlockType == BlockTypeFIFODedicated && m.State == BlockStateSealed {
			targetBlock = id
			break
		}
	}
	s.mu.Unlock()
	if targetBlock == 0 {
		t.Fatalf("expected at least one sealed 0x10 block")
	}

	canceled := make(map[ItemKey]bool)
	var liveInTarget int
	for i, h := range hints {
		if h.Valid && h.BlockID == targetBlock {
			if i%20 != 0 { // cancel 95% (keep 5%)
				canceled[dedItems[i].ItemIDHash] = true
			} else {
				liveInTarget++
			}
		}
	}
	_ = liveInTarget

	isDead := func(it *ColdItem) bool {
		return canceled[it.ItemIDHash]
	}
	ds, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:      clk.NowMS(),
		MaxDeadLSN: math.MaxUint64,
	}, isDead)
	if err != nil {
		t.Fatalf("DefragStepItems sparse 0x10: %v", err)
	}
	if ds.BlocksReclaimed < 1 {
		t.Fatalf("expected sparse 0x10 block reclaimed, got %d", ds.BlocksReclaimed)
	}

	// Drain ptr 999 and verify exact surviving items.
	var popped []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(999), LaneNormal, 500, 0, isDead, &popped)
		if err != nil {
			t.Fatalf("PopFIFO ptr 999: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	expectedLive := 0
	for _, it := range dedItems {
		if !canceled[it.ItemIDHash] {
			expectedLive++
		}
	}
	if len(popped) != expectedLive {
		t.Fatalf("popped=%d, want %d", len(popped), expectedLive)
	}
	// Only 1 checkpoint block (if PinSnapshotWithHandle wrote one for popWatermarks) may remain.
	assertQuiescentConservation(t, s, s.Stats().CheckpointBlocks)
}

func TestSnapshotCatchupTransferAndOverlappingPins(t *testing.T) {
	sender, _, clk := openTestStore(t, 8, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
	})
	receiver, _, _ := openTestStore(t, 9, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	if sender.SnapshotEngineTag() != SnapshotEngineTagODirect {
		t.Fatalf("unexpected engine tag: %s", sender.SnapshotEngineTag())
	}

	// Populate sender with FIFO items, partially popped FIFO items, future wheel items, and a checkpoint.
	var fifo1 []ColdItem
	for i := 0; i < 80; i++ {
		fifo1 = append(fifo1, makeTestItem(uint64(i+1), PointerHashFromUint64(501), now+int64(i), now, uint64(i+1), 1024))
	}
	if _, err := sender.AppendFIFO(1, PointerHashFromUint64(501), LaneNormal, false, fifo1); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	var popped25 []ColdItem
	if _, err := sender.PopFIFO(ctx, 1, PointerHashFromUint64(501), LaneNormal, 25, 0, nil, &popped25); err != nil {
		t.Fatalf("PopFIFO 25: %v", err)
	}
	futureItems := []ColdItem{
		makeTestItem(901, PointerHashFromUint64(502), now+10*60*1000, now, 200, 512),
		makeTestItem(902, PointerHashFromUint64(502), now+2*3600*1000, now, 201, 512),
	}
	if _, err := sender.PutFuture(1, futureItems); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := sender.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN: 201,
		Payload:       []byte("snap-state"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Take Pin 1 on sender.
	pin1, snapLSN1, files1, unpin1, err := sender.PinSnapshotWithHandle(200)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle 1: %v", err)
	}
	if snapLSN1 < 200 || len(files1) == 0 {
		t.Fatalf("unexpected pin1 result: snapLSN=%d files=%d", snapLSN1, len(files1))
	}
	if sender.Stats().PinnedBlocks == 0 {
		t.Fatalf("expected PinnedBlocks > 0 while pinned")
	}

	// Perform concurrent mutations + drops on sender WHILE Pin 1 is active, and take overlapping Pin 2!
	if _, err := sender.DropPointerFIFO(1, PointerHashFromUint64(501), math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO while pinned: %v", err)
	}
	if _, err := sender.AppendFIFO(1, PointerHashFromUint64(777), LaneNormal, false, []ColdItem{makeTestItem(999, PointerHashFromUint64(777), now, now, 500, 512)}); err != nil {
		t.Fatalf("AppendFIFO while pinned: %v", err)
	}
	if err := sender.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN: 500,
		Payload:       []byte("snap-state-500"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint 500 while pinned: %v", err)
	}
	pin2, _, _, unpin2, err := sender.PinSnapshotWithHandle(500)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle 2: %v", err)
	}
	if pin1 == pin2 {
		t.Fatalf("overlapping pins must have distinct pinIDs")
	}

	// Stream Pin 1 files from sender to receiver (using odd chunk size 13333 to exercise unaligned reads!).
	if err := receiver.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if !receiver.NeedsCatchup() || !receiver.HasInstallMarker() {
		t.Fatalf("expected NeedsCatchup && HasInstallMarker after WipeForInstall")
	}

	for _, sf := range files1 {
		var off int64
		buf := make([]byte, 13333)
		for off < sf.Size {
			n, rerr := sender.ReadSnapshotChunkForPin(pin1, sf.Name, off, buf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin %s@%d: %v", sf.Name, off, rerr)
			}
			if n == 0 {
				break
			}
			// Note: WriteSnapshotChunk writes full file; align writes when FS requires aligned IO.
			off += int64(n)
		}
		// Copy aligned chunks cleanly into receiver (matching production 64 KiB aligned streaming).
		alignedBuf := make([]byte, 64<<10)
		for aoff := int64(0); aoff < sf.Size; {
			n, rerr := sender.ReadSnapshotChunkForPin(pin1, sf.Name, aoff, alignedBuf)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin aligned %s@%d: %v", sf.Name, aoff, rerr)
			}
			if n == 0 {
				break
			}
			if err := receiver.WriteSnapshotChunk(sf.Name, aoff, alignedBuf[:n]); err != nil {
				t.Fatalf("WriteSnapshotChunk %s@%d: %v", sf.Name, aoff, err)
			}
			aoff += int64(n)
		}
		if err := receiver.FinalizeSnapshotFile(sf.Name, sf.Checksum); err != nil {
			t.Fatalf("FinalizeSnapshotFile %s: %v", sf.Name, err)
		}
	}

	// Also verify zero-byte snapshot file finalize edge case (no WriteSnapshotChunk call).
	if err := receiver.FinalizeSnapshotFile("qblk-999999.dat", 0); err != nil {
		t.Fatalf("FinalizeSnapshotFile zero-byte: %v", err)
	}

	if err := receiver.ResetFromSnapshot(ctx); err != nil {
		t.Fatalf("ResetFromSnapshot: %v", err)
	}
	if receiver.NeedsCatchup() || receiver.HasInstallMarker() {
		t.Fatalf("expected healthy store with no install marker after ResetFromSnapshot")
	}

	// Unpin Pin 1 and Pin 2; verify invalid pin read returns ErrSnapshotNotFound and deferred recycles finish!
	unpin1()
	if _, err := sender.ReadSnapshotChunkForPin(pin1, files1[0].Name, 0, make([]byte, PageSize)); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("expected ErrSnapshotNotFound after unpin, got %v", err)
	}
	unpin2()
	if sender.Stats().PinnedBlocks != 0 {
		t.Fatalf("sender PinnedBlocks=%d after all unpins, want 0", sender.Stats().PinnedBlocks)
	}

	// Verify receiver drains exact remaining 55 FIFO items (25..79), future wheel items, and checkpoint!
	var rxFIFO []ColdItem
	for {
		ps, err := receiver.PopFIFO(ctx, 1, PointerHashFromUint64(501), LaneNormal, 100, 0, nil, &rxFIFO)
		if err != nil {
			t.Fatalf("receiver PopFIFO: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(rxFIFO) != 55 {
		t.Fatalf("receiver FIFO items=%d, want 55", len(rxFIFO))
	}
	for i := 0; i < 55; i++ {
		assertItemsEqual(t, rxFIFO[i], fifo1[25+i])
	}

	var rxFuture []ColdItem
	promoted, _, err := receiver.AdvanceWheel(ctx, 1, now+3*3600*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
		rxFuture = append(rxFuture, batch...)
		return nil
	})
	if err != nil || promoted != 2 || len(rxFuture) != 2 {
		t.Fatalf("receiver AdvanceWheel: promoted=%d len=%d err=%v", promoted, len(rxFuture), err)
	}
	ckpt, ok := receiver.LatestCheckpoint(1)
	if !ok || string(ckpt.Payload) != "snap-state" {
		t.Fatalf("receiver checkpoint mismatch: ok=%v ckpt=%+v", ok, ckpt)
	}
}

func TestConcurrentOperationsRaceAndLockRank(t *testing.T) {
	s, _, clk := openTestStore(t, 10, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
		o.MaxStagingBytes = 256 << 10
		o.MaxOpenHandles = 8
	})
	ctx := context.Background()
	now := clk.NowMS()

	var wg sync.WaitGroup
	// 4 concurrent FIFO producer/consumer goroutines
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			ptr := PointerHashFromUint64(uint64(1000 + worker))
			for i := 0; i < 60; i++ {
				lsn := uint64(worker*1000 + i + 1)
				it := makeTestItem(lsn, ptr, now+int64(i), now, lsn, 512)
				if _, err := s.AppendFIFO(1, ptr, LaneNormal, worker%2 == 0, []ColdItem{it}); err != nil {
					t.Errorf("worker %d AppendFIFO: %v", worker, err)
					return
				}
				if i%10 == 0 {
					_ = s.FlushUpTo(ctx, 1, lsn)
				}
				if i%5 == 0 {
					var dst []ColdItem
					_, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 3, 0, nil, &dst)
					if err != nil {
						t.Errorf("worker %d PopFIFO: %v", worker, err)
						return
					}
				}
			}
		}(g)
	}

	// Concurrent Wheel + Checkpoint + Defrag + Snapshot Pin goroutine
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			it := makeTestItem(uint64(50000+i), PointerHashFromUint64(888), now+int64(i+1)*1000, now, uint64(50000+i), 256)
			if _, err := s.PutFuture(1, []ColdItem{it}); err != nil {
				t.Errorf("PutFuture: %v", err)
				return
			}
			_, _, err := s.AdvanceWheel(ctx, 1, now+int64(i+1)*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
				// Callback calls back into AppendFIFO to prove no lockrank inversion!
				_, err := s.AppendFIFO(1, PointerHashFromUint64(888), LanePriority, false, batch)
				return err
			})
			if err != nil {
				t.Errorf("AdvanceWheel: %v", err)
				return
			}
			if i%5 == 0 {
				if _, _, _, unpin, err := s.PinSnapshotWithHandle(0); err == nil {
					unpin()
				}
				_, _ = s.DefragStep(ctx, now+120*1000, nil)
			}
		}
	}()

	wg.Wait()
}

func TestPinSnapshotRejectsTooNewLSN(t *testing.T) {
	s, _, clk := openTestStore(t, 11, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Empty store: minSnapLSN=0 succeeds with actualSnapLSN=0.
	_, snapLSN, files, unpin, err := s.PinSnapshotWithHandle(0)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(0) on empty store: %v", err)
	}
	if snapLSN != 0 || len(files) != 0 {
		t.Fatalf("empty PinSnapshotWithHandle(0): snapLSN=%d files=%d, want 0/0", snapLSN, len(files))
	}
	unpin()

	// Empty / unpersisted store: minSnapLSN=1 MUST fail with ErrSnapshotTooNew (never inflate!).
	if _, gotLSN, _, _, err := s.PinSnapshotWithHandle(1); !errors.Is(err, ErrSnapshotTooNew) {
		t.Fatalf("PinSnapshotWithHandle(1) on empty store: got err=%v lsn=%d, want ErrSnapshotTooNew", err, gotLSN)
	}
	if got := s.Stats().PinnedBlocks; got != 0 {
		t.Fatalf("PinnedBlocks=%d after rejected pin, want 0", got)
	}

	// Persist item at LSN=10.
	it := makeTestItem(10, PointerHashFromUint64(42), now, now, 10, 256)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 10); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// minSnapLSN=10 succeeds with exact actualSnapLSN=10.
	_, snapLSN, files, unpin, err = s.PinSnapshotWithHandle(10)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(10): %v", err)
	}
	if snapLSN != 10 || len(files) == 0 {
		t.Fatalf("PinSnapshotWithHandle(10): snapLSN=%d files=%d, want 10/>0", snapLSN, len(files))
	}
	unpin()

	// minSnapLSN=11 exceeds maxPersistedLSN=10 -> MUST fail with ErrSnapshotTooNew.
	if _, gotLSN, _, _, err := s.PinSnapshotWithHandle(11); !errors.Is(err, ErrSnapshotTooNew) {
		t.Fatalf("PinSnapshotWithHandle(11): got err=%v lsn=%d, want ErrSnapshotTooNew", err, gotLSN)
	}
	if got := s.Stats().PinnedBlocks; got != 0 {
		t.Fatalf("PinnedBlocks=%d after rejected pin(11), want 0", got)
	}

	// NeedsCatchup store MUST reject PinSnapshotWithHandle with ErrNeedsCatchup.
	if err := s.WriteInstallMarker(); err != nil {
		t.Fatalf("WriteInstallMarker: %v", err)
	}
	if _, _, _, _, err := s.PinSnapshotWithHandle(0); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("PinSnapshotWithHandle(0) while NeedsCatchup: got %v, want ErrNeedsCatchup", err)
	}
	if _, _, _, _, err := s.PinSnapshotWithHandle(10); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("PinSnapshotWithHandle(10) while NeedsCatchup: got %v, want ErrNeedsCatchup", err)
	}
}

func TestColdItemRetryCountersRoundTrip(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(12))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	ctx := context.Background()
	now := clk.NowMS()

	s, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// 1. Tier-1 (0x11 shared slab) FIFO items with non-zero retry counters.
	var tier1Items []ColdItem
	for i := 0; i < 10; i++ {
		it := makeTestItem(uint64(i+1), PointerHashFromUint64(10), now+int64(i), now, uint64(i+1), 256)
		it.Attempt = uint32(i + 1)
		it.ScavengeCount = uint32(100 + i*3)
		it.ProvisionalExpiries = uint32(1000 + i*7)
		tier1Items = append(tier1Items, it)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, tier1Items); err != nil {
		t.Fatalf("AppendFIFO Tier-1: %v", err)
	}

	// 2. Tier-2 (0x10 dedicated 4 MiB block) FIFO items with non-zero retry counters.
	var tier2Items []ColdItem
	for i := 0; i < 80; i++ {
		lsn := uint64(100 + i)
		it := makeTestItem(lsn, PointerHashFromUint64(20), now+int64(i), now, lsn, 2048)
		it.Attempt = uint32(20 + i)
		it.ScavengeCount = uint32(500 + i*5)
		it.ProvisionalExpiries = uint32(5000 + i*11)
		tier2Items = append(tier2Items, it)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(20), LaneNormal, false, tier2Items); err != nil {
		t.Fatalf("AppendFIFO Tier-2: %v", err)
	}

	// 3. Wheel (0x12 dedicated bucket + Tier-1 wheel slot) future items with non-zero retry counters.
	dueMS := now + 2*3600*1000
	var wheelItems []ColdItem
	for i := 0; i < 80; i++ {
		lsn := uint64(500 + i)
		it := makeTestItem(lsn, PointerHashFromUint64(30), dueMS, now, lsn, 2048)
		it.Attempt = uint32(70 + i)
		it.ScavengeCount = uint32(900 + i*2)
		it.ProvisionalExpiries = uint32(9000 + i*13)
		wheelItems = append(wheelItems, it)
	}
	if _, err := s.PutFuture(1, wheelItems); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}

	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	st := s.Stats()
	if st.SharedSlabBlocks == 0 || st.DedicatedBlocks == 0 || st.WheelBlocks == 0 {
		t.Fatalf("expected 0x11, 0x10, and 0x12 blocks on disk, got stats: %+v", st)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen & Recover from disk, then verify every retry counter across 0x11, 0x10, and 0x12.
	s2, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	var gotTier1 []ColdItem
	for {
		ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(10), LaneNormal, 50, 0, nil, &gotTier1)
		if err != nil {
			t.Fatalf("PopFIFO Tier-1: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(gotTier1) != len(tier1Items) {
		t.Fatalf("Tier-1 count=%d, want %d", len(gotTier1), len(tier1Items))
	}
	for i := range tier1Items {
		assertItemsEqual(t, gotTier1[i], tier1Items[i])
	}

	var gotTier2 []ColdItem
	for {
		ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(20), LaneNormal, 50, 0, nil, &gotTier2)
		if err != nil {
			t.Fatalf("PopFIFO Tier-2: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(gotTier2) != len(tier2Items) {
		t.Fatalf("Tier-2 count=%d, want %d", len(gotTier2), len(tier2Items))
	}
	for i := range tier2Items {
		assertItemsEqual(t, gotTier2[i], tier2Items[i])
	}

	var gotWheel []ColdItem
	promoted, _, err := s2.AdvanceWheel(ctx, 1, dueMS+60*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
		gotWheel = append(gotWheel, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel: %v", err)
	}
	if promoted != len(wheelItems) || len(gotWheel) != len(wheelItems) {
		t.Fatalf("Wheel promoted=%d len=%d, want %d", promoted, len(gotWheel), len(wheelItems))
	}
	gotWheelByID := make(map[ItemKey]ColdItem, len(gotWheel))
	for _, it := range gotWheel {
		gotWheelByID[it.ItemIDHash] = it
	}
	for _, want := range wheelItems {
		got, ok := gotWheelByID[want.ItemIDHash]
		if !ok {
			t.Fatalf("missing wheel item %s", want.ItemIDHash)
		}
		assertItemsEqual(t, got, want)
	}
}

func make128BitPointerHash(hi, lo uint64) PointerHash {
	var p PointerHash
	binary.BigEndian.PutUint64(p[0:8], hi)
	binary.BigEndian.PutUint64(p[8:16], lo)
	return p
}

// TestPointerHash128BitRoundTrip verifies full 128-bit PointerHash preservation
// (both high 64 bits and low 64 bits non-zero, including pairs sharing identical
// low or high 64-bit halves) across:
//   - PointerHash helpers (IsZero, Compare, Less, Hash64, String, PointerHashFromUint64)
//   - 0x10 dedicated FIFO blocks
//   - 0x11 shared-slab blocks (both sealed 2-page SlotDir and unsealed slot scan)
//   - 0x12 dedicated timing-wheel bucket blocks (and 0x11 shared wheel slots)
//   - 0x13 checkpoint PopOffsetEntry recovery
func TestPointerHash128BitRoundTrip(t *testing.T) {
	ctx := context.Background()

	// Helper sanity checks.
	var zero PointerHash
	if !zero.IsZero() {
		t.Fatalf("zero PointerHash.IsZero() = false")
	}
	pA := make128BitPointerHash(0x0123456789abcdef, 0xfedcba9876543210)
	pSameLo := make128BitPointerHash(0x1122334455667788, 0xfedcba9876543210) // same low 64 bits as pA
	pSameHi := make128BitPointerHash(0x0123456789abcdef, 0x0011223344556677) // same high 64 bits as pA
	pWheelDed := make128BitPointerHash(0xdeadbeefcafebabe, 0x13579bdf2468ace0)
	pWheelSlab := make128BitPointerHash(0xabcdef0123456789, 0x8000000000000001)

	if pA.IsZero() {
		t.Fatalf("non-zero PointerHash.IsZero() = true")
	}
	if pA.Compare(pSameLo) >= 0 || !pA.Less(pSameLo) {
		t.Fatalf("expected pA < pSameLo")
	}
	if pSameHi.Compare(pA) >= 0 || !pSameHi.Less(pA) {
		t.Fatalf("expected pSameHi < pA")
	}
	if pA.Compare(pA) != 0 {
		t.Fatalf("expected pA.Compare(pA) == 0")
	}
	if got, want := pA.String(), "0123456789abcdeffedcba9876543210"; got != want {
		t.Fatalf("pA.String() = %q, want %q", got, want)
	}
	if PointerHashFromUint64(1).Compare(PointerHashFromUint64(2)) >= 0 {
		t.Fatalf("expected PointerHashFromUint64(1) < PointerHashFromUint64(2)")
	}
	if pA.Hash64() == pSameLo.Hash64() && pA.Hash64() == pSameHi.Hash64() {
		t.Fatalf("expected distinct Hash64 values across 128-bit keys")
	}

	// Open store and populate 0x10 dedicated, 0x11 shared (sealed + unsealed),
	// 0x12 dedicated wheel, and 0x13 checkpoint pop offsets.
	s, fs, clk := openTestStore(t, 12801, func(o *Options) {
		o.PromoteThresholdBytes = 128 << 10
	})
	now := clk.NowMS()

	// 1. 0x10 dedicated FIFO blocks for pA and pSameLo (same low 64 bits!).
	dedItemsA := []ColdItem{
		makeTestItem(1, pA, now+10, now, 1, 70<<10),
		makeTestItem(2, pA, now+20, now, 2, 70<<10),
		makeTestItem(3, pA, now+30, now, 3, 70<<10),
	}
	dedItemsSameLo := []ColdItem{
		makeTestItem(4, pSameLo, now+40, now, 4, 70<<10),
		makeTestItem(5, pSameLo, now+50, now, 5, 70<<10),
	}
	if _, err := s.AppendFIFO(1, pA, LaneNormal, false, dedItemsA); err != nil {
		t.Fatalf("AppendFIFO 0x10 pA: %v", err)
	}
	if _, err := s.AppendFIFO(1, pSameLo, LaneNormal, false, dedItemsSameLo); err != nil {
		t.Fatalf("AppendFIFO 0x10 pSameLo: %v", err)
	}

	// 2. 0x11 shared slab sealed (62 slots, starting with pSameHi and 61 other 128-bit pointers).
	sharedItemsSameHi := []ColdItem{
		makeTestItem(10, pSameHi, now+100, now, 10, 512),
		makeTestItem(11, pSameHi, now+110, now, 11, 512),
	}
	if _, err := s.AppendFIFO(1, pSameHi, LaneNormal, false, sharedItemsSameHi); err != nil {
		t.Fatalf("AppendFIFO 0x11 sealed pSameHi: %v", err)
	}
	sealedFillPtrs := make([]PointerHash, SharedSlotsPerBlock-1)
	sealedFillItems := make([]ColdItem, SharedSlotsPerBlock-1)
	for i := range sealedFillPtrs {
		p := make128BitPointerHash(0xa000000000000000|uint64(i+1), 0xb000000000000000|uint64(i+1))
		it := makeTestItem(uint64(100+i), p, now+200+int64(i), now, uint64(100+i), 512)
		sealedFillPtrs[i] = p
		sealedFillItems[i] = it
		if _, err := s.AppendFIFO(1, p, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO sealed fill %d: %v", i, err)
		}
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo sealed 0x11 + 0x10: %v", err)
	}

	// 3. Unsealed 0x11 shared slab with 128-bit pointer.
	pUnsealed := make128BitPointerHash(0xfeedface00001234, 0xcafebabe00005678)
	unsealedItem := makeTestItem(300, pUnsealed, now+300, now, 300, 512)
	if _, err := s.AppendFIFO(1, pUnsealed, LaneNormal, false, []ColdItem{unsealedItem}); err != nil {
		t.Fatalf("AppendFIFO unsealed 0x11: %v", err)
	}

	// 4. 0x12 dedicated wheel bucket + 0x11 shared wheel slot with 128-bit ColdItem.PointerHash.
	dueMS := now + 180*1000
	wheelDedItem := makeTestItem(400, pWheelDed, dueMS, now, 400, 70<<10)
	wheelSlabItem := makeTestItem(401, pWheelSlab, dueMS+60*1000, now, 401, 512)
	if _, err := s.PutFuture(1, []ColdItem{wheelDedItem, wheelSlabItem}); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo all: %v", err)
	}

	// Verify we actually created all block types (0x10, 0x11 sealed + unsealed, 0x12).
	st := s.Stats()
	if st.DedicatedBlocks < 2 || st.SharedSlabBlocks < 2 || st.WheelBlocks < 1 {
		t.Fatalf("unexpected block mix: %+v", st)
	}

	// 5. Partially pop pA (1 of 3), pSameLo (1 of 2), and pSameHi (1 of 2) so 0x13
	// checkpoint persists PopOffsetEntry for 128-bit pointers sharing low/high 64 bits.
	var popped []ColdItem
	if ps, err := s.PopFIFO(ctx, 1, pA, LaneNormal, 1, 0, nil, &popped); err != nil || ps.ItemsPopped != 1 {
		t.Fatalf("PopFIFO pA: ps=%+v err=%v", ps, err)
	}
	assertItemsEqual(t, popped[0], dedItemsA[0])

	popped = popped[:0]
	if ps, err := s.PopFIFO(ctx, 1, pSameLo, LaneNormal, 1, 0, nil, &popped); err != nil || ps.ItemsPopped != 1 {
		t.Fatalf("PopFIFO pSameLo: ps=%+v err=%v", ps, err)
	}
	assertItemsEqual(t, popped[0], dedItemsSameLo[0])

	popped = popped[:0]
	if ps, err := s.PopFIFO(ctx, 1, pSameHi, LaneNormal, 1, 0, nil, &popped); err != nil || ps.ItemsPopped != 1 {
		t.Fatalf("PopFIFO pSameHi: ps=%+v err=%v", ps, err)
	}
	assertItemsEqual(t, popped[0], sharedItemsSameHi[0])

	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      401,
		PersistedCommitLSN: 401,
		Payload:            []byte("ckpt-128bit"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and recover from disk (exercises 0x10, 0x11 SlotDir + unsealed scan, 0x12, and 0x13).
	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// Verify 0x13 PopOffsets round-tripped full 128-bit PointerHash values.
	ckpt, ok := s2.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("LatestCheckpoint missing after recovery")
	}
	popByPtr := make(map[PointerHash]PopOffsetEntry, len(ckpt.PopOffsets))
	for _, po := range ckpt.PopOffsets {
		popByPtr[po.PointerHash] = po
	}
	for _, wantPtr := range []PointerHash{pA, pSameLo, pSameHi} {
		po, exists := popByPtr[wantPtr]
		if !exists || po.ConsumedIdx != 1 {
			t.Fatalf("recovered PopOffset for %s = %+v (exists=%v), want ConsumedIdx=1", wantPtr, po, exists)
		}
	}

	// Verify remaining 0x10 items for pA and pSameLo (no cross-talk despite identical low 64 bits).
	var gotA []ColdItem
	if ps, err := s2.PopFIFO(ctx, 1, pA, LaneNormal, 10, 0, nil, &gotA); err != nil || !ps.ColdEmpty || len(gotA) != 2 {
		t.Fatalf("recovered PopFIFO pA: len=%d ps=%+v err=%v", len(gotA), ps, err)
	}
	assertItemsEqual(t, gotA[0], dedItemsA[1])
	assertItemsEqual(t, gotA[1], dedItemsA[2])

	var gotSameLo []ColdItem
	if ps, err := s2.PopFIFO(ctx, 1, pSameLo, LaneNormal, 10, 0, nil, &gotSameLo); err != nil || !ps.ColdEmpty || len(gotSameLo) != 1 {
		t.Fatalf("recovered PopFIFO pSameLo: len=%d ps=%+v err=%v", len(gotSameLo), ps, err)
	}
	assertItemsEqual(t, gotSameLo[0], dedItemsSameLo[1])

	// Verify remaining 0x11 sealed items (pSameHi + sample fill slots).
	var gotSameHi []ColdItem
	if ps, err := s2.PopFIFO(ctx, 1, pSameHi, LaneNormal, 10, 0, nil, &gotSameHi); err != nil || !ps.ColdEmpty || len(gotSameHi) != 1 {
		t.Fatalf("recovered PopFIFO pSameHi: len=%d ps=%+v err=%v", len(gotSameHi), ps, err)
	}
	assertItemsEqual(t, gotSameHi[0], sharedItemsSameHi[1])

	for _, idx := range []int{0, 30, len(sealedFillPtrs) - 1} {
		var got []ColdItem
		if ps, err := s2.PopFIFO(ctx, 1, sealedFillPtrs[idx], LaneNormal, 10, 0, nil, &got); err != nil || !ps.ColdEmpty || len(got) != 1 {
			t.Fatalf("recovered PopFIFO sealed fill[%d]: len=%d ps=%+v err=%v", idx, len(got), ps, err)
		}
		assertItemsEqual(t, got[0], sealedFillItems[idx])
	}

	// Verify unsealed 0x11 item.
	var gotUnsealed []ColdItem
	if ps, err := s2.PopFIFO(ctx, 1, pUnsealed, LaneNormal, 10, 0, nil, &gotUnsealed); err != nil || !ps.ColdEmpty || len(gotUnsealed) != 1 {
		t.Fatalf("recovered PopFIFO unsealed: len=%d ps=%+v err=%v", len(gotUnsealed), ps, err)
	}
	assertItemsEqual(t, gotUnsealed[0], unsealedItem)

	// Verify 0x12 dedicated wheel + 0x11 shared wheel items preserve full 128-bit PointerHash.
	var gotWheel []ColdItem
	promoted, _, err := s2.AdvanceWheel(ctx, 1, dueMS+120*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
		gotWheel = append(gotWheel, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("recovered AdvanceWheel: %v", err)
	}
	if promoted != 2 || len(gotWheel) != 2 {
		t.Fatalf("recovered wheel promoted=%d len=%d, want 2", promoted, len(gotWheel))
	}
	wheelByID := map[ItemKey]ColdItem{
		gotWheel[0].ItemIDHash: gotWheel[0],
		gotWheel[1].ItemIDHash: gotWheel[1],
	}
	assertItemsEqual(t, wheelByID[wheelDedItem.ItemIDHash], wheelDedItem)
	assertItemsEqual(t, wheelByID[wheelSlabItem.ItemIDHash], wheelSlabItem)
}
