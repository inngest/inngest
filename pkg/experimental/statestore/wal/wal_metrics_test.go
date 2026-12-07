package wal_test

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

func TestWALFsyncDurationBoundsMatchStatestoreLatencyBoundaries(t *testing.T) {
	if len(wal.FsyncDurationBoundsUS) != len(metrics.StatestoreLatencyBoundaries) {
		t.Fatalf("len(FsyncDurationBoundsUS) = %d, want %d", len(wal.FsyncDurationBoundsUS), len(metrics.StatestoreLatencyBoundaries))
	}
	for i, want := range metrics.StatestoreLatencyBoundaries {
		if got := wal.FsyncDurationBoundsUS[i]; got != int64(want) {
			t.Fatalf("FsyncDurationBoundsUS[%d] = %d, want %d", i, got, int64(want))
		}
	}
}

func TestWALStatsLZ4AndRawBatches(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7001))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Tiny payload falls below minLZ4BatchBytes -> uncompressed raw batch.
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("tiny"),
	}); err != nil {
		t.Fatalf("Append raw: %v", err)
	}

	st := w.Stats()
	if st.RawBatches != 1 || st.LZ4Batches != 0 || st.BatchesWritten != 1 {
		t.Fatalf("after tiny append: raw=%d lz4=%d total=%d, want 1/0/1",
			st.RawBatches, st.LZ4Batches, st.BatchesWritten)
	}

	// Large repetitive payload compresses well with LZ4.
	compressible := bytes.Repeat([]byte(`{"step":"alpha","status":"ok"}`), 64)
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: compressible,
	}); err != nil {
		t.Fatalf("Append lz4: %v", err)
	}

	st = w.Stats()
	if st.RawBatches != 1 || st.LZ4Batches != 1 || st.BatchesWritten != 2 {
		t.Fatalf("after compressible append: raw=%d lz4=%d total=%d, want 1/1/2",
			st.RawBatches, st.LZ4Batches, st.BatchesWritten)
	}
	if st.LZ4Batches+st.RawBatches != st.BatchesWritten {
		t.Fatalf("LZ4Batches(%d)+RawBatches(%d) != BatchesWritten(%d)",
			st.LZ4Batches, st.RawBatches, st.BatchesWritten)
	}

	// With LZ4 disabled, even highly compressible payloads increment RawBatches.
	fs2 := sim.NewSimFS(sim.NewRand(7002))
	w2, err := wal.Open(fs2, wal.WithClock(clk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Open(lz4=false): %v", err)
	}
	defer func() { _ = w2.Close() }()

	for range 3 {
		if _, err := w2.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: compressible,
		}); err != nil {
			t.Fatalf("Append(lz4=false): %v", err)
		}
	}
	st2 := w2.Stats()
	if st2.RawBatches != 3 || st2.LZ4Batches != 0 || st2.BatchesWritten != 3 {
		t.Fatalf("lz4=false: raw=%d lz4=%d total=%d, want 3/0/3",
			st2.RawBatches, st2.LZ4Batches, st2.BatchesWritten)
	}
}

func TestWALStatsSegmentsAndCurrentDiskBytes(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7003))
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	w, err := wal.Open(fs,
		wal.WithClock(clk),
		wal.WithLZ4(false),
		wal.WithSegmentBytes(2048),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Before any appends, no segment exists yet.
	st0 := w.Stats()
	if st0.Segments != 0 || st0.ActiveSegments != 0 || st0.SealedSegments != 0 || st0.CurrentDiskBytes != 0 {
		t.Fatalf("initial stats: %+v, want zero segments and disk bytes", st0)
	}

	payload := bytes.Repeat([]byte("x"), 900)
	var lastLSN uint64
	for range 8 {
		lsn, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: payload,
		})
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		lastLSN = lsn
	}

	st := w.Stats()
	if st.ActiveSegments != 1 {
		t.Fatalf("ActiveSegments = %d, want 1", st.ActiveSegments)
	}
	if st.SealedSegments < 2 {
		t.Fatalf("SealedSegments = %d, want >= 2", st.SealedSegments)
	}
	if st.Segments != st.ActiveSegments+st.SealedSegments {
		t.Fatalf("Segments(%d) != Active(%d)+Sealed(%d)", st.Segments, st.ActiveSegments, st.SealedSegments)
	}
	if st.CurrentDiskBytes <= 0 {
		t.Fatalf("CurrentDiskBytes = %d, want > 0", st.CurrentDiskBytes)
	}

	// Verify CurrentDiskBytes matches exact sum of WAL segment file sizes on disk.
	sumSegmentFiles := func() int64 {
		t.Helper()
		names, err := fs.List()
		if err != nil {
			t.Fatalf("fs.List: %v", err)
		}
		var total int64
		for _, name := range names {
			if !bytes.HasPrefix([]byte(name), []byte("wal-")) || !bytes.HasSuffix([]byte(name), []byte(".seg")) {
				continue
			}
			f, err := fs.Open(name)
			if err != nil {
				t.Fatalf("fs.Open(%s): %v", name, err)
			}
			sz, err := f.Size()
			_ = f.Close()
			if err != nil {
				t.Fatalf("Size(%s): %v", name, err)
			}
			total += sz
		}
		return total
	}

	if diskSum := sumSegmentFiles(); st.CurrentDiskBytes != diskSum {
		t.Fatalf("CurrentDiskBytes = %d, disk segment sum = %d", st.CurrentDiskBytes, diskSum)
	}

	// Checkpoint and reclaim all sealed segments; CurrentDiskBytes and SealedSegments must drop.
	if err := w.SetCheckpoint(1, lastLSN); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return lastLSN }, 0)
	if err != nil {
		t.Fatalf("Reclaim: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected reclaimed > 0")
	}

	stAfter := w.Stats()
	if stAfter.SealedSegments != 0 {
		t.Fatalf("SealedSegments after reclaim = %d, want 0", stAfter.SealedSegments)
	}
	if stAfter.ActiveSegments != 1 {
		t.Fatalf("ActiveSegments after reclaim = %d, want 1", stAfter.ActiveSegments)
	}
	if stAfter.Segments != 1 {
		t.Fatalf("Segments after reclaim = %d, want 1", stAfter.Segments)
	}
	if stAfter.CurrentDiskBytes >= st.CurrentDiskBytes {
		t.Fatalf("CurrentDiskBytes did not shrink after reclaim: before=%d after=%d", st.CurrentDiskBytes, stAfter.CurrentDiskBytes)
	}
	if diskSum := sumSegmentFiles(); stAfter.CurrentDiskBytes != diskSum {
		t.Fatalf("CurrentDiskBytes after reclaim = %d, disk segment sum = %d", stAfter.CurrentDiskBytes, diskSum)
	}
}

// clockAdvancingFS wraps a sys.FileStore so each Fdatasync advances clk by the
// configured duration, allowing deterministic verification of WAL fsync buckets.
type clockAdvancingFS struct {
	sys.FileStore
	clk     *sim.SimClock
	delayNS atomic.Int64
}

func (c *clockAdvancingFS) Open(name string) (sys.File, error) {
	f, err := c.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &clockAdvancingFile{File: f, parent: c}, nil
}

type clockAdvancingFile struct {
	sys.File
	parent *clockAdvancingFS
}

func (f *clockAdvancingFile) Fdatasync() error {
	if err := f.File.Fdatasync(); err != nil {
		return err
	}
	if d := time.Duration(f.parent.delayNS.Load()); d > 0 {
		f.parent.clk.Advance(d)
	}
	return nil
}

func TestWALFsyncDurationHistogramAndDrain(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	baseFS := sim.NewSimFS(sim.NewRand(7004))
	fs := &clockAdvancingFS{FileStore: baseFS, clk: clk}

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithLZ4(false))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	// Exercise boundary conditions across all 16 buckets:
	// - bucket 0: 0 us, 25 us
	// - bucket 1: 26 us, 50 us
	// - bucket 5: 1000 us
	// - bucket 14: 5_000_000 us
	// - bucket 15 (overflow): 5_000_001 us
	type sample struct {
		us     int64
		bucket int
	}
	samples := []sample{
		{us: 0, bucket: 0},
		{us: 25, bucket: 0},
		{us: 26, bucket: 1},
		{us: 50, bucket: 1},
		{us: 100, bucket: 2},
		{us: 250, bucket: 3},
		{us: 500, bucket: 4},
		{us: 1_000, bucket: 5},
		{us: 2_500, bucket: 6},
		{us: 5_000, bucket: 7},
		{us: 10_000, bucket: 8},
		{us: 25_000, bucket: 9},
		{us: 50_000, bucket: 10},
		{us: 100_000, bucket: 11},
		{us: 250_000, bucket: 12},
		{us: 1_000_000, bucket: 13},
		{us: 5_000_000, bucket: 14},
		{us: 5_000_001, bucket: 15},
		{us: 42, bucket: 1}, // smaller final sample to verify LastFsyncUS < MaxFsyncUS
	}

	var wantBuckets [16]uint64
	var wantMax int64
	for _, s := range samples {
		fs.delayNS.Store(s.us * int64(time.Microsecond))
		if _, err := w.Append(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: []byte("fsync-sample"),
		}); err != nil {
			t.Fatalf("Append(us=%d): %v", s.us, err)
		}
		wantBuckets[s.bucket]++
		if s.us > wantMax {
			wantMax = s.us
		}
	}

	st := w.Stats()
	if st.FsyncDurationBuckets != wantBuckets {
		t.Fatalf("Stats().FsyncDurationBuckets = %v, want %v", st.FsyncDurationBuckets, wantBuckets)
	}
	if st.LastFsyncUS != 42 {
		t.Fatalf("LastFsyncUS = %d, want 42", st.LastFsyncUS)
	}
	if st.MaxFsyncUS != wantMax {
		t.Fatalf("MaxFsyncUS = %d, want %d", st.MaxFsyncUS, wantMax)
	}

	// First drain returns exact counts since open.
	drained1 := w.DrainFsyncDurationBuckets()
	if drained1 != wantBuckets {
		t.Fatalf("first DrainFsyncDurationBuckets = %v, want %v", drained1, wantBuckets)
	}

	// Second immediate drain returns all zeros, while Stats() keeps cumulative totals.
	var zeroBuckets [16]uint64
	drained2 := w.DrainFsyncDurationBuckets()
	if drained2 != zeroBuckets {
		t.Fatalf("second DrainFsyncDurationBuckets = %v, want all zeros", drained2)
	}
	stAfterDrain := w.Stats()
	if stAfterDrain.FsyncDurationBuckets != wantBuckets {
		t.Fatalf("Stats().FsyncDurationBuckets changed after drain: got %v, want %v",
			stAfterDrain.FsyncDurationBuckets, wantBuckets)
	}

	// One more append of 750 us lands in bucket 5 (<= 1_000 us).
	fs.delayNS.Store(750 * int64(time.Microsecond))
	if _, err := w.Append(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("after-drain"),
	}); err != nil {
		t.Fatalf("Append after drain: %v", err)
	}
	var wantDelta [16]uint64
	wantDelta[5] = 1
	drained3 := w.DrainFsyncDurationBuckets()
	if drained3 != wantDelta {
		t.Fatalf("third DrainFsyncDurationBuckets = %v, want %v", drained3, wantDelta)
	}
	wantBuckets[5]++
	if got := w.Stats().FsyncDurationBuckets; got != wantBuckets {
		t.Fatalf("cumulative Stats().FsyncDurationBuckets = %v, want %v", got, wantBuckets)
	}
}

func TestWALMetricsConcurrentRace(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(7005))
	w, err := wal.Open(fs, wal.WithLZ4(true), wal.WithSegmentBytes(4096))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	var wg sync.WaitGroup
	var drainedTotal atomic.Uint64
	stop := make(chan struct{})

	// Concurrent stats & drain observers.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					st := w.Stats()
					if st.Segments != st.ActiveSegments+st.SealedSegments {
						t.Errorf("segment count mismatch: total=%d active=%d sealed=%d",
							st.Segments, st.ActiveSegments, st.SealedSegments)
					}
					if st.LZ4Batches+st.RawBatches != st.BatchesWritten {
						t.Errorf("batch count mismatch: lz4=%d raw=%d total=%d",
							st.LZ4Batches, st.RawBatches, st.BatchesWritten)
					}
					d := w.DrainFsyncDurationBuckets()
					var sum uint64
					for _, n := range d {
						sum += n
					}
					drainedTotal.Add(sum)
				}
			}
		}()
	}

	// Concurrent writers.
	var writerWG sync.WaitGroup
	for g := range 4 {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			payload := bytes.Repeat([]byte("payload-"), 32)
			for i := range 20 {
				p := payload
				if i%2 == 0 {
					p = []byte("small")
				}
				if _, err := w.Append(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: uint32(id + 1),
					Term:    1,
					Payload: p,
				}); err != nil {
					t.Errorf("Append: %v", err)
					return
				}
			}
		}(g)
	}

	writerWG.Wait()
	close(stop)
	wg.Wait()

	// Drain any residual fsync counts and verify exact conservation against BatchesWritten.
	rem := w.DrainFsyncDurationBuckets()
	var remSum uint64
	for _, n := range rem {
		remSum += n
	}
	totalDrained := drainedTotal.Load() + remSum

	st := w.Stats()
	var cumSum uint64
	for _, n := range st.FsyncDurationBuckets {
		cumSum += n
	}
	if totalDrained != uint64(st.BatchesWritten) {
		t.Fatalf("totalDrained = %d, want BatchesWritten = %d", totalDrained, st.BatchesWritten)
	}
	if cumSum != uint64(st.BatchesWritten) {
		t.Fatalf("cumSum = %d, want BatchesWritten = %d", cumSum, st.BatchesWritten)
	}
}
