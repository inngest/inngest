package cold_test

import (
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func benchULID(seq uint64) ulid.ULID {
	var id ulid.ULID
	binary.BigEndian.PutUint64(id[0:8], 0x0190_0000_0000_0000+seq>>16)
	binary.BigEndian.PutUint64(id[8:16], seq+1)
	return id
}

func makeBenchBytes(seed byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((int(seed) + i*31) & 0xFF)
	}
	return b
}

func makeBenchColdRun(seq uint64, metaLen, eventsLen, stepCount, stepLen int) *cold.ColdRunData {
	steps := make([]cold.ColdStep, stepCount)
	stackIDs := make([]string, stepCount)
	for i := range steps {
		id := fmt.Sprintf("step-%04d", i)
		stackIDs[i] = id
		steps[i] = cold.ColdStep{
			ID:         id,
			Data:       makeBenchBytes(byte(i+1), stepLen),
			StackIndex: uint16(i),
			Flags:      uint16(i & 0xF),
		}
	}
	return &cold.ColdRunData{
		RunID:       benchULID(seq),
		Generation:  1,
		MetaBytes:   makeBenchBytes(0xA1, metaLen),
		EventsBytes: makeBenchBytes(0xB2, eventsLen),
		StackIDs:    stackIDs,
		Steps:       steps,
	}
}

func xorshift64(x uint64) uint64 {
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	return x
}

func BenchmarkColdFlushNormalRun(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 3 KiB normal run: 512 B meta + 512 B events + 2 x 1 KiB steps (1 x 4 KiB page).
	const logicalBytes = 512 + 512 + 2*1024
	run := makeBenchColdRun(1, 512, 512, 2, 1024)

	b.SetBytes(logicalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		run.RunID = benchULID(uint64(i + 1))
		loc, err := st.WriteRun(run)
		if err != nil {
			b.Fatalf("WriteRun: %v", err)
		}
		if loc.IsManifest() {
			b.Fatalf("expected NormalRun layout, got Manifest")
		}
	}
	b.StopTimer()
}

func BenchmarkColdFlushNormalRunBatch64(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		batchSize    = 64
		logicalBytes = 512 + 512 + 2*1024
	)
	batch := make([]*cold.ColdRunData, batchSize)
	for i := 0; i < batchSize; i++ {
		batch[i] = makeBenchColdRun(uint64(i+1), 512, 512, 2, 1024)
	}

	b.SetBytes(logicalBytes * batchSize)
	b.ReportAllocs()
	b.ResetTimer()
	seq := uint64(1)
	for i := 0; i < b.N; i++ {
		for j := 0; j < batchSize; j++ {
			batch[j].RunID = benchULID(seq)
			seq++
		}
		if _, err := st.WriteRunsBatch(batch); err != nil {
			b.Fatalf("WriteRunsBatch: %v", err)
		}
	}
	b.StopTimer()
	if sec := b.Elapsed().Seconds(); sec > 0 {
		b.ReportMetric(float64(b.N*batchSize)/sec, "runs/s")
	}
}

func BenchmarkColdFlushLargeRun(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 512 KiB large run: 1 KiB meta + 3 KiB events + 4 x 127 KiB steps -> Manifest + Jumbo block.
	const logicalBytes = 512 << 10
	run := makeBenchColdRun(1, 1<<10, 3<<10, 4, 127<<10)

	type liveEntry struct {
		id  ulid.ULID
		loc cold.ColdLoc
	}
	const ringCap = 32
	live := make([]liveEntry, 0, ringCap)

	b.SetBytes(logicalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(live) == ringCap {
			// Recycle Jumbo blocks outside the timer to bound temporary disk usage.
			b.StopTimer()
			for _, e := range live {
				if _, _, err := st.DeleteRun(e.id, 1, e.loc); err != nil {
					b.Fatalf("DeleteRun: %v", err)
				}
			}
			if _, err := st.FlushTombstones(); err != nil {
				b.Fatalf("FlushTombstones: %v", err)
			}
			live = live[:0]
			b.StartTimer()
		}
		id := benchULID(uint64(i + 1))
		run.RunID = id
		loc, err := st.WriteRun(run)
		if err != nil {
			b.Fatalf("WriteRun: %v", err)
		}
		if !loc.IsManifest() {
			b.Fatalf("expected Manifest + Jumbo layout, got NormalRun")
		}
		live = append(live, liveEntry{id: id, loc: loc})
	}
	b.StopTimer()
}

func BenchmarkColdReadMetadata(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const numRuns = 1000
	// Multi-page normal runs (~8 KiB, 2 pages) whose metadata fits in Page 0 -> 1 x 4 KiB Pread.
	runs := make([]*cold.ColdRunData, numRuns)
	for i := 0; i < numRuns; i++ {
		runs[i] = makeBenchColdRun(uint64(i+1), 512, 1024, 2, 3072)
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		b.Fatalf("WriteRunsBatch: %v", err)
	}

	// Sanity-check exact 1-page Pread before starting the timer.
	before := st.Stats()
	if _, err := st.ReadMetadata(locs[0]); err != nil {
		b.Fatalf("ReadMetadata warmup: %v", err)
	}
	after := st.Stats()
	if after.PreadCount-before.PreadCount != 1 || after.BytesRead-before.BytesRead != cold.PageSize {
		b.Fatalf("ReadMetadata issued %d preads (%d bytes), want 1 pread (%d bytes)",
			after.PreadCount-before.PreadCount, after.BytesRead-before.BytesRead, cold.PageSize)
	}

	var state uint64 = 0x9E3779B97F4A7C15
	b.SetBytes(cold.PageSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		state = xorshift64(state)
		if _, err := st.ReadMetadata(locs[state%numRuns]); err != nil {
			b.Fatalf("ReadMetadata: %v", err)
		}
	}
	b.StopTimer()
}

func BenchmarkColdReadMetadataBatch1000(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const numRuns = 1000
	runs := make([]*cold.ColdRunData, numRuns)
	for i := 0; i < numRuns; i++ {
		runs[i] = makeBenchColdRun(uint64(i+1), 512, 1024, 2, 3072)
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		b.Fatalf("WriteRunsBatch: %v", err)
	}

	b.SetBytes(numRuns * cold.PageSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := st.ReadMetadataBatch(locs)
		if err != nil || len(got) != numRuns {
			b.Fatalf("ReadMetadataBatch: len=%d err=%v", len(got), err)
		}
	}
	b.StopTimer()
}

func BenchmarkColdReadRun(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		numRuns      = 1000
		logicalBytes = 512 + 512 + 2*1024
	)
	runs := make([]*cold.ColdRunData, numRuns)
	for i := 0; i < numRuns; i++ {
		runs[i] = makeBenchColdRun(uint64(i+1), 512, 512, 2, 1024)
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		b.Fatalf("WriteRunsBatch: %v", err)
	}

	var state uint64 = 0xD1B54A32D192ED03
	b.SetBytes(logicalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		state = xorshift64(state)
		if _, err := st.ReadRun(locs[state%numRuns]); err != nil {
			b.Fatalf("ReadRun: %v", err)
		}
	}
	b.StopTimer()
}

func BenchmarkColdReadStepsWithIDs(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const (
		numRuns  = 200
		stepSize = 4096
	)
	runs := make([]*cold.ColdRunData, numRuns)
	for i := 0; i < numRuns; i++ {
		runs[i] = makeBenchColdRun(uint64(i+1), 512, 1024, 10, stepSize)
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		b.Fatalf("WriteRunsBatch: %v", err)
	}

	wantIDs := []string{"step-0002", "step-0007"}
	var state uint64 = 0x94D049BB133111EB

	b.SetBytes(int64(len(wantIDs) * stepSize))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		state = xorshift64(state)
		got, err := st.ReadStepsWithIDs(locs[state%numRuns], wantIDs)
		if err != nil {
			b.Fatalf("ReadStepsWithIDs: %v", err)
		}
		if len(got) != len(wantIDs) {
			b.Fatalf("ReadStepsWithIDs returned %d steps, want %d", len(got), len(wantIDs))
		}
	}
	b.StopTimer()
}

func BenchmarkColdDefragOneBlock(b *testing.B) {
	fs, err := sys.NewOSFileStore(b.TempDir())
	if err != nil {
		b.Fatalf("NewOSFileStore: %v", err)
	}
	st, err := cold.Open(fs, cold.WithClock(sys.NewRealClock()), cold.WithSyncIO(true))
	if err != nil {
		b.Fatalf("cold.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Each run occupies exact 4 pages (16 KiB on disk):
	//   64 live runs  = 1 MiB (~25% of 4 MiB block)
	//  188 dead runs  = 3,008 KiB (total 252 runs = 1,008 pages filling a 4 MiB block)
	const (
		liveCount     = 64
		deadCount     = 188
		pagesPerRun   = 4
		liveCopyBytes = liveCount * pagesPerRun * cold.PageSize // 1 MiB
	)

	liveLocs := make(map[ulid.ULID]cold.ColdLoc, liveCount)
	var nextSeq uint64 = 1

	// Seed the 64 live runs into the initial active block.
	liveBatch := make([]*cold.ColdRunData, liveCount)
	for i := 0; i < liveCount; i++ {
		liveBatch[i] = makeBenchColdRun(nextSeq, 512, 512, 2, 7168)
		nextSeq++
	}
	liveInitLocs, err := st.WriteRunsBatch(liveBatch)
	if err != nil {
		b.Fatalf("WriteRunsBatch live: %v", err)
	}
	for i, loc := range liveInitLocs {
		if loc.PageCnt() != pagesPerRun {
			b.Fatalf("live run pageCnt=%d, want %d", loc.PageCnt(), pagesPerRun)
		}
		liveLocs[liveBatch[i].RunID] = loc
	}

	type deadEntry struct {
		id  ulid.ULID
		loc cold.ColdLoc
	}
	dead := make([]deadEntry, deadCount)
	deadBatch := make([]*cold.ColdRunData, deadCount)
	for i := 0; i < deadCount; i++ {
		deadBatch[i] = makeBenchColdRun(1, 512, 512, 2, 7168)
	}

	// fill the current active block (already containing the 64 live runs) with 188
	// dead runs, seal it, and delete the dead runs so it sits at exact 1 MiB live (~25%).
	prepareSparseSealedBlock := func() {
		for i := 0; i < deadCount; i++ {
			deadBatch[i].RunID = benchULID(nextSeq)
			nextSeq++
		}
		deadLocs, err := st.WriteRunsBatch(deadBatch)
		if err != nil {
			b.Fatalf("WriteRunsBatch dead: %v", err)
		}
		for i, loc := range deadLocs {
			dead[i] = deadEntry{id: deadBatch[i].RunID, loc: loc}
		}
		if err := st.SealActiveBlock(); err != nil {
			b.Fatalf("SealActiveBlock: %v", err)
		}
		for _, d := range dead {
			if _, _, err := st.DeleteRun(d.id, 1, d.loc); err != nil {
				b.Fatalf("DeleteRun: %v", err)
			}
		}
		if _, err := st.FlushTombstones(); err != nil {
			b.Fatalf("FlushTombstones: %v", err)
		}
	}

	prepareSparseSealedBlock()

	cb := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, _ uint32, oldLoc cold.ColdLoc) bool {
			cur, ok := liveLocs[runID]
			return ok && cur == oldLoc
		},
		Relocate: func(runID ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			if cur, ok := liveLocs[runID]; !ok || cur != oldLoc {
				return false
			}
			liveLocs[runID] = newLoc
			return true
		},
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool {
			return false
		},
	}

	b.SetBytes(liveCopyBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 {
			b.StopTimer()
			prepareSparseSealedBlock()
			b.StartTimer()
		}
		res, err := st.DefragOneBlock(cb)
		if err != nil {
			b.Fatalf("DefragOneBlock: %v", err)
		}
		if res.RecordsRelocated != liveCount || res.BytesCopied != liveCopyBytes {
			b.Fatalf("DefragOneBlock relocated=%d bytes=%d, want %d / %d",
				res.RecordsRelocated, res.BytesCopied, liveCount, liveCopyBytes)
		}
	}
	b.StopTimer()
}
