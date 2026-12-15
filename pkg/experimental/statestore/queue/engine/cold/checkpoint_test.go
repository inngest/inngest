package coldqueue

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestWriteCheckpointUpdatesPinsBeforeFreeingOldCkpt verifies that
// WriteCheckpoint MUST update CkptPinnedSeq on live data blocks BEFORE calling
// freeBlockLocked on old 0x13 blocks (which unlocks s.mu to recycle them).
// Draining a live data block while the old 0x13 block is mid-recycle MUST NOT
// prematurely physically recycle that data block.
func TestWriteCheckpointUpdatesPinsBeforeFreeingOldCkpt(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9011)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := clk.NowMS()
	hints, err := st.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{
		makeTestItem(1, PointerHashFromUint64(10), now+1, now, 1, 70<<10),
	})
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	dataBlockID := hints[0].BlockID
	if err := st.FlushUpTo(ctx, 1, 1); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Checkpoint #1 (seq = 1).
	if err := st.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 1,
		Payload:            []byte("ckpt-1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint #1: %v", err)
	}

	st.mu.Lock()
	oldCkptIDs := append([]uint32(nil), st.ckptBlocks[1]...)
	if len(oldCkptIDs) != 1 {
		st.mu.Unlock()
		t.Fatalf("expected 1 checkpoint block, got %v", oldCkptIDs)
	}
	oldCkptFile := blockFileName(oldCkptIDs[0])
	st.mu.Unlock()

	// Pause checkpoint #2 right inside recycleBlockLocked(oldCkptBlock)'s Fdatasync!
	recycleEntered := make(chan struct{})
	recycleRelease := make(chan struct{})
	var hookedOnce atomic.Bool
	hfs.mu.Lock()
	hfs.onFdatasync = func(name string) error {
		if name == oldCkptFile && hookedOnce.CompareAndSwap(false, true) {
			close(recycleEntered)
			<-recycleRelease
		}
		return nil
	}
	hfs.mu.Unlock()

	ckpt2Err := make(chan error, 1)
	go func() {
		ckpt2Err <- st.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      2,
			PersistedCommitLSN: 2,
			Payload:            []byte("ckpt-2"),
		})
	}()

	select {
	case <-recycleEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for old 0x13 recycle Fdatasync")
	}

	// While old 0x13 block is mid-recycle off s.mu:
	// 1) s.ckptSeq[1] == 2 AND dataBlockID.CkptPinnedSeq MUST ALREADY BE 2!
	st.mu.Lock()
	curSeq := st.ckptSeq[1]
	dataPinSeq := st.blocks[dataBlockID].CkptPinnedSeq
	st.mu.Unlock()
	if curSeq != 2 || dataPinSeq != 2 {
		close(recycleRelease)
		t.Fatalf("during old 0x13 recycle: ckptSeq=%d dataBlock.CkptPinnedSeq=%d; want both 2", curSeq, dataPinSeq)
	}

	// 2) Drain dataBlockID right now via PopFIFO: it MUST stay PendingRecycle (pinned by seq 2)!
	var out []ColdItem
	if _, err := st.PopFIFO(ctx, 1, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &out); err != nil || len(out) != 1 {
		close(recycleRelease)
		t.Fatalf("PopFIFO during old 0x13 recycle: len=%d err=%v", len(out), err)
	}
	st.mu.Lock()
	dataState := st.blocks[dataBlockID].State
	st.mu.Unlock()
	if dataState != BlockStatePendingRecycle {
		close(recycleRelease)
		t.Fatalf("dataBlock %d state = %v after drain during old 0x13 recycle; want BlockStatePendingRecycle", dataBlockID, dataState)
	}

	close(recycleRelease)
	if err := <-ckpt2Err; err != nil {
		t.Fatalf("WriteCheckpoint #2 failed: %v", err)
	}

	// Even after WriteCheckpoint #2 finishes, dataBlockID must remain PendingRecycle until ckpt #3!
	st.mu.Lock()
	dataStateAfter := st.blocks[dataBlockID].State
	oldCkptState := st.blocks[oldCkptIDs[0]].State
	st.mu.Unlock()
	if dataStateAfter != BlockStatePendingRecycle {
		t.Fatalf("dataBlock %d state = %v after ckpt #2; want BlockStatePendingRecycle", dataBlockID, dataStateAfter)
	}
	if oldCkptState != BlockStateFree {
		t.Fatalf("old ckpt block %d state = %v after ckpt #2; want BlockStateFree", oldCkptIDs[0], oldCkptState)
	}
}

// TestDrainReappendCheckpointRecover verifies that draining a pointer,
// re-appending new items, checkpointing, and recovering (zero faults) never
// loses the re-appended items — both when the previous block was recycled AND
// when another pointer kept the shared 0x11 block alive.
func TestDrainReappendCheckpointRecover(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, keepSharedBlockAlive bool) {
		fs := sim.NewSimFS(sim.NewRand(2002))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		now := clk.NowMS()

		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if keepSharedBlockAlive {
			// Anchor slot 0 in the 0x11 block with an unrelated pointer so the
			// 0x11 block stays live when ptr=10 drains.
			anchor := makeTestItem(1, PointerHashFromUint64(999), now, now, 1, 256)
			if _, err := s.AppendFIFO(1, PointerHashFromUint64(999), LaneNormal, false, []ColdItem{anchor}); err != nil {
				t.Fatalf("AppendFIFO anchor: %v", err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo anchor: %v", err)
			}
		}

		// 1. Append batch 1 to ptr=10 and flush.
		firstBatch := []ColdItem{
			makeTestItem(10, PointerHashFromUint64(10), now+1, now, 10, 512),
			makeTestItem(11, PointerHashFromUint64(10), now+2, now, 11, 512),
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, firstBatch); err != nil {
			t.Fatalf("AppendFIFO firstBatch: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo firstBatch: %v", err)
		}

		// 2. Drain batch 1 completely.
		var drained1 []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &drained1)
		if err != nil || !ps.ColdEmpty || len(drained1) != len(firstBatch) {
			t.Fatalf("PopFIFO firstBatch: len=%d empty=%v err=%v", len(drained1), ps.ColdEmpty, err)
		}

		// 3. Re-append batch 2 to the SAME ptr=10, flush, and checkpoint!
		secondBatch := []ColdItem{
			makeTestItem(20, PointerHashFromUint64(10), now+10, now, 20, 512),
			makeTestItem(21, PointerHashFromUint64(10), now+11, now, 21, 512),
			makeTestItem(22, PointerHashFromUint64(10), now+12, now, 22, 512),
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, secondBatch); err != nil {
			t.Fatalf("AppendFIFO secondBatch: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo secondBatch: %v", err)
		}
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      22,
			PersistedCommitLSN: 22,
			Payload:            []byte("after-drain-reappend"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// 4. Reopen & Recover (zero faults): ALL batch 2 items MUST survive (and batch 1 MUST NOT resurrect)!
		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		var got []ColdItem
		for {
			ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &got)
			if err != nil {
				t.Fatalf("PopFIFO after recover: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(got) != len(secondBatch) {
			t.Fatalf("recovered %d items, want %d (secondBatch)", len(got), len(secondBatch))
		}
		for i := range secondBatch {
			assertItemsEqual(t, got[i], secondBatch[i])
		}
	}

	t.Run("SinglePointerRecycledBlock", func(t *testing.T) { runCase(t, false) })
	t.Run("SharedBlockStillLive", func(t *testing.T) { runCase(t, true) })
}

// TestLastMutLSNPersistenceAndWatermark verifies ColdItem.LastMutLSN
// round-trips durably through disk + recovery and advances MaxPersistedLSN.
func TestLastMutLSNPersistenceAndWatermark(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(2012))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	it := makeTestItem(10, PointerHashFromUint64(42), now, now, 10, 512)
	it.LastMutLSN = 777
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 777); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 777 {
		t.Fatalf("MaxPersistedLSN=%d, want 777 (LastMutLSN)", got)
	}
	_ = s.Close()

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := s2.MaxPersistedLSN(); got != 777 {
		t.Fatalf("recovered MaxPersistedLSN=%d, want 777", got)
	}
	var popped []ColdItem
	if _, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 10, 0, nil, &popped); err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if len(popped) != 1 {
		t.Fatalf("popped=%d, want 1", len(popped))
	}
	assertItemsEqual(t, popped[0], it)
}
