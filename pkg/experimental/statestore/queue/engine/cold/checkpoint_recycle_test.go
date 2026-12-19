package coldqueue

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// recycleHookFS calls onRecycle before each write of a free block header,
// which is the first disk write of a recycle.
type recycleHookFS struct {
	sys.FileStore
	mu        sync.Mutex
	onRecycle func(name string)
}

func (fs *recycleHookFS) setOnRecycle(fn func(name string)) {
	fs.mu.Lock()
	fs.onRecycle = fn
	fs.mu.Unlock()
}

func (fs *recycleHookFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &recycleHookFile{
		File: f,
		fs:   fs,
		name: name,
	}, nil
}

type recycleHookFile struct {
	sys.File
	fs   *recycleHookFS
	name string
}

func (f *recycleHookFile) Pwrite(p []byte, off int64) (int, error) {
	if off == 0 {
		if hdr, err := decodeBlockHeaderPage(p); err == nil && hdr.BlockType == BlockTypeFree {
			f.fs.mu.Lock()
			fn := f.fs.onRecycle
			f.fs.mu.Unlock()
			if fn != nil {
				fn(f.name)
			}
		}
	}
	return f.File.Pwrite(p, off)
}

// appendFlushed appends n items with ids from first to ptr and flushes them.
// a payload larger than SharedSlotPayloadCap puts ptr in its own block.
func appendFlushed(t *testing.T, ctx context.Context, s *ODirectFIFOWheelStore, vshard VShardID, ptr PointerHash, first, n uint64, payload int) []ColdItem {
	t.Helper()
	now := s.clock.NowMS()
	var items []ColdItem
	for i := first; i < first+n; i++ {
		it := makeTestItem(i, ptr, now+int64(i*100), now, i, payload)
		items = append(items, it)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO %d: %v", i, err)
		}
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	return items
}

func fifoBlockID(t *testing.T, s *ODirectFIFOWheelStore, vshard VShardID, ptr PointerHash) uint32 {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}]
	if st == nil || len(st.segs) == 0 {
		t.Fatalf("pointer %v has no cold segment", ptr)
	}
	return st.segs[0].blockID
}

func blockState(s *ODirectFIFOWheelStore, id uint32) BlockState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.blocks[id]; m != nil {
		return m.State
	}
	return BlockStateFree
}

func cutAndWrite(t *testing.T, ctx context.Context, s *ODirectFIFOWheelStore, vshard VShardID, lsn uint64, payload string) CheckpointWriter {
	t.Helper()
	w, err := s.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      lsn,
		PersistedCommitLSN: lsn,
		Payload:            []byte(payload),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint %s: %v", payload, err)
	}
	if err := w.Write(ctx); err != nil {
		t.Fatalf("Write %s: %v", payload, err)
	}
	return w
}

// Commit runs while the Table locks coldGateMu, so it must not do the disk
// I/O of a recycle.  the blocks it frees must stay on disk until Recycle, and
// Recycle must free them.
func TestCheckpointCommitLeavesRecycleToRecycle(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(307))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(19)

	s := openCutTestStore(t, fs, clk, 1)
	appendCkptItems(t, ctx, s, vshard, ptr, 3)
	retired := fifoBlockID(t, s, vshard, ptr)
	s.mu.Lock()
	oldChain := append([]uint32(nil), s.ckptBlocks[vshard]...)
	s.mu.Unlock()
	drainLane(t, ctx, s, vshard, ptr, LaneNormal)
	if got := blockState(s, retired); got != BlockStatePendingRecycle {
		t.Fatalf("drained block state = %v, want PendingRecycle", got)
	}

	w := cutAndWrite(t, ctx, s, vshard, 4, "c2")
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit C2: %v", err)
	}
	for _, id := range append([]uint32{retired}, oldChain...) {
		if got := blockState(s, id); got != BlockStatePendingRecycle {
			t.Fatalf("block %d after Commit = %v, want PendingRecycle", id, got)
		}
	}
	w.Recycle()
	for _, id := range append([]uint32{retired}, oldChain...) {
		if got := blockState(s, id); got != BlockStateFree {
			t.Fatalf("block %d after Recycle = %v, want Free", id, got)
		}
	}
}

// a block retired after the cut holds items that the checkpoint lists as not
// popped.  Recycle must keep it until the next checkpoint, and must recycle a
// block retired before the cut.
func TestCheckpointRecycleKeepsBlockRetiredAfterCut(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(311))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	before := PointerHashFromUint64(23)
	after := PointerHashFromUint64(29)

	s1 := openCutTestStore(t, fs, clk, 1)
	appendFlushed(t, ctx, s1, vshard, before, 1, 3, SharedSlotPayloadCap+1)
	afterItems := appendFlushed(t, ctx, s1, vshard, after, 11, 3, SharedSlotPayloadCap+1)
	if err := s1.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      13,
		PersistedCommitLSN: 13,
		Payload:            []byte("c1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C1: %v", err)
	}
	beforeBlock := fifoBlockID(t, s1, vshard, before)
	afterBlock := fifoBlockID(t, s1, vshard, after)
	if beforeBlock == afterBlock {
		t.Fatalf("both pointers use block %d, want one block each", beforeBlock)
	}
	drainLane(t, ctx, s1, vshard, before, LaneNormal)

	w, err := s1.CutCheckpoint(vshard, CheckpointData{
		CheckpointLSN:      14,
		PersistedCommitLSN: 14,
		Payload:            []byte("c2"),
	})
	if err != nil {
		t.Fatalf("CutCheckpoint C2: %v", err)
	}
	drainLane(t, ctx, s1, vshard, after, LaneNormal)
	if err := w.Write(ctx); err != nil {
		t.Fatalf("Write C2: %v", err)
	}
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit C2: %v", err)
	}
	w.Recycle()
	if got := blockState(s1, beforeBlock); got != BlockStateFree {
		t.Fatalf("block retired before the cut = %v, want Free", got)
	}
	if got := blockState(s1, afterBlock); got != BlockStatePendingRecycle {
		t.Fatalf("block retired after the cut = %v, want PendingRecycle", got)
	}

	fs.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, fs, clk, 1)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	if ck, _ := s2.LatestCheckpoint(vshard); string(ck.Payload) != "c2" {
		t.Fatalf("latest checkpoint after crash = %q, want c2", ck.Payload)
	}
	assertDrained(t, drainLane(t, ctx, s2, vshard, after, LaneNormal), afterItems)
}

// the Table runs Recycle with coldGateMu unlocked, so a spill can allocate a
// block while a recycle writes to disk.  the spill must not get the block
// that the recycle still writes, else the recycle erases the spilled items.
func TestCheckpointRecycleBesideSpill(t *testing.T) {
	ctx := context.Background()
	raw := sim.NewSimFS(sim.NewRand(313))
	raw.SetRequireAlignedIO(PageSize)
	fs := &recycleHookFS{FileStore: raw}
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	const vshard VShardID = 1
	old := PointerHashFromUint64(31)
	spilled := PointerHashFromUint64(37)

	s1, err := Open(Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s1.Close() })
	appendCkptItems(t, ctx, s1, vshard, old, 3)
	drainLane(t, ctx, s1, vshard, old, LaneNormal)
	w := cutAndWrite(t, ctx, s1, vshard, 4, "c2")
	if err := w.Commit(); err != nil {
		t.Fatalf("Commit C2: %v", err)
	}

	inRecycle := make(chan string)
	release := make(chan struct{})
	var once sync.Once
	fs.setOnRecycle(func(name string) {
		once.Do(func() {
			inRecycle <- name
			<-release
		})
	})
	recycled := make(chan struct{})
	go func() {
		w.Recycle()
		close(recycled)
	}()
	recycling := <-inRecycle

	items := appendFlushed(t, ctx, s1, vshard, spilled, 101, 3, 256)
	spillBlock := fifoBlockID(t, s1, vshard, spilled)
	close(release)
	<-recycled
	fs.setOnRecycle(nil)
	if name := blockFileName(spillBlock); name == recycling {
		t.Fatalf("spill got block %d while its recycle wrote %s", spillBlock, recycling)
	}

	if err := s1.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      104,
		PersistedCommitLSN: 104,
		Payload:            []byte("c3"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint C3: %v", err)
	}
	raw.Crash(sim.PowerLossDropAll)
	s2 := openCutTestStore(t, raw, clk, 1)
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := s2.PruneToCheckpoint(ctx, vshard); err != nil {
		t.Fatalf("PruneToCheckpoint: %v", err)
	}
	assertDrained(t, drainLane(t, ctx, s2, vshard, spilled, LaneNormal), items)
}
