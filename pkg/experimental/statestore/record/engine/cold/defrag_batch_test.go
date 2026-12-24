package cold

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func TestDefragBatchMixedResultsKeepPriority(t *testing.T) {
	for _, abortIdx := range []int{0, 1} {
		t.Run(fmt.Sprintf("abort_idx_%d", abortIdx), func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(2000, 0))
			s, err := Open(sim.NewSimFS(sim.NewRand(8851)), WithSyncIO(true), WithClock(clk))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var locs [2]ColdLoc
			for i := range 2 {
				locs[i], err = s.WriteRun(&ColdRunData{RunID: makeTestRunID(uint64(i)), Generation: 1, MetaBytes: []byte("meta")})
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SealActiveBlock(); err != nil {
					t.Fatal(err)
				}
			}
			abortSegID := locs[abortIdx].BlockID()
			clk.Advance(time.Second)
			var b DefragBatch
			cb := DefragCallbacks{
				IsLive: func(ulid.ULID, uint32, ColdLoc) bool { return true },
				Relocate: func(_ ulid.ULID, _ uint32, old, _ ColdLoc) bool {
					return old.BlockID() != abortSegID
				},
			}
			for i := range 2 {
				var want error
				if i == abortIdx {
					want = ErrDefragAborted
				}
				if _, err := s.DefragNext(cb, &b); !errors.Is(err, want) {
					t.Fatalf("step %d returned %v, want %v", i, err, want)
				}
			}
			if err := s.SealActiveBlock(); err != nil {
				t.Fatal(err)
			}

			// Newer empty tombstone segments compete with the failed source and
			// the relocation target; the source is the oldest live segment.
			for i := range defragOldInterval {
				if _, _, err := s.DeleteRun(makeTestRunID(uint64(i+10)), 1, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := s.FlushTombstones(); err != nil {
					t.Fatal(err)
				}
				if err := s.SealActiveBlock(); err != nil {
					t.Fatal(err)
				}
			}
			b.fill(s)
			for _, ref := range b.refs[:defragOldInterval-1] {
				s.mu.RLock()
				lb := s.segMeta[ref.BlockID].liveBytes
				s.mu.RUnlock()
				if lb != 0 {
					t.Fatalf("selected live segment %d ahead of empty segments", ref.BlockID)
				}
			}
			if got := b.refs[defragOldInterval-1].BlockID; got != abortSegID {
				t.Fatalf("oldest live segment = %d, want %d", got, abortSegID)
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

func TestDefragSparseReadsSkipDeadRecords(t *testing.T) {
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
	if res.RecordsRelocated != survivors {
		t.Fatalf("relocated %d records, want %d", res.RecordsRelocated, survivors)
	}
	// Meta index (1 page) + survivors (1 page each): dead 96 KiB records were never read!
	if got := s.Stats().BytesRead - before.BytesRead; got > int64(survivors+2)*PageSize {
		t.Fatalf("read %d bytes (should skip dead 96 KiB records)", got)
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
	for i := range 200 {
		if _, _, err := s.DeleteRun(makeTestRunID(uint64(i)), 1, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.FlushTombstones(); err != nil {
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
	if before.DefragEligibleBlocks != 1 || after.DefragEligibleBlocks != 0 || before.PwriteCount != after.PwriteCount || s.MaxTombstoneGen(makeTestRunID(0)) != 1 {
		t.Fatal("required tombstones must stay in the original segment during backoff")
	}
	needed = false
	clk.Advance(time.Minute)
	if _, err := s.DefragNext(cb, &batch); err != nil {
		t.Fatal(err)
	}
	if s.Stats().AllocatedColdBlocks != 0 || s.MaxTombstoneGen(makeTestRunID(0)) != 0 {
		t.Fatal("obsolete tombstones survived the retry")
	}
}

func TestDefragBatchLeavesQueuedOversizedForTombstoneFlusher(t *testing.T) {
	s, err := Open(sim.NewSimFS(sim.NewRand(8850)), WithSyncIO(true))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// > 4.18 MiB step triggers a dedicated StreamKindRunOversized segment.
	run := &ColdRunData{
		RunID: makeTestRunID(1), Generation: 1, MetaBytes: []byte("meta"),
		StackIDs: []string{"step"}, Steps: []ColdStep{{ID: "step", Data: make([]byte, 5<<20)}},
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
		t.Fatalf("expected no sealed normal segment, got %v", err)
	}
	if n, err := s.RecycleFreedBlocks(); err != nil || n != 1 {
		t.Fatalf("tombstone flusher recycled %d oversized segments, want one, err %v", n, err)
	}
}
