package cold

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// BenchmarkColdManifestDelete10K measures DeleteRun on a RecManifest run when
// 10,000 large runs are tracked in s.largeRuns, verifying O(1) sub-microsecond
// manifest deletion.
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

	st.mu.Lock()
	for i := 0; i < bgCount; i++ {
		sid := uint64(100 + i)
		osid := uint64(100_000 + i)
		dsid := uint64(200_000 + i)
		loc := EncodeColdLoc(sid, 1, 1, true, false)
		rid := rng.NewULID(uint64(clk.NowMS()) + uint64(i))
		st.segMeta[sid] = &segMetaEntry{segID: sid, streamKind: StreamKindRunData, liveBytes: PageSize}
		st.segMeta[dsid] = &segMetaEntry{segID: dsid, streamKind: StreamKindRunDelta, liveBytes: PageSize}
		st.putLargeRunLocked(loc, &largeRunAccounting{
			RunID:                rid,
			ManifestLoc:          loc,
			ManifestAlignedBytes: PageSize,
			Generation:           2,
			OversizedSegs:        []uint64{osid},
			DeltaRefs:            []deltaSegRef{{SegID: dsid, Offset: PageSize, Length: 512, AlignedBytes: PageSize}},
		})
	}
	st.mu.Unlock()

	targetSID := uint64(1)
	targetOSID := uint64(2)
	targetDSID := uint64(3)
	targetLoc := EncodeColdLoc(targetSID, 1, 1, true, false)
	targetID := rng.NewULID(uint64(clk.NowMS()) + 999_999)

	st.mu.Lock()
	st.segMeta[targetSID] = &segMetaEntry{segID: targetSID, streamKind: StreamKindRunData, liveBytes: PageSize}
	st.segMeta[targetDSID] = &segMetaEntry{segID: targetDSID, streamKind: StreamKindRunDelta, liveBytes: PageSize}
	st.mu.Unlock()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st.mu.Lock()
		st.segMeta[targetSID].liveBytes = PageSize
		st.segMeta[targetDSID].liveBytes = PageSize
		st.pendingTombstones = st.pendingTombstones[:0]
		st.pendingFreeOversized = st.pendingFreeOversized[:0]
		st.putLargeRunLocked(targetLoc, &largeRunAccounting{
			RunID:                targetID,
			ManifestLoc:          targetLoc,
			ManifestAlignedBytes: PageSize,
			Generation:           2,
			OversizedSegs:        []uint64{targetOSID},
			DeltaRefs:            []deltaSegRef{{SegID: targetDSID, Offset: PageSize, Length: 512, AlignedBytes: PageSize}},
		})
		st.mu.Unlock()

		if _, _, err := st.DeleteRun(targetID, 3, targetLoc); err != nil {
			b.Fatalf("DeleteRun: %v", err)
		}
	}
}
