package cold_test

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func makeTestRunData(id ulid.ULID, gen uint32, stepPayloadSize int) *cold.ColdRunData {
	return &cold.ColdRunData{
		RunID:       id,
		Generation:  gen,
		MetaBytes:   []byte(`{"id":"` + id.String() + `"}`),
		EventsBytes: []byte(`[{"name":"test/event"}]`),
		StackIDs:    []string{"step-1"},
		Steps: []cold.ColdStep{
			{
				ID:   "step-1",
				Data: bytes.Repeat([]byte("S"), stepPayloadSize),
			},
		},
	}
}

func TestSnapshotBlocks_PinsAgainstDefragAndTransfersToDestination(t *testing.T) {
	srcFS := sim.NewSimFS(sim.NewRand(8001))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	src, err := cold.Open(srcFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Write several small standard runs and one large Jumbo run (> 256 KiB).
	liveIDs := make([]ulid.ULID, 0, 8)
	locs := make(map[ulid.ULID]cold.ColdLoc)
	for i := 0; i < 6; i++ {
		id := ulid.MustNew(uint64(1_700_000_000_000+i), nil)
		loc, err := src.WriteRun(makeTestRunData(id, 1, 8<<10))
		if err != nil {
			t.Fatalf("WriteRun small %d: %v", i, err)
		}
		liveIDs = append(liveIDs, id)
		locs[id] = loc
	}
	// Delete 4 of the 6 small runs and seal so the block becomes sparse (<50% live -> defrag-eligible).
	for i := 0; i < 4; i++ {
		if _, _, err := src.DeleteRun(liveIDs[i], 2, locs[liveIDs[i]]); err != nil {
			t.Fatalf("DeleteRun %d: %v", i, err)
		}
	}
	if _, err := src.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := src.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	// Write an Oversized run (> 4.18 MiB, uses Layout 2 Manifest + Oversized segment) and leave
	// an unsealed active block containing its Manifest to verify SnapshotBlocks seals it!
	jumboID := ulid.MustNew(uint64(1_700_000_010_000), nil)
	jumboLoc, err := src.WriteRun(makeTestRunData(jumboID, 1, 5<<20))
	if err != nil {
		t.Fatalf("WriteRun jumbo: %v", err)
	}
	locs[jumboID] = jumboLoc

	// Also create a second Oversized run that we will delete while snapshotted to verify
	// oversized segment recycling is blocked until unpin!
	jumboDelID := ulid.MustNew(uint64(1_700_000_020_000), nil)
	jumboDelLoc, err := src.WriteRun(makeTestRunData(jumboDelID, 1, 5<<20))
	if err != nil {
		t.Fatalf("WriteRun jumboDel: %v", err)
	}
	if got := src.Stats().AllocatedJumboBlocks; got != 2 {
		t.Fatalf("expected 2 oversized segments before snapshot, got %d", got)
	}

	// Snapshot blocks: seals active block and pins every live standard + jumbo block.
	blocks, unpin, err := src.SnapshotBlocks()
	if err != nil {
		t.Fatalf("SnapshotBlocks: %v", err)
	}
	if len(blocks) < 3 {
		t.Fatalf("expected at least 3 snapshotted blocks (standard + jumbo), got %d", len(blocks))
	}

	// While pinned, DefragOneBlock must find NO eligible blocks!
	if _, err := src.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, _ cold.ColdLoc) bool {
			return runID == liveIDs[4] || runID == liveIDs[5] || runID == jumboID
		},
	}); !errors.Is(err, cold.ErrNoEligibleBlock) {
		t.Fatalf("expected ErrNoEligibleBlock while snapshotted blocks are pinned, got %v", err)
	}

	// Deleting jumboDelID and flushing tombstones + calling RecycleFreedBlocks while
	// pinned must NOT recycle the pinned Jumbo block yet!
	if _, _, err := src.DeleteRun(jumboDelID, 2, jumboDelLoc); err != nil {
		t.Fatalf("DeleteRun jumboDel: %v", err)
	}
	if _, err := src.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones after jumboDel: %v", err)
	}
	if recycled, err := src.RecycleFreedBlocks(); err != nil || recycled != 0 {
		t.Fatalf("expected 0 recycled jumbo blocks while pinned, got recycled=%d err=%v", recycled, err)
	}
	if got := src.Stats().AllocatedJumboBlocks; got != 2 {
		t.Fatalf("expected 2 oversized segments while still pinned, got %d", got)
	}

	// Stream every snapshotted block in 64 KiB chunks into a fresh destination Store.
	dstFS := sim.NewSimFS(sim.NewRand(8002))
	dst, err := cold.Open(dstFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()

	// Pre-populate dst with a bogus stale run to verify Wipe cleans it out.
	staleID := ulid.MustNew(uint64(1_699_000_000_000), nil)
	if _, err := dst.WriteRun(makeTestRunData(staleID, 1, 4<<10)); err != nil {
		t.Fatalf("write stale dst run: %v", err)
	}
	if err := dst.Wipe(); err != nil {
		t.Fatalf("dst.Wipe: %v", err)
	}

	chunkBuf := make([]byte, 64<<10)
	for _, bi := range blocks {
		var off int64
		for off < bi.Size {
			want := int64(len(chunkBuf))
			if bi.Size-off < want {
				want = bi.Size - off
			}
			n, rErr := src.ReadBlockChunk(bi.Filename, off, chunkBuf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadBlockChunk %s@%d: %v", bi.Filename, off, rErr)
			}
			if n == 0 {
				break
			}
			if err := dst.WriteBlockFile(bi.Filename, off, chunkBuf[:n]); err != nil {
				t.Fatalf("WriteBlockFile %s@%d: %v", bi.Filename, off, err)
			}
			off += int64(n)
		}
		if err := dst.FinalizeBlockFile(bi.Filename); err != nil {
			t.Fatalf("FinalizeBlockFile %s: %v", bi.Filename, err)
		}
	}

	// Unpin source blocks (idempotent) and verify oversized segment recycling completes!
	// Note: coldlog.SnapshotPin.Release() immediately executes physical deletion
	// of eligible unpinned segments, and RecycleFreedBlocks reconciles metadata.
	unpin()
	unpin()
	if _, err := src.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks after unpin: %v", err)
	}
	if got := src.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("expected 1 remaining oversized segment after unpin+recycle, got %d", got)
	}

	// Reload destination store and verify recovered runs match the snapshot point.
	runs, err := dst.ResetAndRecover()
	if err != nil {
		t.Fatalf("dst.ResetAndRecover: %v", err)
	}
	gotByID := make(map[ulid.ULID]cold.RecoveredRun, len(runs))
	for _, rr := range runs {
		gotByID[rr.RunID] = rr
	}
	if _, hasStale := gotByID[staleID]; hasStale {
		t.Fatalf("stale run should not exist after Wipe + Reload")
	}
	for i := 0; i < 4; i++ {
		if _, hasDeleted := gotByID[liveIDs[i]]; hasDeleted {
			t.Fatalf("deleted run %d should not exist in destination", i)
		}
	}
	for _, wantID := range []ulid.ULID{liveIDs[4], liveIDs[5], jumboID, jumboDelID} {
		rr, ok := gotByID[wantID]
		if !ok {
			t.Fatalf("missing expected run %s after Reload", wantID)
		}
		gotRun, err := dst.ReadRun(rr.Loc)
		if err != nil {
			t.Fatalf("dst.ReadRun(%s): %v", wantID, err)
		}
		wantSize := 8 << 10
		if wantID == jumboID || wantID == jumboDelID {
			wantSize = 5 << 20
		}
		if len(gotRun.Steps) != 1 || len(gotRun.Steps[0].Data) != wantSize {
			t.Fatalf("run %s payload mismatch: steps=%d len=%d want=%d", wantID, len(gotRun.Steps), len(gotRun.Steps[0].Data), wantSize)
		}
	}
}

func TestSnapshotBlocksUpTo_FencesTombstonesByMaxWALLSN(t *testing.T) {
	srcFS := sim.NewSimFS(sim.NewRand(8003))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	src, err := cold.Open(srcFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	id1 := ulid.MustNew(1_700_000_001_000, nil)
	id2 := ulid.MustNew(1_700_000_002_000, nil)
	id3 := ulid.MustNew(1_700_000_003_000, nil)
	loc1, err := src.WriteRun(makeTestRunData(id1, 1, 4<<10))
	if err != nil {
		t.Fatalf("WriteRun id1: %v", err)
	}
	loc2, err := src.WriteRun(makeTestRunData(id2, 1, 4<<10))
	if err != nil {
		t.Fatalf("WriteRun id2: %v", err)
	}
	if _, err := src.WriteRun(makeTestRunData(id3, 1, 4<<10)); err != nil {
		t.Fatalf("WriteRun id3: %v", err)
	}

	// Queue tombstone for id1 at WAL LSN 10 (at/below snapshot fence 10) and
	// tombstone for id2 at WAL LSN 20 (above snapshot fence 10).
	if _, _, err := src.DeleteRunWithLSN(id1, 2, loc1, 10); err != nil {
		t.Fatalf("DeleteRunWithLSN id1: %v", err)
	}
	if _, _, err := src.DeleteRunWithLSN(id2, 2, loc2, 20); err != nil {
		t.Fatalf("DeleteRunWithLSN id2: %v", err)
	}

	// Snapshot fenced at WAL LSN 10 must flush id1's tombstone into the
	// snapshotted block while leaving id2's tombstone (LSN 20) pending in memory.
	blocks, unpin, err := src.SnapshotBlocksUpTo(10)
	if err != nil {
		t.Fatalf("SnapshotBlocksUpTo(10): %v", err)
	}
	defer unpin()

	dstFS := sim.NewSimFS(sim.NewRand(8004))
	dst, err := cold.Open(dstFS, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()

	chunkBuf := make([]byte, 64<<10)
	for _, bi := range blocks {
		var off int64
		for off < bi.Size {
			want := min(int64(len(chunkBuf)), bi.Size-off)
			n, rErr := src.ReadBlockChunk(bi.Filename, off, chunkBuf[:want])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadBlockChunk: %v", rErr)
			}
			if n == 0 {
				break
			}
			if err := dst.WriteBlockFile(bi.Filename, off, chunkBuf[:n]); err != nil {
				t.Fatalf("WriteBlockFile: %v", err)
			}
			off += int64(n)
		}
		if err := dst.FinalizeBlockFile(bi.Filename); err != nil {
			t.Fatalf("FinalizeBlockFile: %v", err)
		}
	}

	runs, err := dst.ResetAndRecover()
	if err != nil {
		t.Fatalf("dst.ResetAndRecover: %v", err)
	}
	got := make(map[ulid.ULID]bool, len(runs))
	for _, rr := range runs {
		got[rr.RunID] = true
	}
	if got[id1] {
		t.Fatalf("id1 (deleted at LSN 10 <= fence 10) should be tombstoned in snapshot")
	}
	if !got[id2] {
		t.Fatalf("id2 (deleted at LSN 20 > fence 10) must remain live in fenced snapshot")
	}
	if !got[id3] {
		t.Fatalf("id3 (never deleted) must remain live in fenced snapshot")
	}
}
