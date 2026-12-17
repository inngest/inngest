package cold

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func defragTable(n uint32) *Store {
	s := &Store{
		clock:       sim.NewSimClock(time.Unix(2_000_000, 0)),
		blocks:      make(map[uint32]*blockSlot, n),
		nextBlockID: n + 1,
	}
	now := s.nowSec()
	for id := uint32(1); id <= n; id++ {
		s.blocks[id] = &blockSlot{BlockMeta: BlockMeta{
			State: BlockSealed, BlockID: id, BlockEpoch: 1, CreatedSec: now,
		}}
	}
	return s
}

func TestDefragStatsMatchCandidateSelection(t *testing.T) {
	s := defragTable(11)
	s.io = new(sys.IOPool)
	s.blocks[2].LiveBytes = PageSize
	s.blocks[3].LiveBytes = BlockSize / 2
	s.blocks[3].CreatedSec -= SleeperForceDefragAgeSec
	s.blocks[4].LiveBytes = BlockSize / 2
	s.blocks[4].CreatedSec -= SleeperForceDefragAgeSec - 1
	s.blocks[5].LiveBytes = BlockSize * 95 / 100
	s.blocks[5].CreatedSec -= SleeperForceDefragAgeSec + 1
	s.blocks[6].PinnedCount = 1
	s.blocks[7].readPins.Add(1)
	s.blocks[8].State = BlockFree
	s.blocks[9].State = BlockJumbo
	s.blocks[9].LiveBytes = BlockSize
	s.blocks[10].State = BlockActive
	s.blocks[10].LiveBytes = 2 * PageSize
	s.blocks[11].State = BlockDefragging
	s.blocks[11].LiveBytes = 3 * PageSize

	st := s.Stats()
	if st.AllocatedColdBlocks != 9 || st.FreeBlocks != 1 || st.AllocatedJumboBlocks != 1 {
		t.Fatalf("allocated %d, free %d, jumbo %d", st.AllocatedColdBlocks, st.FreeBlocks, st.AllocatedJumboBlocks)
	}
	const live = 6*PageSize + BlockSize + BlockSize*95/100
	if st.LiveBytes != live || st.NonliveBytes != 9*BlockSize-live {
		t.Fatalf("live %d, nonlive %d", st.LiveBytes, st.NonliveBytes)
	}
	if st.DefragEligibleBlocks != 3 || st.DefragZeroLiveBlocks != 1 ||
		st.DefragEligibleNonliveBytes != 3*BlockSize-BlockSize/2-PageSize ||
		st.DefragOldestEligibleSeconds != SleeperForceDefragAgeSec {
		t.Fatalf("eligible %d, empty %d, nonlive %d, oldest %d", st.DefragEligibleBlocks,
			st.DefragZeroLiveBlocks, st.DefragEligibleNonliveBytes, st.DefragOldestEligibleSeconds)
	}
	var b DefragBatch
	b.fill(s)
	if got := s.DefragEligible(); !slices.Equal(got, []uint32{1, 2, 3}) || b.Remaining() != len(got) {
		t.Fatalf("eligible %v, batch count %d", got, b.Remaining())
	}
}

func TestDefragBatchSharesWorkWithOldSparseBlocks(t *testing.T) {
	const n = 1_000
	s := defragTable(n)
	for i := range 16 {
		m := s.blocks[n-uint32(i)]
		m.LiveBytes = PageSize
		m.CreatedSec -= uint32(16 - i)
	}
	var b DefragBatch
	b.fill(s)
	if b.Remaining() != n || b.count != defragBatchSize {
		t.Fatalf("backlog %d, batch %d", b.Remaining(), b.count)
	}
	empty, sparse := uint32(1), uint32(n)
	for i := 1; i <= defragBatchSize; i++ {
		want := empty
		if i%defragOldInterval == 0 {
			want = sparse
			sparse--
		} else {
			empty++
		}
		m := b.takeLocked(s)
		if m == nil || m.BlockID != want || b.Remaining() != n-i {
			t.Fatalf("selection %d = %v, want block %d, remaining %d", i, m, want, b.Remaining())
		}
		m.State = BlockFree
	}
	b.fill(s)
	if got := b.takeLocked(s); got == nil || got.BlockID != empty || b.Remaining() != n-defragBatchSize-1 {
		t.Fatalf("first selection after refill = %v, remaining %d", got, b.Remaining())
	}
}

func TestDefragBatchSkipsStaleBlocks(t *testing.T) {
	s := defragTable(8)
	var b DefragBatch
	b.fill(s)
	s.blocks[1].BlockEpoch++
	s.blocks[2].PinnedCount++
	s.blocks[3].readPins.Add(1)
	s.blocks[4].State = BlockDefragging
	s.blocks[5].LiveBytes = BlockSize / 2
	delete(s.blocks, 6)
	s.blocks[7].recycling = true
	if m := b.takeLocked(s); m == nil || m.BlockID != 8 || b.Remaining() != 0 {
		t.Fatalf("got %v, want only block 8, remaining %d", m, b.Remaining())
	}

	s.blocks[MaxBlockID] = &blockSlot{BlockMeta: BlockMeta{
		State: BlockSealed, BlockID: MaxBlockID, BlockEpoch: 16,
	}}
	s.nextBlockID = MaxBlockID + 1
	b.fill(s)
	if want := s.DefragEligible(); len(want) != 3 || b.Remaining() != len(want) || b.refs[2].BlockID != MaxBlockID {
		t.Fatalf("eligible %v, got %v", want, b.refs[:b.count])
	}
}

func TestDefragBatchRotatesPastAbortedBlocks(t *testing.T) {
	s := defragTable(defragBatchSize + 1)
	var b DefragBatch
	b.afterAbort = defragBatchSize
	b.fill(s)
	if got := b.takeLocked(s); got == nil || got.BlockID != defragBatchSize+1 {
		t.Fatalf("first candidate after blocked batch = %v", got)
	}
	if got := b.takeLocked(s); got == nil || got.BlockID != 1 {
		t.Fatalf("first candidate after wrap = %v", got)
	}
}

func TestDefragBatchMixedResultsKeepPriority(t *testing.T) {
	for _, abort := range []uint32{1, 2} {
		t.Run(fmt.Sprintf("abort_block_%d", abort), func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(2000, 0))
			s, err := Open(sim.NewSimFS(sim.NewRand(8851)), WithSyncIO(true), WithClock(clk))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for i := range 2 {
				if _, err := s.WriteRun(&ColdRunData{RunID: makeTestRunID(uint64(i)), Generation: 1, MetaBytes: []byte("meta")}); err != nil {
					t.Fatal(err)
				}
				if err := s.SealActiveBlock(); err != nil {
					t.Fatal(err)
				}
			}
			clk.Advance(time.Second)
			var b DefragBatch
			cb := DefragCallbacks{
				IsLive: func(ulid.ULID, uint32, ColdLoc) bool { return true },
				Relocate: func(_ ulid.ULID, _ uint32, old, _ ColdLoc) bool {
					return old.BlockID() != abort
				},
			}
			for id := uint32(1); id <= 2; id++ {
				var want error
				if id == abort {
					want = ErrDefragAborted
				}
				if _, err := s.DefragNext(cb, &b); !errors.Is(err, want) {
					t.Fatalf("block %d returned %v, want %v", id, err, want)
				}
			}
			if err := s.SealActiveBlock(); err != nil {
				t.Fatal(err)
			}

			// newer empty files compete with the failed source and the
			// relocation target.  the source is the oldest live block.
			for i := range defragOldInterval {
				s.writeMu.Lock()
				err := s.writeTombstonePagesWriteLocked([]TombstoneEntry{{RunID: makeTestRunID(uint64(i + 10)), Generation: 1}}, nil)
				s.writeMu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SealActiveBlock(); err != nil {
					t.Fatal(err)
				}
			}
			b.fill(s)
			for _, ref := range b.refs[:defragOldInterval-1] {
				if s.blocks[ref.BlockID].LiveBytes != 0 {
					t.Fatalf("selected live block %d ahead of empty blocks", ref.BlockID)
				}
			}
			if got := b.refs[defragOldInterval-1].BlockID; got != abort {
				t.Fatalf("oldest live block = %d, want %d", got, abort)
			}
		})
	}
}

func TestDefragNextCountsAbortedCopiesAndRechecksPins(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(2000, 0))
	s, err := Open(sim.NewSimFS(sim.NewRand(8843)), WithSyncIO(true), WithClock(clk), WithDefragMaxBytesPerSec(PageSize))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var locs [3]ColdLoc
	for i := range locs {
		locs[i], err = s.WriteRun(&ColdRunData{RunID: makeTestRunID(uint64(i + 1)), Generation: 1, MetaBytes: []byte("meta")})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SealActiveBlock(); err != nil {
			t.Fatal(err)
		}
	}
	var b DefragBatch
	cb := DefragCallbacks{
		IsLive:   func(ulid.ULID, uint32, ColdLoc) bool { return true },
		Relocate: func(ulid.ULID, uint32, ColdLoc, ColdLoc) bool { return false },
	}
	if _, err := s.DefragNext(cb, &b); !errors.Is(err, ErrDefragAborted) {
		t.Fatalf("first relocation error = %v, want abort", err)
	}
	if got := b.CopiedBytes(); got != PageSize {
		t.Fatalf("aborted copy = %d bytes, want one page", got)
	}
	if got := b.AbortDelay(); got != time.Second {
		t.Fatalf("aborted copy delay = %v, want one second", got)
	}
	s.defragMaxBytesPerSec = 0
	if st := s.Stats(); st.DefragCopiedBytes != PageSize || st.DefragAborts != 1 || b.Remaining() != 2 || b.afterAbort != locs[0].BlockID() {
		t.Fatalf("aborted relocation copied %d, aborts %d, remaining %d, aborted block %d", st.DefragCopiedBytes, st.DefragAborts, b.Remaining(), b.afterAbort)
	}
	if err := s.PinBlock(locs[1].BlockID()); err != nil {
		t.Fatal(err)
	}
	defer s.UnpinBlock(locs[1].BlockID())

	var next ColdLoc
	cb.Relocate = func(_ ulid.ULID, _ uint32, _, dst ColdLoc) bool { next = dst; return true }
	res, err := s.DefragNext(cb, &b)
	if err != nil || res.BlockID != locs[2].BlockID() || b.Remaining() != 0 {
		t.Fatalf("second relocation = %+v, err %v, remaining %d", res, err, b.Remaining())
	}
	if got := b.CopiedBytes(); got != PageSize || b.AbortDelay() != 0 {
		t.Fatalf("next copy = %d bytes, pause %v, want one page with no pause", got, b.AbortDelay())
	}
	if st := s.Stats(); st.DefragCopiedBytes != 2*PageSize || st.DefraggedBlocks != 1 || st.DefragEligibleBlocks != 1 {
		t.Fatalf("copied %d, defragged %d, eligible %d", st.DefragCopiedBytes, st.DefraggedBlocks, st.DefragEligibleBlocks)
	}
	if err := s.PinBlock(locs[0].BlockID()); err != nil {
		t.Fatal(err)
	}
	defer s.UnpinBlock(locs[0].BlockID())
	if _, err := s.DefragNext(cb, &b); !errors.Is(err, ErrNoEligibleBlock) || b.CopiedBytes() != 0 {
		t.Fatalf("all pinned = %v, copied %d", err, b.CopiedBytes())
	}
	for i, loc := range []ColdLoc{locs[0], locs[1], next} {
		if run, err := s.ReadRun(loc); err != nil || run.RunID != makeTestRunID(uint64(i+1)) {
			t.Fatalf("read run %d = %v, err %v", i, run, err)
		}
	}
}

func BenchmarkDefragBatchSelection(b *testing.B) {
	for _, n := range []uint32{1000, 10000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s := defragTable(n)
			for id, m := range s.blocks {
				if id%3 == 0 {
					m.LiveBytes = id % 500 * PageSize
					m.CreatedSec -= id
				}
			}
			var batch DefragBatch
			b.ReportAllocs()
			for b.Loop() {
				batch.fill(s)
				for range defragBatchSize {
					if batch.takeLocked(s) == nil {
						b.Fatal("short batch")
					}
				}
			}
		})
	}
}

func BenchmarkDefragBatchSparseIDs(b *testing.B) {
	for _, n := range []uint32{256, 1000, 10000, 100000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s := defragTable(n)
			s.blocks[MaxBlockID] = &blockSlot{BlockMeta: BlockMeta{
				State: BlockSealed, BlockID: MaxBlockID, BlockEpoch: 1,
			}}
			s.nextBlockID = MaxBlockID + 1
			var batch DefragBatch
			b.ReportAllocs()
			for b.Loop() {
				batch.fill(s)
			}
		})
	}
}

func TestDefragSparseReadsShareOneSync(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(8844))
	fs.SetRequireAlignedIO(PageSize)
	s, err := Open(fs, WithSyncIO(true))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	const survivors = 6
	live := make(map[ulid.ULID]ColdLoc)
	dead := make(map[ulid.ULID]ColdLoc)
	for i := range 2 * survivors {
		id := makeTestRunID(uint64(i + 1))
		meta := []byte{byte(i)}
		if i%2 == 1 {
			meta = make([]byte, 96<<10)
		}
		loc, err := s.WriteRun(&ColdRunData{RunID: id, Generation: 1, MetaBytes: meta})
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			live[id] = loc
		} else {
			dead[id] = loc
		}
	}
	if err := s.SealActiveBlock(); err != nil {
		t.Fatal(err)
	}
	for id, loc := range dead {
		if _, _, err := s.DeleteRun(id, 1, loc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.FlushTombstones(); err != nil {
		t.Fatal(err)
	}

	before := s.Stats()
	syncs := fs.Stats().FdatasyncCount
	res, err := s.DefragOneBlock(DefragCallbacks{
		IsLive: func(id ulid.ULID, _ uint32, loc ColdLoc) bool { return live[id] == loc },
		Relocate: func(id ulid.ULID, _ uint32, old, next ColdLoc) bool {
			if live[id] != old {
				return false
			}
			live[id] = next
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// the footer and the surviving records each fit in one page.
	// the destination needs one sync and the old file needs two.
	if got := s.Stats().BytesRead - before.BytesRead; got != (survivors+1)*PageSize {
		t.Fatalf("read %d bytes including gaps", got)
	}
	if got := fs.Stats().FdatasyncCount - syncs; got != 3 || res.RecordsRelocated != survivors {
		t.Fatalf("got %d syncs for %d relocated records", got, res.RecordsRelocated)
	}
	for id, loc := range live {
		if run, err := s.ReadRun(loc); err != nil || run.RunID != id {
			t.Fatalf("read %s at %v, got %v, err %v", id, loc, run, err)
		}
	}
}

func TestDefragDefersDenseRequiredTombstones(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(2000, 0))
	s, err := Open(sim.NewSimFS(sim.NewRand(8849)), WithSyncIO(true), WithClock(clk))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entries := make([]TombstoneEntry, MaxTombstonesPerPage*BlockPages/2)
	for i := range entries {
		entries[i] = TombstoneEntry{RunID: makeTestRunID(uint64(i)), Generation: 1}
	}
	s.writeMu.Lock()
	err = s.writeTombstonePagesWriteLocked(entries, nil)
	s.writeMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SealActiveBlock(); err != nil {
		t.Fatal(err)
	}
	var batch DefragBatch
	needed := true
	cb := DefragCallbacks{IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return needed }}
	before := s.Stats()
	if _, err := s.DefragNext(cb, &batch); !errors.Is(err, ErrNoEligibleBlock) {
		t.Fatalf("expected a deferred retry, got %v", err)
	}
	after := s.Stats()
	if before.DefragEligibleBlocks != 1 || after.DefragEligibleBlocks != 0 || before.PwriteCount != after.PwriteCount || s.MaxTombstoneGen(entries[0].RunID) != 1 {
		t.Fatal("required tombstones must stay in the original block during backoff")
	}
	needed = false
	clk.Advance(time.Minute)
	if _, err := s.DefragNext(cb, &batch); err != nil {
		t.Fatal(err)
	}
	if s.Stats().FreeBlocks != 1 || s.MaxTombstoneGen(entries[0].RunID) != 0 {
		t.Fatal("obsolete tombstones survived the retry")
	}
}

func TestDefragBatchLeavesQueuedJumbosForTombstoneFlusher(t *testing.T) {
	s, err := Open(sim.NewSimFS(sim.NewRand(8850)), WithSyncIO(true))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	run := &ColdRunData{
		RunID: makeTestRunID(1), Generation: 1, MetaBytes: []byte("meta"),
		StackIDs: []string{"step"}, Steps: []ColdStep{{ID: "step", Data: make([]byte, 300<<10)}},
	}
	loc, err := s.WriteRun(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.DeleteRun(run.RunID, 2, loc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FlushTombstones(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DefragNext(DefragCallbacks{}, new(DefragBatch)); !errors.Is(err, ErrNoEligibleBlock) {
		t.Fatalf("expected no sealed block, got %v", err)
	}
	if n, err := s.RecycleFreedBlocks(); err != nil || n != 1 {
		t.Fatalf("tombstone flusher recycled %d jumbo blocks, want one, err %v", n, err)
	}
}
