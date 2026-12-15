package coldqueue

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func TestPowerLossCrashLoops(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"DropAll", sim.PowerLossDropAll},
		{"ReorderSubset", sim.PowerLossReorderSubset},
		{"TornPage", sim.PowerLossTornPage},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			for seed := uint64(1); seed <= 5; seed++ {
				runCrashLoopForSeed(t, seed, tc.mode)
			}
		})
	}
}

func runCrashLoopForSeed(t *testing.T, seed uint64, mode sim.PowerLossMode) {
	t.Helper()
	rng := sim.NewRand(seed * 1009)
	fs := sim.NewSimFS(sim.NewRand(seed * 2027))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	ctx := context.Background()

	openStore := func() *ODirectFIFOWheelStore {
		s, err := Open(Options{
			FS:                    fs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		if err != nil {
			t.Fatalf("seed=%d Open: %v", seed, err)
		}
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("seed=%d Recover: %v", seed, err)
		}
		return s
	}

	s := openStore()
	durableExpected := make(map[PointerHash]map[ItemKey]ColdItem) // ptr -> ItemIDHash -> ColdItem
	var lastDurableCkpt string
	var lsn uint64 = 1

	for round := 0; round < 8; round++ {
		ptr := PointerHashFromUint64(uint64(1 + (round % 3)))
		if durableExpected[ptr] == nil {
			durableExpected[ptr] = make(map[ItemKey]ColdItem)
		}

		// 1.  Append a durable batch (flushed via FlushUpTo) covering both 0x11 and 0x10.
		count := 15 + rng.IntN(25)
		batch := make([]ColdItem, count)
		for i := 0; i < count; i++ {
			lsn++
			batch[i] = makeTestItem(lsn, ptr, clk.NowMS()+int64(lsn), clk.NowMS(), lsn, 1500+rng.IntN(2000))
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, batch); err != nil {
			t.Fatalf("seed=%d round=%d AppendFIFO durable: %v", seed, round, err)
		}
		if err := s.FlushUpTo(ctx, 1, lsn); err != nil {
			t.Fatalf("seed=%d round=%d FlushUpTo: %v", seed, round, err)
		}
		for _, it := range batch {
			durableExpected[ptr][it.ItemIDHash] = it
		}

		// 2. Optionally pop a small batch and checkpoint so pop offsets persist durably.
		if round%2 == 1 {
			var popped []ColdItem
			ps, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 7, 0, nil, &popped)
			if err != nil {
				t.Fatalf("seed=%d round=%d PopFIFO: %v", seed, round, err)
			}
			_ = ps
			ckptPayload := fmt.Sprintf("ckpt-seed-%d-round-%d", seed, round)
			if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
				CheckpointLSN:      lsn,
				PersistedCommitLSN: lsn,
				Payload:            []byte(ckptPayload),
			}); err != nil {
				t.Fatalf("seed=%d round=%d WriteCheckpoint: %v", seed, round, err)
			}
			lastDurableCkpt = ckptPayload
			for _, it := range popped {
				delete(durableExpected[ptr], it.ItemIDHash)
			}
		}

		// 3.  Append an UNFLUSHED batch (may trigger un-fdatasynced 0x11 slot writes) then CRASH!
		unflushedCount := 10 + rng.IntN(30)
		unflushed := make([]ColdItem, unflushedCount)
		for i := 0; i < unflushedCount; i++ {
			lsn++
			unflushed[i] = makeTestItem(lsn, ptr, clk.NowMS()+int64(lsn), clk.NowMS(), lsn, 2048)
		}
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, unflushed); err != nil {
			t.Fatalf("seed=%d round=%d AppendFIFO unflushed: %v", seed, round, err)
		}

		// Abrupt power loss (without calling Close)!
		fs.Crash(mode)

		// Reopen and recover after crash.
		s = openStore()

		if lastDurableCkpt != "" {
			ckpt, ok := s.LatestCheckpoint(1)
			if !ok || string(ckpt.Payload) != lastDurableCkpt {
				t.Fatalf("seed=%d round=%d lost durable checkpoint: ok=%v got=%q want=%q", seed, round, ok, string(ckpt.Payload), lastDurableCkpt)
			}
		}
	}

	// Final verification: drain every pointer and assert ALL durable items are present
	// with zero corruption and zero leaks.
	for ptr, wantMap := range durableExpected {
		var drained []ColdItem
		for {
			ps, err := s.PopFIFO(ctx, 1, ptr, LaneNormal, 100, 0, nil, &drained)
			if err != nil {
				t.Fatalf("seed=%d final PopFIFO ptr %d: %v", seed, ptr, err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		gotMap := make(map[ItemKey]ColdItem, len(drained))
		for _, it := range drained {
			if _, dup := gotMap[it.ItemIDHash]; dup {
				t.Fatalf("seed=%d duplicate item %s after recovery", seed, it.ItemIDHash)
			}
			gotMap[it.ItemIDHash] = it
		}
		for idHash, want := range wantMap {
			got, ok := gotMap[idHash]
			if !ok {
				t.Fatalf("seed=%d durable item %s (LSN %d) lost after crash!", seed, idHash, want.EnqueueLSN)
			}
			assertItemsEqual(t, got, want)
		}
	}

	// Only the single durable 0x13 checkpoint block remains live.
	assertQuiescentConservation(t, s, s.Stats().CheckpointBlocks)
	_ = s.Close()
}

func TestBitRotDetectionAcrossAllStructures(t *testing.T) {
	ctx := context.Background()

	// Helper to create a store with a sealed 0x10 block, a sealed 0x11 block, and a 0x13 checkpoint.
	setup := func(t *testing.T) (*sim.SimFS, *sim.SimClock, uint32, uint32, uint32) {
		t.Helper()
		fs := sim.NewSimFS(sim.NewRand(101))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		s, err := Open(Options{
			FS:                    fs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Fill a sealed 0x11 block (62 slots from 62 pointers).
		for p := 1; p <= SharedSlotsPerBlock; p++ {
			it := makeTestItem(uint64(p), PointerHashFromUint64(uint64(p)), clk.NowMS(), clk.NowMS(), uint64(p), 512)
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{it}); err != nil {
				t.Fatalf("AppendFIFO 0x11: %v", err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo 0x11: %v", err)
			}
		}

		// Fill a sealed 0x10 dedicated block (> 4 MiB).
		var big []ColdItem
		for i := 0; i < 1200; i++ {
			big = append(big, makeTestItem(uint64(1000+i), PointerHashFromUint64(9999), clk.NowMS(), clk.NowMS(), uint64(1000+i), 4000))
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(9999), LaneNormal, false, big); err != nil {
			t.Fatalf("AppendFIFO 0x10: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 0x10: %v", err)
		}

		// Write a 0x13 checkpoint block.
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN: 5000,
			Payload:       []byte("important-checkpoint-metadata"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		var sharedID, dedID, ckptID uint32
		s.mu.Lock()
		for id, m := range s.blocks {
			if m.State != BlockStateSealed {
				continue
			}
			switch m.BlockType {
			case BlockTypeFIFOSharedSlab:
				sharedID = id
			case BlockTypeFIFODedicated:
				dedID = id
			case BlockTypeCheckpointMeta:
				ckptID = id
			}
		}
		s.mu.Unlock()
		if sharedID == 0 || dedID == 0 || ckptID == 0 {
			t.Fatalf("missing sealed blocks: shared=%d ded=%d ckpt=%d", sharedID, dedID, ckptID)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return fs, clk, sharedID, dedID, ckptID
	}

	t.Run("Page0BitRot", func(t *testing.T) {
		fs, clk, _, dedID, _ := setup(t)
		fs.InjectBitRot(blockFileName(dedID), 12, 0x01)
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData on Page 0 bit-rot, got %v", err)
		}
	})

	t.Run("SealFooterBitRot", func(t *testing.T) {
		fs, clk, _, dedID, _ := setup(t)
		fs.InjectBitRot(blockFileName(dedID), int64(SealFooterPageIdx)*PageSize+20, 0x80)
		// Verify decodeSealFooterPage directly rejects the flipped bit with ErrCorruptData.
		f, err := fs.Open(blockFileName(dedID))
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		var page0, page1023 [PageSize]byte
		if _, err := f.Pread(page0[:], 0); err != nil {
			t.Fatalf("Pread page0: %v", err)
		}
		hdr, err := decodeBlockHeaderPage(page0[:])
		if err != nil {
			t.Fatalf("decodeBlockHeaderPage: %v", err)
		}
		if _, err := f.Pread(page1023[:], int64(SealFooterPageIdx)*PageSize); err != nil {
			t.Fatalf("Pread page1023: %v", err)
		}
		_ = f.Close()
		if _, err := decodeSealFooterPage(page1023[:], hdr.BlockEpoch); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData from decodeSealFooterPage on bit-rot, got %v", err)
		}
		// Recover must safely fall back to forward-scanning CRC32C-verified Pages 1..1022
		// (handles torn Page-1023 writes after data pages were already Fdatasynced).
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover fallback on corrupted/torn seal footer failed: %v", err)
		}
		var dst []ColdItem
		for {
			ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(9999), LaneNormal, 500, 0, nil, &dst)
			if err != nil {
				t.Fatalf("PopFIFO after seal-footer fallback: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(dst) != 1200 {
			t.Fatalf("recovered %d items from 0x10 fallback, want 1200", len(dst))
		}
	})

	t.Run("SlotDirectoryBitRot", func(t *testing.T) {
		fs, clk, sharedID, _, _ := setup(t)
		fs.InjectBitRot(blockFileName(sharedID), int64(SlotDirStartPageIdx)*PageSize+30, 0x40)
		// Verify decodeSlotDirPage directly rejects the flipped bit with ErrCorruptData.
		f, err := fs.Open(blockFileName(sharedID))
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		var page0 [PageSize]byte
		var slotDir [SlotDirSize]byte
		if _, err := f.Pread(page0[:], 0); err != nil {
			t.Fatalf("Pread page0: %v", err)
		}
		hdr, err := decodeBlockHeaderPage(page0[:])
		if err != nil {
			t.Fatalf("decodeBlockHeaderPage: %v", err)
		}
		if _, err := f.Pread(slotDir[:], int64(SlotDirStartPageIdx)*PageSize); err != nil {
			t.Fatalf("Pread slotDir: %v", err)
		}
		_ = f.Close()
		if _, _, err := decodeSlotDirPage(slotDir[:], hdr.BlockEpoch); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData from decodeSlotDirPage on bit-rot, got %v", err)
		}
		// Recover must safely fall back to forward-scanning CRC32C-verified Slots 0..61.
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover fallback on corrupted/torn slot dir failed: %v", err)
		}
		for p := 1; p <= SharedSlotsPerBlock; p++ {
			var dst []ColdItem
			if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst); err != nil {
				t.Fatalf("PopFIFO ptr %d after slot-dir fallback: %v", p, err)
			}
			if len(dst) != 1 {
				t.Fatalf("ptr %d recovered %d items, want 1", p, len(dst))
			}
		}
	})

	t.Run("DataPageBitRot", func(t *testing.T) {
		fs, clk, _, dedID, _ := setup(t)
		// Flip a bit in Page 1 payload of the sealed 0x10 block.
		fs.InjectBitRot(blockFileName(dedID), PageSize+100, 0x04)
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		var dst []ColdItem
		for {
			ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(9999), LaneNormal, 100, 0, nil, &dst)
			if errors.Is(err, ErrCorruptData) {
				return // Detected!
			}
			if err != nil {
				t.Fatalf("unexpected non-corrupt error: %v", err)
			}
			if ps.ColdEmpty {
				t.Fatalf("failed to detect bit-rot on 0x10 data page")
			}
		}
	})

	t.Run("SharedSlotBitRot", func(t *testing.T) {
		fs, clk, sharedID, _, _ := setup(t)
		// Flip a bit in Slot 0 of the sealed 0x11 block.
		fs.InjectBitRot(blockFileName(sharedID), PageSize+200, 0x10)
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 10, 0, nil, &dst); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData on 0x11 slot bit-rot, got %v", err)
		}
	})

	t.Run("CheckpointPayloadBitRot", func(t *testing.T) {
		fs, clk, _, _, ckptID := setup(t)
		fs.InjectBitRot(blockFileName(ckptID), PageSize+20, 0x02)
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData on 0x13 checkpoint payload bit-rot, got %v", err)
		}
	})

	t.Run("CheckpointCommitFooterBitRot", func(t *testing.T) {
		fs, clk, _, _, ckptID := setup(t)
		fs.InjectBitRot(blockFileName(ckptID), int64(SealFooterPageIdx)*PageSize+12, 0x08)
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); !errors.Is(err, ErrCorruptData) {
			t.Fatalf("expected ErrCorruptData on 0x13 commit footer bit-rot, got %v", err)
		}
	})
}

func TestEIO_ENOSPC_AndFsyncgateRetrySafety(t *testing.T) {
	ctx := context.Background()

	// 1. Fsyncgate safety: InjectSyncError on FlushUpTo, retry FlushUpTo, then Crash(PowerLossDropAll)!
	// Data MUST survive because retry re-dirtied the unsynced 0x11 slots before Fdatasync!
	t.Run("FsyncgateRetrySurvivesCrash", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(301))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		item1 := makeTestItem(1, PointerHashFromUint64(55), clk.NowMS(), clk.NowMS(), 1, 512)
		item2 := makeTestItem(2, PointerHashFromUint64(55), clk.NowMS()+1, clk.NowMS(), 2, 512)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(55), LaneNormal, false, []ColdItem{item1}); err != nil {
			t.Fatalf("AppendFIFO 1: %v", err)
		}
		// Flush once so the 0x11 block is already allocated & durable.
		if err := s.FlushUpTo(ctx, 1, 1); err != nil {
			t.Fatalf("FlushUpTo 1: %v", err)
		}

		// Append item2 and inject a single Fdatasync error (Linux fsyncgate clears pending dirty pages!).
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(55), LaneNormal, false, []ColdItem{item2}); err != nil {
			t.Fatalf("AppendFIFO 2: %v", err)
		}
		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		if err := s.FlushUpTo(ctx, 1, 2); !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected ErrInjectedIO on FlushUpTo 2, got %v", err)
		}

		// Retry FlushUpTo — MUST re-dirty the unsynced slot before calling Fdatasync!
		if err := s.FlushUpTo(ctx, 1, 2); err != nil {
			t.Fatalf("retry FlushUpTo 2 failed: %v", err)
		}

		// Power loss! Both item1 and item2 MUST survive!
		fs.Crash(sim.PowerLossDropAll)

		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		var dst []ColdItem
		if _, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(55), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if len(dst) != 2 {
			t.Fatalf("fsyncgate data loss! recovered %d items, want 2", len(dst))
		}
		assertItemsEqual(t, dst[0], item1)
		assertItemsEqual(t, dst[1], item2)
	})

	// 2. ENOSPC & EIO injection recovery.
	t.Run("ENOSPCAndReadWriteEIO", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(302))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()

		// Inject ENOSPC via capacity limit (too small for even one 64 KiB slot).
		fs.SetCapacityLimit(8192)
		it := makeTestItem(1, PointerHashFromUint64(66), clk.NowMS(), clk.NowMS(), 1, 512)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(66), LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO RAM: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, 1); !errors.Is(err, sim.ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace on FlushUpTo, got %v", err)
		}

		// Lift capacity limit and retry FlushUpTo -> must succeed cleanly!
		fs.SetCapacityLimit(0)
		if err := s.FlushUpTo(ctx, 1, 1); err != nil {
			t.Fatalf("FlushUpTo after lifting ENOSPC: %v", err)
		}

		// Inject read EIO on PopFIFO -> returns error without corrupting or dropping the item!
		fs.InjectReadError(sim.ErrInjectedIO, 1)
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(66), LaneNormal, 10, 0, nil, &dst); !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected ErrInjectedIO on PopFIFO, got %v", err)
		}
		// Retry PopFIFO -> succeeds and drains the exact item!
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(66), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("retry PopFIFO failed: %v", err)
		}
		if len(dst) != 1 {
			t.Fatalf("got %d items, want 1", len(dst))
		}
		assertItemsEqual(t, dst[0], it)
		assertQuiescentConservation(t, s, 0)
	})
}

func TestInstallMarkerDoubleCrash(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(404))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// Step 1: Open, write some data, then WriteInstallMarker and CRASH #1.
	s1, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if _, err := s1.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{makeTestItem(1, PointerHashFromUint64(1), clk.NowMS(), clk.NowMS(), 1, 512)}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s1.FlushUpTo(ctx, 1, 1); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if err := s1.WriteInstallMarker(); err != nil {
		t.Fatalf("WriteInstallMarker: %v", err)
	}
	if !s1.NeedsCatchup() || !s1.HasInstallMarker() {
		t.Fatalf("expected NeedsCatchup && HasInstallMarker immediately after WriteInstallMarker")
	}

	fs.Crash(sim.PowerLossDropAll)

	// Step 2: Reopen after CRASH #1 -> MUST see NeedsCatchup == true, Recover returns ErrNeedsCatchup!
	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if !s2.NeedsCatchup() || !s2.HasInstallMarker() {
		t.Fatalf("after crash #1: NeedsCatchup=%v HasInstallMarker=%v, want true/true", s2.NeedsCatchup(), s2.HasInstallMarker())
	}
	if err := s2.Recover(ctx); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("Recover after crash #1: got %v, want ErrNeedsCatchup", err)
	}
	if _, err := s2.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{makeTestItem(2, PointerHashFromUint64(1), clk.NowMS(), clk.NowMS(), 2, 128)}); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("AppendFIFO while NeedsCatchup: got %v, want ErrNeedsCatchup", err)
	}

	// Start WipeForInstall, write partial file, then CRASH #2!
	if err := s2.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if err := s2.WriteSnapshotChunk("qblk-000001.dat", 0, make([]byte, PageSize)); err != nil {
		t.Fatalf("WriteSnapshotChunk partial: %v", err)
	}
	fs.Crash(sim.PowerLossTornPage)

	// Step 3: Reopen after CRASH #2 -> STILL NeedsCatchup == true!
	s3, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 3: %v", err)
	}
	defer s3.Close()
	if !s3.NeedsCatchup() || !s3.HasInstallMarker() {
		t.Fatalf("after crash #2: NeedsCatchup=%v HasInstallMarker=%v, want true/true", s3.NeedsCatchup(), s3.HasInstallMarker())
	}

	// AbortSnapshotInstall must keep NeedsCatchup == true.
	if err := s3.AbortSnapshotInstall(); err != nil {
		t.Fatalf("AbortSnapshotInstall: %v", err)
	}
	if !s3.NeedsCatchup() || !s3.HasInstallMarker() {
		t.Fatalf("after AbortSnapshotInstall: NeedsCatchup=%v HasInstallMarker=%v, want true/true", s3.NeedsCatchup(), s3.HasInstallMarker())
	}

	// Step 4: Complete clean snapshot install from a healthy sender -> healthy again!
	sender, _, _ := openTestStore(t, 405, nil)
	wantItem := makeTestItem(77, PointerHashFromUint64(88), clk.NowMS(), clk.NowMS(), 77, 512)
	if _, err := sender.AppendFIFO(1, PointerHashFromUint64(88), LaneNormal, false, []ColdItem{wantItem}); err != nil {
		t.Fatalf("sender AppendFIFO: %v", err)
	}
	pinID, _, files, unpin, err := sender.PinSnapshotWithHandle(77)
	if err != nil {
		t.Fatalf("sender PinSnapshotWithHandle: %v", err)
	}
	defer unpin()

	if err := s3.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall final: %v", err)
	}
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		for off := int64(0); off < sf.Size; {
			n, rerr := sender.ReadSnapshotChunkForPin(pinID, sf.Name, off, buf)
			if rerr != nil {
				t.Fatalf("ReadSnapshotChunkForPin: %v", rerr)
			}
			if err := s3.WriteSnapshotChunk(sf.Name, off, buf[:n]); err != nil {
				t.Fatalf("WriteSnapshotChunk: %v", err)
			}
			off += int64(n)
		}
		if err := s3.FinalizeSnapshotFile(sf.Name, sf.Checksum); err != nil {
			t.Fatalf("FinalizeSnapshotFile: %v", err)
		}
	}
	if err := s3.ResetFromSnapshot(ctx); err != nil {
		t.Fatalf("ResetFromSnapshot: %v", err)
	}
	if s3.NeedsCatchup() || s3.HasInstallMarker() {
		t.Fatalf("after ResetFromSnapshot: NeedsCatchup=%v HasInstallMarker=%v, want false/false", s3.NeedsCatchup(), s3.HasInstallMarker())
	}

	var drained []ColdItem
	if _, err := s3.PopFIFO(ctx, 1, PointerHashFromUint64(88), LaneNormal, 10, 0, nil, &drained); err != nil {
		t.Fatalf("PopFIFO after recovery: %v", err)
	}
	if len(drained) != 1 {
		t.Fatalf("drained=%d, want 1", len(drained))
	}
	assertItemsEqual(t, drained[0], wantItem)
}

type simCrashSentinel struct{}

func runWithCrashTrap(fn func()) (crashed bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(simCrashSentinel); ok {
				crashed = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

func TestCrashAfterDestructivePopBeforeDurableReplacement(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, withPriorCheckpoint bool) {
		fs := sim.NewSimFS(sim.NewRand(501))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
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

		if withPriorCheckpoint {
			// Establish checkpoint seq=1 BEFORE writing the new block we are about to pop,
			// proving blocks created AFTER a prior checkpoint are also protected!
			if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
				CheckpointLSN:      1,
				PersistedCommitLSN: 1,
				Payload:            []byte("prior-ckpt"),
			}); err != nil {
				t.Fatalf("WriteCheckpoint prior: %v", err)
			}
		}

		// Fill a full 0x11 shared block AND promote to a 0x10 dedicated block, then FlushUpTo.
		const n = 120
		items := make([]ColdItem, n)
		for i := 0; i < n; i++ {
			lsn := uint64(10 + i)
			items[i] = makeTestItem(lsn, PointerHashFromUint64(777), now+int64(i), now, lsn, 2048)
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(777), LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Crash SimFS (PowerLossDropAll) right after a drained block is retired in PopFIFO,
		// BEFORE any superseding 0x13 WriteCheckpoint commits!
		hookHit := false
		sim.SetPointHook(func(point string) {
			if point == "coldqueue.pop.after_retire" && !hookHit {
				hookHit = true
				fs.Crash(sim.PowerLossDropAll)
				panic(simCrashSentinel{})
			}
		})
		defer sim.SetPointHook(nil)

		crashed := runWithCrashTrap(func() {
			var popped []ColdItem
			for {
				ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(777), LaneNormal, n, 0, nil, &popped)
				if err != nil {
					t.Fatalf("PopFIFO: %v", err)
				}
				if ps.ColdEmpty {
					break
				}
			}
		})
		sim.SetPointHook(nil)
		if !hookHit || !crashed {
			t.Fatalf("expected crash at coldqueue.pop.after_retire: hookHit=%v crashed=%v", hookHit, crashed)
		}

		// Reopen and Recover: ALL n items (including the drained block!) MUST survive on disk!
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

		var recovered []ColdItem
		for {
			ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(777), LaneNormal, 50, 0, nil, &recovered)
			if err != nil {
				t.Fatalf("PopFIFO after crash: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(recovered) != n {
			t.Fatalf("data loss after destructive pop crash! recovered=%d, want %d", len(recovered), n)
		}
		for i := range items {
			assertItemsEqual(t, recovered[i], items[i])
		}

		// Now commit a superseding 0x13 checkpoint and verify deferred blocks are cleanly recycled!
		if err := s2.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      uint64(10 + n),
			PersistedCommitLSN: uint64(10 + n),
			Payload:            []byte("post-drain-ckpt"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint post-drain: %v", err)
		}
		assertQuiescentConservation(t, s2, 1)
		if s2.Stats().BlocksFreed == 0 {
			t.Fatalf("expected deferred blocks to be physically recycled after superseding WriteCheckpoint")
		}
	}

	t.Run("NoPriorCheckpoint", func(t *testing.T) { runCase(t, false) })
	t.Run("WithPriorCheckpoint", func(t *testing.T) { runCase(t, true) })
}

func TestCrashBeforeDefragRecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("SharedBlock0x11", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(601))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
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

		// Fill a sealed 0x11 block (62 pointers), drop 55, checkpoint the drops, advance clock >= 60s.
		wantItems := make(map[PointerHash]ColdItem)
		for p := 1; p <= SharedSlotsPerBlock; p++ {
			it := makeTestItem(uint64(p), PointerHashFromUint64(uint64(p)), now+int64(p), now, uint64(p), 512)
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{it}); err != nil {
				t.Fatalf("AppendFIFO ptr %d: %v", p, err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo ptr %d: %v", p, err)
			}
			if p > 55 {
				wantItems[PointerHashFromUint64(uint64(p))] = it
			}
		}
		for p := 1; p <= 55; p++ {
			if _, err := s.DropPointerFIFO(1, PointerHashFromUint64(uint64(p)), math.MaxUint64); err != nil {
				t.Fatalf("DropPointerFIFO ptr %d: %v", p, err)
			}
		}
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      SharedSlotsPerBlock,
			PersistedCommitLSN: SharedSlotsPerBlock,
			Payload:            []byte("pre-defrag-0x11"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		clk.Advance(65 * time.Second)

		// Crash right after DefragStep writes destination and BEFORE retiring source!
		hookHit := false
		sim.SetPointHook(func(point string) {
			if point == "coldqueue.defrag.before_recycle" && !hookHit {
				hookHit = true
				fs.Crash(sim.PowerLossDropAll)
				panic(simCrashSentinel{})
			}
		})
		defer sim.SetPointHook(nil)

		crashed := runWithCrashTrap(func() {
			_, _ = s.DefragStep(ctx, clk.NowMS(), nil)
		})
		sim.SetPointHook(nil)
		if !hookHit || !crashed {
			t.Fatalf("expected crash at coldqueue.defrag.before_recycle: hookHit=%v crashed=%v", hookHit, crashed)
		}

		// Reopen & Recover: dedupRecoveredSegsLocked keeps destination, recycles source, 0 dupes, 0 loss!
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

		for p := 1; p <= SharedSlotsPerBlock; p++ {
			var dst []ColdItem
			if _, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst); err != nil {
				t.Fatalf("PopFIFO ptr %d: %v", p, err)
			}
			want, shouldExist := wantItems[PointerHashFromUint64(uint64(p))]
			if !shouldExist {
				if len(dst) != 0 {
					t.Fatalf("dropped ptr %d resurrected with %d items", p, len(dst))
				}
				continue
			}
			if len(dst) != 1 {
				t.Fatalf("surviving ptr %d got %d items, want 1", p, len(dst))
			}
			assertItemsEqual(t, dst[0], want)
		}
		assertQuiescentConservation(t, s2, 1)
	})

	t.Run("DedicatedBlock0x10", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(602))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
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

		const totalDed = 1200
		dedItems := make([]ColdItem, totalDed)
		for i := 0; i < totalDed; i++ {
			lsn := uint64(1000 + i)
			dedItems[i] = makeTestItem(lsn, PointerHashFromUint64(999), now+int64(i), now, lsn, 4000)
		}
		hints, err := s.AppendFIFO(1, PointerHashFromUint64(999), LaneNormal, false, dedItems)
		if err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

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
			t.Fatalf("expected sealed 0x10 block")
		}

		canceled := make(map[ItemKey]bool)
		for i, h := range hints {
			if h.Valid && h.BlockID == targetBlock && i%20 != 0 {
				canceled[dedItems[i].ItemIDHash] = true
			}
		}
		isDead := func(it *ColdItem) bool {
			return canceled[it.ItemIDHash]
		}

		hookHit := false
		sim.SetPointHook(func(point string) {
			if point == "coldqueue.defrag.before_recycle" && !hookHit {
				hookHit = true
				fs.Crash(sim.PowerLossDropAll)
				panic(simCrashSentinel{})
			}
		})
		defer sim.SetPointHook(nil)

		crashed := runWithCrashTrap(func() {
			_, _ = s.DefragStepItems(ctx, DefragOptions{
				NowMS:      clk.NowMS(),
				MaxDeadLSN: math.MaxUint64,
			}, isDead)
		})
		sim.SetPointHook(nil)
		if !hookHit || !crashed {
			t.Fatalf("expected crash at coldqueue.defrag.before_recycle: hookHit=%v crashed=%v", hookHit, crashed)
		}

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

		var popped []ColdItem
		for {
			ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(999), LaneNormal, 500, 0, isDead, &popped)
			if err != nil {
				t.Fatalf("PopFIFO after defrag crash: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		var want []ColdItem
		for _, it := range dedItems {
			if !canceled[it.ItemIDHash] {
				want = append(want, it)
			}
		}
		if len(popped) != len(want) {
			t.Fatalf("popped=%d, want %d", len(popped), len(want))
		}
		for i := range want {
			assertItemsEqual(t, popped[i], want[i])
		}
		assertQuiescentConservation(t, s2, 0)
	})
}

func TestMultiBlockCheckpointAndCrashFallback(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(701))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// Build payload1 > 5 MiB (spans 2 x 0x13 blocks).
	payload1 := make([]byte, 5*1024*1024+123456)
	for i := range payload1 {
		payload1[i] = byte((i*31 + 7) & 0xFF)
	}
	// Build payload2 > 6 MiB (spans 2 x 0x13 blocks with different content).
	payload2 := make([]byte, 6*1024*1024+54321)
	for i := range payload2 {
		payload2[i] = byte((i*17 + 131) & 0xFF)
	}

	// Step 1: Write first > 5 MiB multi-block checkpoint cleanly.
	s1, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 1: %v", err)
	}
	if err := s1.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      100,
		PersistedCommitLSN: 100,
		Payload:            payload1,
	}); err != nil {
		t.Fatalf("WriteCheckpoint 1 (>5 MiB): %v", err)
	}
	if st := s1.Stats(); st.CheckpointBlocks != 2 || st.LiveBlocks != 2 {
		t.Fatalf("after ckpt1: want CheckpointBlocks=2 LiveBlocks=2, got %+v", st)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}

	// Step 2: Reopen & Recover -> verify exact > 5 MiB payload1 restored!
	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 2: %v", err)
	}
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover 2: %v", err)
	}
	got1, ok := s2.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("missing checkpoint 1 after recovery")
	}
	if got1.CheckpointLSN != 100 || got1.PersistedCommitLSN != 100 || !bytes.Equal(got1.Payload, payload1) {
		t.Fatalf("checkpoint 1 mismatch after recovery: lsn=%d/%d payloadLen=%d", got1.CheckpointLSN, got1.PersistedCommitLSN, len(got1.Payload))
	}
	assertQuiescentConservation(t, s2, 2)

	// Step 3: Start second > 6 MiB checkpoint and crash right before Page-1023 commit footer!
	hookHit := false
	sim.SetPointHook(func(point string) {
		if point == "coldqueue.checkpoint.before_commit_footer" && !hookHit {
			hookHit = true
			fs.Crash(sim.PowerLossDropAll)
			panic(simCrashSentinel{})
		}
	})
	defer sim.SetPointHook(nil)

	crashed := runWithCrashTrap(func() {
		_ = s2.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      200,
			PersistedCommitLSN: 200,
			Payload:            payload2,
		})
	})
	sim.SetPointHook(nil)
	if !hookHit || !crashed {
		t.Fatalf("expected crash at coldqueue.checkpoint.before_commit_footer: hookHit=%v crashed=%v", hookHit, crashed)
	}

	// Step 4: Reopen & Recover -> MUST fall back cleanly to first > 5 MiB checkpoint
	// with zero corruption and zero leaked blocks (uncommitted ckpt2 chunks recycled)!
	s3, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open 3: %v", err)
	}
	defer s3.Close()
	if err := s3.Recover(ctx); err != nil {
		t.Fatalf("Recover 3 after mid-checkpoint crash: %v", err)
	}
	gotFallback, ok := s3.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("missing fallback checkpoint 1 after crash")
	}
	if gotFallback.CheckpointLSN != 100 || gotFallback.PersistedCommitLSN != 100 || !bytes.Equal(gotFallback.Payload, payload1) {
		t.Fatalf("fallback checkpoint mismatch: lsn=%d/%d payloadLen=%d", gotFallback.CheckpointLSN, gotFallback.PersistedCommitLSN, len(gotFallback.Payload))
	}
	if st := s3.Stats(); st.CheckpointBlocks != 2 || st.LiveBlocks != 2 {
		t.Fatalf("after fallback recovery: want CheckpointBlocks=2 LiveBlocks=2 (zero leaks), got %+v", st)
	}
	assertQuiescentConservation(t, s3, 2)

	// Step 5: Writing a clean multi-block checkpoint now rotates cleanly with zero leaks.
	if err := s3.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      200,
		PersistedCommitLSN: 200,
		Payload:            payload2,
	}); err != nil {
		t.Fatalf("WriteCheckpoint 2 clean: %v", err)
	}
	got2, ok := s3.LatestCheckpoint(1)
	if !ok || got2.CheckpointLSN != 200 || !bytes.Equal(got2.Payload, payload2) {
		t.Fatalf("clean multi-block rotation mismatch")
	}
	assertQuiescentConservation(t, s3, 2)
}

// blockingSyncFS wraps a *sim.SimFS to pause a single Fdatasync or SyncDir call
// deterministically so tests can prove concurrent coldqueue ops do not block on s.mu.
type blockingSyncFS struct {
	*sim.SimFS

	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func newBlockingSyncFS(base *sim.SimFS) *blockingSyncFS {
	return &blockingSyncFS{SimFS: base}
}

func (b *blockingSyncFS) armNextSync() (entered <-chan struct{}, release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ent := make(chan struct{})
	rel := make(chan struct{})
	b.armed = true
	b.entered = ent
	b.release = rel
	var once sync.Once
	return ent, func() {
		once.Do(func() { close(rel) })
	}
}

func (b *blockingSyncFS) maybeBlockSync() {
	b.mu.Lock()
	if !b.armed {
		b.mu.Unlock()
		return
	}
	b.armed = false
	ent := b.entered
	rel := b.release
	b.mu.Unlock()

	close(ent)
	<-rel
}

func (b *blockingSyncFS) Open(name string) (sys.File, error) {
	f, err := b.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingSyncFile{File: f, parent: b}, nil
}

func (b *blockingSyncFS) SyncDir() error {
	b.maybeBlockSync()
	return b.SimFS.SyncDir()
}

type blockingSyncFile struct {
	sys.File
	parent *blockingSyncFS
}

func (f *blockingSyncFile) Fdatasync() error {
	f.parent.maybeBlockSync()
	return f.File.Fdatasync()
}

// TestColdStoreSlowFsyncDoesNotBlockConcurrentOps proves that slow disk syncs
// in allocateBlock, PinSnapshotWithHandle, and recycleBlock do NOT lock s.mu,
// allowing concurrent reads and status queries to complete immediately.
func TestColdStoreSlowFsyncDoesNotBlockConcurrentOps(t *testing.T) {
	ctx := context.Background()

	runConcurrentReadCheck := func(t *testing.T, st *ODirectFIFOWheelStore, checkFn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- checkFn()
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("concurrent read/status op failed: %v", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("concurrent read/status op blocked on s.mu while another goroutine was in disk sync!")
		}
	}

	t.Run("AllocateBlockSlowFsync", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		bfs := newBlockingSyncFS(sim.NewSimFS(sim.NewRand(301)))
		bfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: bfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Put a small item in pointer 1's RAM staging slab (no disk I/O).
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{{
			ItemIDHash: ItemKeyFromUint64(1), PointerHash: PointerHashFromUint64(1), AtMS: clk.NowMS(), EnqueueLSN: 1, Payload: []byte("small"),
		}}); err != nil {
			t.Fatalf("AppendFIFO ptr=1: %v", err)
		}

		// Arm slow sync for allocateBlockLocked (triggered by large 128 KiB item on ptr=2).
		entered, release := bfs.armNextSync()
		defer release()

		var allocDone atomic.Bool
		allocErr := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, PointerHashFromUint64(2), LaneNormal, false, []ColdItem{{
				ItemIDHash: ItemKeyFromUint64(2), PointerHash: PointerHashFromUint64(2), AtMS: clk.NowMS(), EnqueueLSN: 2, Payload: make([]byte, 128<<10),
			}})
			allocDone.Store(true)
			allocErr <- err
		}()

		<-entered
		if allocDone.Load() {
			t.Fatal("expected allocateBlock goroutine to be blocked in sync")
		}

		runConcurrentReadCheck(t, st, func() error {
			_ = st.Stats()
			if wm := st.ColdWatermarkMS(0, PointerHashFromUint64(1), LaneNormal); wm == EmptyWatermarkMS {
				t.Errorf("expected non-empty watermark for ptr=1")
			}
			var out []ColdItem
			ps, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(1), LaneNormal, 1, 0, nil, &out)
			if err != nil {
				return err
			}
			if ps.ItemsPopped != 1 || len(out) != 1 || out[0].ItemIDHash != ItemKeyFromUint64(1) {
				t.Errorf("expected ptr=1 item popped while ptr=2 blocked in sync, got %d", ps.ItemsPopped)
			}
			return nil
		})

		release()
		if err := <-allocErr; err != nil {
			t.Fatalf("AppendFIFO ptr=2 failed: %v", err)
		}
	})

	t.Run("PinSnapshotSlowFsync", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		bfs := newBlockingSyncFS(sim.NewSimFS(sim.NewRand(302)))
		bfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: bfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Seed one staging slab and one open dedicated buffer with dirty pages.
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{{
			ItemIDHash: ItemKeyFromUint64(10), PointerHash: PointerHashFromUint64(10), AtMS: clk.NowMS(), EnqueueLSN: 10, Payload: []byte("slab-item"),
		}}); err != nil {
			t.Fatalf("AppendFIFO ptr=10: %v", err)
		}
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{{
			ItemIDHash: ItemKeyFromUint64(20), PointerHash: PointerHashFromUint64(20), AtMS: clk.NowMS(), EnqueueLSN: 20, Payload: make([]byte, 128<<10),
		}}); err != nil {
			t.Fatalf("AppendFIFO ptr=20: %v", err)
		}

		entered, release := bfs.armNextSync()
		defer release()

		type pinRes struct {
			files []SnapshotFile
			unpin func()
			err   error
		}
		pinCh := make(chan pinRes, 1)
		go func() {
			_, _, files, unpin, err := st.PinSnapshotWithHandle(0)
			pinCh <- pinRes{files: files, unpin: unpin, err: err}
		}()

		<-entered

		runConcurrentReadCheck(t, st, func() error {
			_ = st.Stats()
			_ = st.MaxPersistedLSN()
			_ = st.ColdWatermarkMS(0, PointerHashFromUint64(20), LaneNormal)
			return nil
		})

		release()
		res := <-pinCh
		if res.err != nil {
			t.Fatalf("PinSnapshotWithHandle failed: %v", res.err)
		}
		if len(res.files) == 0 {
			t.Fatal("expected non-empty snapshot files")
		}
		res.unpin()
	})

	t.Run("RecycleBlockSlowFsync", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		bfs := newBlockingSyncFS(sim.NewSimFS(sim.NewRand(303)))
		bfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: bfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Create a dedicated block, pin it via snapshot, pop it, write a superseding checkpoint
		// so only the snapshot pin prevents recycling; then unpin() triggers recycleBlockLocked!
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(30), LaneNormal, false, []ColdItem{{
			ItemIDHash: ItemKeyFromUint64(30), PointerHash: PointerHashFromUint64(30), AtMS: clk.NowMS(), EnqueueLSN: 30, Payload: make([]byte, 128<<10),
		}}); err != nil {
			t.Fatalf("AppendFIFO ptr=30: %v", err)
		}
		_, _, _, unpin, err := st.PinSnapshotWithHandle(0)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		var out []ColdItem
		if _, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(30), LaneNormal, 10, 0, nil, &out); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if err := st.WriteCheckpoint(ctx, 0, CheckpointData{CheckpointLSN: 30, PersistedCommitLSN: 30}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		// Also keep an item on ptr=31 so concurrent read has real data.
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(31), LaneNormal, false, []ColdItem{{
			ItemIDHash: ItemKeyFromUint64(31), PointerHash: PointerHashFromUint64(31), AtMS: clk.NowMS(), EnqueueLSN: 31, Payload: []byte("live"),
		}}); err != nil {
			t.Fatalf("AppendFIFO ptr=31: %v", err)
		}

		entered, release := bfs.armNextSync()
		defer release()

		unpinDone := make(chan struct{})
		go func() {
			unpin()
			close(unpinDone)
		}()

		<-entered

		runConcurrentReadCheck(t, st, func() error {
			_ = st.Stats()
			if wm := st.ColdWatermarkMS(0, PointerHashFromUint64(31), LaneNormal); wm == EmptyWatermarkMS {
				t.Errorf("expected live watermark on ptr=31 during recycle")
			}
			return nil
		})

		release()
		<-unpinDone
	})
}
