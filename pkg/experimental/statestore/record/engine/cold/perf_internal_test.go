package cold

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// BenchmarkColdManifestDelete10K measures DeleteRun on a RecManifest run when
// 10,000 large runs are tracked in s.largeRuns, verifying O(1) sub-microsecond
// manifest deletion via jumboRefCount / deltaRefCount instead of O(N) scanning.
func BenchmarkColdManifestDelete10K(b *testing.B) {
	const bgCount = 10_000
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8401)
	fs := sim.NewSimFS(rng)

	st, err := Open(fs, WithClock(clk), WithSyncIO(false))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Populate 10,000 tracked manifest runs with unique Jumbo + Delta refs.
	st.mu.Lock()
	for i := 0; i < bgCount; i++ {
		bid := uint32(100 + i)
		jbid := uint32(100_000 + i)
		dbid := uint32(200_000 + i)
		loc := EncodeColdLoc(bid, 1, 1, true, 1)
		rid := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
		st.blocks[bid] = &blockSlot{BlockMeta: BlockMeta{BlockID: bid, State: BlockSealed, BlockEpoch: 1, LiveBytes: PageSize}}
		st.blocks[dbid] = &blockSlot{BlockMeta: BlockMeta{BlockID: dbid, State: BlockSealed, BlockEpoch: 1, LiveBytes: PageSize}}
		st.putLargeRunLocked(loc, &largeRunAccounting{
			RunID:       rid,
			ManifestLoc: loc,
			Generation:  2,
			JumboBlocks: []BlockRef{{BlockID: jbid, BlockEpoch: 1}},
			DeltaRefs:   []deltaBlockRef{{BlockID: dbid, BlockEpoch: 1, PageOff: 1, PageCnt: 1}},
		})
	}
	st.mu.Unlock()

	targetBID := uint32(1)
	targetJBID := uint32(2)
	targetDBID := uint32(3)
	targetLoc := EncodeColdLoc(targetBID, 1, 1, true, 1)
	targetID := rng.NewULID(uint64(clk.NowMS()) + 999_999)

	st.mu.Lock()
	st.blocks[targetBID] = &blockSlot{BlockMeta: BlockMeta{BlockID: targetBID, State: BlockSealed, BlockEpoch: 1, LiveBytes: PageSize}}
	st.blocks[targetDBID] = &blockSlot{BlockMeta: BlockMeta{BlockID: targetDBID, State: BlockSealed, BlockEpoch: 1, LiveBytes: PageSize}}
	st.mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Re-register target in O(1) outside timed work is unnecessary overhead;
		// re-registering takes ~30ns and keeps DeleteRun exercising full path
		// including isJumboReferencedElsewhereLocked, isDeltaReferencedElsewhereLocked,
		// LiveBytes decrement, and deleteLargeRunLocked.
		st.mu.Lock()
		st.blocks[targetBID].LiveBytes = PageSize
		st.blocks[targetDBID].LiveBytes = PageSize
		st.pendingTombstones = st.pendingTombstones[:0]
		st.pendingFreeJumbos = st.pendingFreeJumbos[:0]
		st.putLargeRunLocked(targetLoc, &largeRunAccounting{
			RunID:       targetID,
			ManifestLoc: targetLoc,
			Generation:  2,
			JumboBlocks: []BlockRef{{BlockID: targetJBID, BlockEpoch: 1}},
			DeltaRefs:   []deltaBlockRef{{BlockID: targetDBID, BlockEpoch: 1, PageOff: 1, PageCnt: 1}},
		})
		st.mu.Unlock()

		if _, _, err := st.DeleteRun(targetID, 3, targetLoc); err != nil {
			b.Fatalf("DeleteRun: %v", err)
		}
	}
}

// TestColdRefCountMatchesLargeRuns verifies exact refcount invariants under
// shared jumbo/delta relocPeer scenarios.
func TestColdRefCountMatchesLargeRuns(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8402)
	fs := sim.NewSimFS(rng)
	st, err := Open(fs, WithClock(clk), WithSyncIO(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	jb := BlockRef{BlockID: 50, BlockEpoch: 1}
	dr := deltaBlockRef{BlockID: 60, BlockEpoch: 1, PageOff: 2, PageCnt: 1}
	loc1 := EncodeColdLoc(10, 1, 1, true, 1)
	loc2 := EncodeColdLoc(11, 1, 1, true, 1)
	loc3 := EncodeColdLoc(12, 1, 1, true, 1)
	rid1 := ulid.Make()
	rid2 := ulid.Make()

	st.mu.Lock()
	acct1 := &largeRunAccounting{
		RunID:       rid1,
		ManifestLoc: loc1,
		Generation:  1,
		JumboBlocks: []BlockRef{jb},
		DeltaRefs:   []deltaBlockRef{dr},
		relocPeer:   loc2,
	}
	acct2 := &largeRunAccounting{
		RunID:         rid1,
		ManifestLoc:   loc2,
		Generation:    1,
		JumboBlocks:   []BlockRef{jb},
		DeltaRefs:     []deltaBlockRef{dr},
		relocPeer:     loc1,
		isRelocTarget: true,
	}
	st.putLargeRunLocked(loc1, acct1)
	st.putLargeRunLocked(loc2, acct2)

	// Only loc1 and its relocPeer loc2 reference jb/dr -> NOT referenced elsewhere.
	if st.isJumboReferencedElsewhereLocked(jb, loc1) {
		t.Fatal("expected jumbo NOT referenced elsewhere when only relocPeer references it")
	}
	if st.isDeltaReferencedElsewhereLocked(dr, loc1) {
		t.Fatal("expected delta NOT referenced elsewhere when only relocPeer references it")
	}

	// Add an unrelated third manifest referencing jb/dr -> NOW referenced elsewhere.
	st.putLargeRunLocked(loc3, &largeRunAccounting{
		RunID:       rid2,
		ManifestLoc: loc3,
		Generation:  1,
		JumboBlocks: []BlockRef{jb},
		DeltaRefs:   []deltaBlockRef{dr},
	})
	if !st.isJumboReferencedElsewhereLocked(jb, loc1) {
		t.Fatal("expected jumbo referenced elsewhere with loc3 present")
	}
	if !st.isDeltaReferencedElsewhereLocked(dr, loc1) {
		t.Fatal("expected delta referenced elsewhere with loc3 present")
	}

	// Remove loc1, loc2, loc3 -> refcounts drop cleanly to 0.
	st.deleteLargeRunLocked(loc1)
	st.deleteLargeRunLocked(loc2)
	st.deleteLargeRunLocked(loc3)
	if len(st.jumboRefCount) != 0 || len(st.deltaRefCount) != 0 {
		t.Fatalf("refcount leak: jumbo=%v delta=%v", st.jumboRefCount, st.deltaRefCount)
	}
	st.mu.Unlock()
}
