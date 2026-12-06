package cold

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func wave2TestRunData(rng *sim.Rand, tsMS uint64, gen uint32, stepSize int) *ColdRunData {
	id := rng.NewULID(tsMS)
	return &ColdRunData{
		RunID:       id,
		Generation:  gen,
		MetaBytes:   []byte(`{"id":"` + id.String() + `"}`),
		EventsBytes: []byte(`[{"name":"wave2/test"}]`),
		StackIDs:    []string{"step-1"},
		Steps: []ColdStep{
			{
				ID:   "step-1",
				Data: bytes.Repeat([]byte{byte(tsMS%251 + 1)}, stepSize),
			},
		},
	}
}

// cloneSimFS creates an independent SimFS with a byte-for-byte copy of every
// live file in src, flushed via Fdatasync + SyncDir so both stores recover from
// identical on-disk state.
func cloneSimFS(t *testing.T, src *sim.SimFS, seed uint64) *sim.SimFS {
	t.Helper()
	dst := sim.NewSimFS(sim.NewRand(seed))
	names, err := src.List()
	if err != nil {
		t.Fatalf("src.List: %v", err)
	}
	for _, name := range names {
		if _, ok := parseBlockFileName(name); !ok {
			continue
		}
		sf, err := src.Open(name)
		if err != nil {
			t.Fatalf("src.Open(%s): %v", name, err)
		}
		sz, err := sf.Size()
		if err != nil {
			_ = sf.Close()
			t.Fatalf("src.Size(%s): %v", name, err)
		}
		buf := make([]byte, sz)
		if sz > 0 {
			n, rErr := sf.Pread(buf, 0)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				_ = sf.Close()
				t.Fatalf("src.Pread(%s): %v", name, rErr)
			}
			buf = buf[:n]
		}
		_ = sf.Close()

		df, err := dst.Open(name)
		if err != nil {
			t.Fatalf("dst.Open(%s): %v", name, err)
		}
		if len(buf) > 0 {
			if _, err := df.Pwrite(buf, 0); err != nil {
				_ = df.Close()
				t.Fatalf("dst.Pwrite(%s): %v", name, err)
			}
		}
		if err := df.Fdatasync(); err != nil {
			_ = df.Close()
			t.Fatalf("dst.Fdatasync(%s): %v", name, err)
		}
		_ = df.Close()
	}
	if err := dst.SyncDir(); err != nil {
		t.Fatalf("dst.SyncDir: %v", err)
	}
	return dst
}

// TestWave2_ParallelRecoveryMatchesSequentialBitForBit populates a cold store
// with >100 sealed blocks, multiple unsealed blocks (including a torn tail),
// live + orphan + corrupt Jumbo blocks, tombstones, recycled free blocks, and
// an uncommitted <PageSize file, then recovers cloned copies with
// RecoverConcurrency(1) vs RecoverConcurrency(16) and asserts bit-for-bit
// identical RecoveredState, StoreStats, HasOnDiskBlocks, MaxTombstoneGen, and
// post-recovery disk snapshots.
func TestWave2_ParallelRecoveryMatchesSequentialBitForBit(t *testing.T) {
	rng := sim.NewRand(202601)
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	srcFS := sim.NewSimFS(rng.Derive("src"))

	st, err := Open(srcFS, WithClock(clk), WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}

	var (
		allRunIDs []ulid.ULID
		locs      = make(map[ulid.ULID]ColdLoc)
		ts        = uint64(clk.NowMS())
	)

	// 1. Create 110 sealed standard blocks with runs, overwrites, and tombstones.
	for b := 0; b < 110; b++ {
		ts++
		r1 := wave2TestRunData(rng, ts, 1, 8<<10)
		loc1, err := st.WriteRun(r1)
		if err != nil {
			t.Fatalf("WriteRun b=%d r1: %v", b, err)
		}
		allRunIDs = append(allRunIDs, r1.RunID)
		locs[r1.RunID] = loc1

		ts++
		r2 := wave2TestRunData(rng, ts, 1, 8<<10)
		loc2, err := st.WriteRun(r2)
		if err != nil {
			t.Fatalf("WriteRun b=%d r2: %v", b, err)
		}
		allRunIDs = append(allRunIDs, r2.RunID)
		locs[r2.RunID] = loc2

		// Overwrite r1 with generation 2 on every 5th block.
		if b%5 == 0 {
			r1v2 := wave2TestRunData(rng, ts+100000, 2, 12<<10)
			r1v2.RunID = r1.RunID
			loc1v2, err := st.WriteRun(r1v2)
			if err != nil {
				t.Fatalf("WriteRun overwrite b=%d: %v", b, err)
			}
			locs[r1.RunID] = loc1v2
		}

		// Delete r2 on every 3rd block so sealed blocks contain RecTombstoneBatch records.
		if b%3 == 0 {
			if _, _, err := st.DeleteRun(r2.RunID, 2, loc2); err != nil {
				t.Fatalf("DeleteRun b=%d: %v", b, err)
			}
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones b=%d: %v", b, err)
			}
		}

		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock b=%d: %v", b, err)
		}
	}

	// 2. Write 3 live Jumbo runs (> 256 KiB).
	for j := 0; j < 3; j++ {
		ts++
		rj := wave2TestRunData(rng, ts, 1, 512<<10)
		locJ, err := st.WriteRun(rj)
		if err != nil {
			t.Fatalf("WriteRun jumbo %d: %v", j, err)
		}
		allRunIDs = append(allRunIDs, rj.RunID)
		locs[rj.RunID] = locJ
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock after jumbos: %v", err)
	}

	// 3. Write one more run and leave its block unsealed (activeBlock).
	ts++
	activeRun := wave2TestRunData(rng, ts, 1, 16<<10)
	activeLoc, err := st.WriteRun(activeRun)
	if err != nil {
		t.Fatalf("WriteRun active: %v", err)
	}
	allRunIDs = append(allRunIDs, activeRun.RunID)
	locs[activeRun.RunID] = activeLoc

	activeBID := activeLoc.BlockID()
	st.AbandonAfterCrash()

	// Append a torn tail page onto the active unsealed block to exercise
	// forward-scan + truncation + re-dirtying during recovery.
	af, err := srcFS.Open(blockFileName(activeBID))
	if err != nil {
		t.Fatalf("open active block for torn tail: %v", err)
	}
	asz, _ := af.Size()
	torn := bytes.Repeat([]byte{0xAB}, PageSize)
	if _, err := af.Pwrite(torn, asz); err != nil {
		t.Fatalf("write torn tail: %v", err)
	}
	_ = af.Fdatasync()
	_ = af.Close()

	// 4. Inject synthetic edge-case block files directly into srcFS:
	//    - Free recycled block (size == PageSize, Flags == 0)
	//    - Uncommitted short file (size < PageSize)
	//    - Orphan valid Jumbo block (unreferenced by any Manifest -> reclaimed)
	//    - Corrupt Jumbo block (bad PayloadCRC32C -> reclaimed)
	nextID := uint32(500)

	// 4a. Empty free block.
	freeID := nextID
	nextID++
	ff, err := srcFS.Open(blockFileName(freeID))
	if err != nil {
		t.Fatalf("open free block: %v", err)
	}
	freePage0 := make([]byte, PageSize)
	encodeBlockHeader(freePage0, BlockHeader{
		Version:    FormatVersion,
		Flags:      0,
		BlockID:    freeID,
		BlockEpoch: 3,
	})
	_, _ = ff.Pwrite(freePage0, 0)
	_ = ff.Fdatasync()
	_ = ff.Close()

	// 4b. Uncommitted <PageSize file.
	uncommID := nextID
	nextID++
	uf, err := srcFS.Open(blockFileName(uncommID))
	if err != nil {
		t.Fatalf("open uncommitted block: %v", err)
	}
	_, _ = uf.Pwrite(make([]byte, 512), 0)
	_ = uf.Fdatasync()
	_ = uf.Close()

	// 4c. Valid orphan Jumbo block.
	orphanJumboID := nextID
	nextID++
	ojf, err := srcFS.Open(blockFileName(orphanJumboID))
	if err != nil {
		t.Fatalf("open orphan jumbo: %v", err)
	}
	ojPayload := bytes.Repeat([]byte("O"), 16<<10)
	ojBuf := make([]byte, PageSize+len(ojPayload))
	encodeBlockHeader(ojBuf[:PageSize], BlockHeader{
		Version:       FormatVersion,
		Flags:         FlagBlockJumbo,
		BlockID:       orphanJumboID,
		BlockEpoch:    1,
		RunID:         rng.NewULID(ts + 500),
		Generation:    1,
		StepSpanSeq:   0,
		StepSpanCount: 1,
		PayloadLen:    uint32(len(ojPayload)),
		PayloadCRC32C: crc32c(ojPayload),
	})
	copy(ojBuf[PageSize:], ojPayload)
	_, _ = ojf.Pwrite(ojBuf, 0)
	_ = ojf.Fdatasync()
	_ = ojf.Close()

	// 4d. Corrupt Jumbo block (CRC mismatch).
	corruptJumboID := nextID
	cjf, err := srcFS.Open(blockFileName(corruptJumboID))
	if err != nil {
		t.Fatalf("open corrupt jumbo: %v", err)
	}
	cjBuf := make([]byte, PageSize+len(ojPayload))
	encodeBlockHeader(cjBuf[:PageSize], BlockHeader{
		Version:       FormatVersion,
		Flags:         FlagBlockJumbo,
		BlockID:       corruptJumboID,
		BlockEpoch:    2,
		RunID:         rng.NewULID(ts + 501),
		Generation:    1,
		StepSpanSeq:   0,
		StepSpanCount: 1,
		PayloadLen:    uint32(len(ojPayload)),
		PayloadCRC32C: crc32c(ojPayload) ^ 0xFFFFFFFF,
	})
	copy(cjBuf[PageSize:], ojPayload)
	_, _ = cjf.Pwrite(cjBuf, 0)
	_ = cjf.Fdatasync()
	_ = cjf.Close()

	if err := srcFS.SyncDir(); err != nil {
		t.Fatalf("srcFS.SyncDir: %v", err)
	}

	// Clone identical disk images for QD=1 and QD=16 recovery.
	fs1 := cloneSimFS(t, srcFS, 202602)
	fs16 := cloneSimFS(t, srcFS, 202602)

	st1, err := Open(fs1, WithClock(clk), WithSyncIO(true), WithRecoverConcurrency(1))
	if err != nil {
		t.Fatalf("Open st1: %v", err)
	}
	defer func() { _ = st1.Close() }()

	rec1, err := st1.Recover()
	if err != nil {
		t.Fatalf("st1.Recover: %v", err)
	}

	st16, err := Open(fs16, WithClock(clk), WithSyncIO(true), WithRecoverConcurrency(16))
	if err != nil {
		t.Fatalf("Open st16: %v", err)
	}
	defer func() { _ = st16.Close() }()

	rec16, err := st16.Recover()
	if err != nil {
		t.Fatalf("st16.Recover: %v", err)
	}

	// Sanity check we exercised all block categories.
	if rec16.SealedBlocksScanned < 110 {
		t.Fatalf("expected >= 110 sealed blocks scanned, got %d", rec16.SealedBlocksScanned)
	}
	if rec16.UnsealedBlocksScanned < 1 {
		t.Fatalf("expected >= 1 unsealed blocks scanned, got %d", rec16.UnsealedBlocksScanned)
	}
	if rec16.OrphanJumboReclaimed != 2 {
		t.Fatalf("expected 2 reclaimed jumbos (1 orphan + 1 corrupt), got %d", rec16.OrphanJumboReclaimed)
	}

	// Assert bit-for-bit identical RecoveredState.
	if rec1.SealedBlocksScanned != rec16.SealedBlocksScanned ||
		rec1.UnsealedBlocksScanned != rec16.UnsealedBlocksScanned ||
		rec1.OrphanJumboReclaimed != rec16.OrphanJumboReclaimed {
		t.Fatalf("scan counts mismatch: seq=%+v par=%+v", rec1, rec16)
	}
	if !reflect.DeepEqual(rec1.LiveRuns, rec16.LiveRuns) {
		t.Fatalf("LiveRuns mismatch: len(seq)=%d len(par)=%d", len(rec1.LiveRuns), len(rec16.LiveRuns))
	}
	if !reflect.DeepEqual(rec1.Tombstones, rec16.Tombstones) {
		t.Fatalf("Tombstones mismatch: len(seq)=%d len(par)=%d", len(rec1.Tombstones), len(rec16.Tombstones))
	}
	if len(rec1.TombstoneTargets) != len(rec16.TombstoneTargets) {
		t.Fatalf("TombstoneTargets len mismatch: seq=%d par=%d", len(rec1.TombstoneTargets), len(rec16.TombstoneTargets))
	}
	for id, refs1 := range rec1.TombstoneTargets {
		refs16 := rec16.TombstoneTargets[id]
		if !reflect.DeepEqual(refs1, refs16) {
			t.Fatalf("TombstoneTargets[%s] mismatch: seq=%v par=%v", id, refs1, refs16)
		}
	}

	// Assert identical StoreStats (ignoring BytesRead/PreadCount if equal too; check all!).
	stats1 := st1.Stats()
	stats16 := st16.Stats()
	if stats1 != stats16 {
		t.Fatalf("StoreStats mismatch:\n  seq=%+v\n  par=%+v", stats1, stats16)
	}

	// Assert identical HasOnDiskBlocks & MaxTombstoneGen for every run.
	for _, id := range allRunIDs {
		if st1.HasOnDiskBlocks(id) != st16.HasOnDiskBlocks(id) {
			t.Fatalf("HasOnDiskBlocks(%s) mismatch: seq=%v par=%v", id, st1.HasOnDiskBlocks(id), st16.HasOnDiskBlocks(id))
		}
		if st1.MaxTombstoneGen(id) != st16.MaxTombstoneGen(id) {
			t.Fatalf("MaxTombstoneGen(%s) mismatch: seq=%d par=%d", id, st1.MaxTombstoneGen(id), st16.MaxTombstoneGen(id))
		}
	}

	// Assert post-recovery durable disk contents are byte-for-byte identical.
	snap1 := fs1.DurableSnapshot()
	snap16 := fs16.DurableSnapshot()
	if !reflect.DeepEqual(snap1, snap16) {
		t.Fatalf("post-recovery DurableSnapshot mismatch: files seq=%d par=%d", len(snap1), len(snap16))
	}
}

// delayedReadFS wraps a FileStore and injects wall-clock latency on Pread to
// verify bounded-QD parallel recovery speedup and concurrency caps.
type delayedReadFS struct {
	inner      sys.FileStore
	preadDelay time.Duration
	inFlight   atomic.Int32
	maxInFlight atomic.Int32
}

func (d *delayedReadFS) Open(name string) (sys.File, error) {
	f, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &delayedReadFile{File: f, parent: d}, nil
}
func (d *delayedReadFS) Remove(name string) error          { return d.inner.Remove(name) }
func (d *delayedReadFS) Rename(oldName, newName string) error { return d.inner.Rename(oldName, newName) }
func (d *delayedReadFS) List() ([]string, error)           { return d.inner.List() }
func (d *delayedReadFS) SyncDir() error                    { return d.inner.SyncDir() }

type delayedReadFile struct {
	sys.File
	parent *delayedReadFS
}

func (f *delayedReadFile) Pread(p []byte, off int64) (int, error) {
	cur := f.parent.inFlight.Add(1)
	for {
		prev := f.parent.maxInFlight.Load()
		if cur <= prev || f.parent.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(f.parent.preadDelay)
	f.parent.inFlight.Add(-1)
	return f.File.Pread(p, off)
}

func TestWave2_ParallelRecoverySpeedupUnderLatency(t *testing.T) {
	rng := sim.NewRand(202603)
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimFS(rng.Derive("disk"))

	st, err := Open(baseFS, WithClock(clk), WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const numBlocks = 64
	ts := uint64(clk.NowMS())
	for i := 0; i < numBlocks; i++ {
		ts++
		if _, err := st.WriteRun(wave2TestRunData(rng, ts, 1, 4<<10)); err != nil {
			t.Fatalf("WriteRun %d: %v", i, err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock %d: %v", i, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	const delay = 2 * time.Millisecond

	// QD=1 recovery.
	dfs1 := &delayedReadFS{inner: cloneSimFS(t, baseFS, 202604), preadDelay: delay}
	st1, err := Open(dfs1, WithClock(clk), WithSyncIO(true), WithRecoverConcurrency(1))
	if err != nil {
		t.Fatalf("Open st1: %v", err)
	}
	start1 := time.Now()
	rec1, err := st1.Recover()
	dur1 := time.Since(start1)
	_ = st1.Close()
	if err != nil {
		t.Fatalf("Recover(1): %v", err)
	}
	if dfs1.maxInFlight.Load() != 1 {
		t.Fatalf("QD=1 expected maxInFlight=1, got %d", dfs1.maxInFlight.Load())
	}

	// QD=16 recovery.
	dfs16 := &delayedReadFS{inner: cloneSimFS(t, baseFS, 202604), preadDelay: delay}
	st16, err := Open(dfs16, WithClock(clk), WithSyncIO(true), WithRecoverConcurrency(16))
	if err != nil {
		t.Fatalf("Open st16: %v", err)
	}
	start16 := time.Now()
	rec16, err := st16.Recover()
	dur16 := time.Since(start16)
	_ = st16.Close()
	if err != nil {
		t.Fatalf("Recover(16): %v", err)
	}

	if len(rec1.LiveRuns) != numBlocks || len(rec16.LiveRuns) != numBlocks {
		t.Fatalf("live runs mismatch: seq=%d par=%d want=%d", len(rec1.LiveRuns), len(rec16.LiveRuns), numBlocks)
	}
	peak := dfs16.maxInFlight.Load()
	if peak < 8 || peak > 16 {
		t.Fatalf("QD=16 expected 8 <= maxInFlight <= 16, got %d", peak)
	}
	// Expect at least 4x wall-clock speedup (ideal ~16x).
	if dur16*4 > dur1 {
		t.Fatalf("expected QD=16 recovery (%v) to be >=4x faster than QD=1 (%v)", dur16, dur1)
	}
}

// gatingOpenFS tracks per-file Open counts and optionally pauses Open on a
// target filename to test singleflight deduplication and Close() races.
type gatingOpenFS struct {
	inner     sys.FileStore
	mu        sync.Mutex
	openCount map[string]int

	gateName string
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func newGatingOpenFS(inner sys.FileStore) *gatingOpenFS {
	return &gatingOpenFS{
		inner:     inner,
		openCount: make(map[string]int),
	}
}

func (g *gatingOpenFS) Open(name string) (sys.File, error) {
	g.mu.Lock()
	g.openCount[name]++
	gate := g.gateName == name
	entered := g.entered
	release := g.release
	g.mu.Unlock()

	if gate {
		g.once.Do(func() {
			if entered != nil {
				close(entered)
			}
		})
		if release != nil {
			<-release
		}
	}
	return g.inner.Open(name)
}

func (g *gatingOpenFS) countFor(name string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.openCount[name]
}

func (g *gatingOpenFS) Remove(name string) error             { return g.inner.Remove(name) }
func (g *gatingOpenFS) Rename(oldName, newName string) error { return g.inner.Rename(oldName, newName) }
func (g *gatingOpenFS) List() ([]string, error)              { return g.inner.List() }
func (g *gatingOpenFS) SyncDir() error                       { return g.inner.SyncDir() }

func TestWave2_LRUHandleCacheEvictionSingleflightAndCloseRace(t *testing.T) {
	t.Run("O1IdleHeadEvictionOrder", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(202610))
		gfs := newGatingOpenFS(fs)
		st, err := Open(gfs, WithMaxOpenHandles(4), WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Acquire & release blocks 1..4 -> idle list head=1 (LRU) .. tail=4 (MRU).
		for id := uint32(1); id <= 4; id++ {
			h, err := st.acquireHandle(id)
			if err != nil {
				t.Fatalf("acquire %d: %v", id, err)
			}
			st.releaseHandle(h)
		}
		// Touch block 1 -> moves to MRU tail, so idle list becomes [2, 3, 4, 1].
		h1, err := st.acquireHandle(1)
		if err != nil {
			t.Fatalf("re-acquire 1: %v", err)
		}
		st.releaseHandle(h1)

		// Acquiring block 5 MUST evict block 2 (idle head), keeping 1, 3, 4, 5.
		h5, err := st.acquireHandle(5)
		if err != nil {
			t.Fatalf("acquire 5: %v", err)
		}
		st.releaseHandle(h5)

		st.handleMu.Lock()
		_, has1 := st.handles[1]
		_, has2 := st.handles[2]
		_, has3 := st.handles[3]
		_, has4 := st.handles[4]
		_, has5 := st.handles[5]
		headID := st.idleHead.blockID
		tailID := st.idleTail.blockID
		count := len(st.handles)
		st.handleMu.Unlock()

		if count != 4 || !has1 || has2 || !has3 || !has4 || !has5 {
			t.Fatalf("unexpected handle cache contents: count=%d has={1:%v 2:%v 3:%v 4:%v 5:%v}",
				count, has1, has2, has3, has4, has5)
		}
		if headID != 3 || tailID != 5 {
			t.Fatalf("expected idleHead=3 idleTail=5, got head=%d tail=%d", headID, tailID)
		}
		if open := fs.Stats().OpenHandles; open != 4 {
			t.Fatalf("expected 4 open handles in SimFS, got %d", open)
		}
	})

	t.Run("SingleflightZeroDuplicateFDs", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(202611))
		gfs := newGatingOpenFS(fs)
		gfs.gateName = blockFileName(7)
		gfs.entered = make(chan struct{})
		gfs.release = make(chan struct{})

		st, err := Open(gfs, WithMaxOpenHandles(16), WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const callers = 16
		results := make([]*cachedHandle, callers)
		errs := make([]error, callers)
		var wg sync.WaitGroup
		wg.Add(callers)
		for i := 0; i < callers; i++ {
			idx := i
			go func() {
				defer wg.Done()
				h, err := st.acquireHandle(7)
				results[idx] = h
				errs[idx] = err
			}()
		}

		// Wait until the singleflight leader enters fs.Open, give peers a moment
		// to block on oe.done, then release the gate.
		<-gfs.entered
		time.Sleep(15 * time.Millisecond)
		close(gfs.release)
		wg.Wait()

		if got := gfs.countFor(blockFileName(7)); got != 1 {
			t.Fatalf("expected exactly 1 fs.Open call (singleflight), got %d", got)
		}
		first := results[0]
		for i := 0; i < callers; i++ {
			if errs[i] != nil {
				t.Fatalf("caller %d err: %v", i, errs[i])
			}
			if results[i] != first {
				t.Fatalf("caller %d got distinct handle pointer (duplicate FD)", i)
			}
			st.releaseHandle(results[i])
		}
		if open := fs.Stats().OpenHandles; open != 1 {
			t.Fatalf("expected 1 cached open handle, got %d", open)
		}
	})

	t.Run("ConcurrentStress4xCapUnderRace", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(202612))
		const maxHandles = 16
		const numBlocks = maxHandles * 4
		st, err := Open(fs, WithMaxOpenHandles(maxHandles), WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Seed 64 small block files.
		page := make([]byte, PageSize)
		for id := uint32(1); id <= numBlocks; id++ {
			h, err := st.acquireHandle(id)
			if err != nil {
				t.Fatalf("seed acquire %d: %v", id, err)
			}
			if _, err := st.io.Pwrite(h.file, page, 0); err != nil {
				st.releaseHandle(h)
				t.Fatalf("seed write %d: %v", id, err)
			}
			st.releaseHandle(h)
		}

		var wg sync.WaitGroup
		const workers = 32
		errCh := make(chan error, workers)
		for w := 0; w < workers; w++ {
			wid := w
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, PageSize)
				for iter := 0; iter < 150; iter++ {
					bid := uint32((wid*37+iter*13)%numBlocks) + 1
					h, err := st.acquireHandle(bid)
					if err != nil {
						errCh <- fmt.Errorf("acquire(%d): %w", bid, err)
						return
					}
					if _, err := st.io.Pread(h.file, buf, 0); err != nil {
						st.releaseHandle(h)
						errCh <- fmt.Errorf("pread(%d): %w", bid, err)
						return
					}
					st.releaseHandle(h)
					if iter%29 == 0 {
						st.evictHandle(bid)
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("stress error: %v", err)
		}

		if open := fs.Stats().OpenHandles; open > maxHandles {
			t.Fatalf("expected quiescent OpenHandles <= %d, got %d", maxHandles, open)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if open := fs.Stats().OpenHandles; open != 0 {
			t.Fatalf("expected 0 OpenHandles after Close, got %d", open)
		}
	})

	t.Run("CleanCloseDuringConcurrentOpen", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(202613))
		gfs := newGatingOpenFS(fs)
		gfs.gateName = blockFileName(10)
		gfs.entered = make(chan struct{})
		gfs.release = make(chan struct{})

		st, err := Open(gfs, WithMaxOpenHandles(8), WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		openErrCh := make(chan error, 1)
		go func() {
			h, err := st.acquireHandle(10)
			if err == nil {
				st.releaseHandle(h)
			}
			openErrCh <- err
		}()

		<-gfs.entered

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- st.Close()
		}()

		// Give Close() time to enter closeAllHandles and wait on oe.done.
		time.Sleep(15 * time.Millisecond)
		close(gfs.release)

		if err := <-closeErrCh; err != nil {
			t.Fatalf("Close err: %v", err)
		}
		if err := <-openErrCh; !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("expected ErrStoreClosed for raced acquireHandle, got %v", err)
		}
		// Immediately upon Close() returning, the raced FD must already be closed.
		if open := fs.Stats().OpenHandles; open != 0 {
			t.Fatalf("FD leak after Close() during concurrent Open: OpenHandles=%d", open)
		}
	})
}

type adviseCall struct {
	filename string
	off      int64
	length   int64
}

// advisingSpyFS wraps a FileStore so files implement sys.PageCacheAdviser and
// records all AdviseDontNeed and SyncDir invocations.
type advisingSpyFS struct {
	inner       sys.FileStore
	mu          sync.Mutex
	adviseCalls []adviseCall
	syncDirCnt  atomic.Int64
}

func newAdvisingSpyFS(inner sys.FileStore) *advisingSpyFS {
	return &advisingSpyFS{inner: inner}
}

func (a *advisingSpyFS) Open(name string) (sys.File, error) {
	f, err := a.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &advisingSpyFile{File: f, parent: a, name: name}, nil
}

func (a *advisingSpyFS) Remove(name string) error             { return a.inner.Remove(name) }
func (a *advisingSpyFS) Rename(oldName, newName string) error { return a.inner.Rename(oldName, newName) }
func (a *advisingSpyFS) List() ([]string, error)              { return a.inner.List() }
func (a *advisingSpyFS) SyncDir() error {
	a.syncDirCnt.Add(1)
	return a.inner.SyncDir()
}

func (a *advisingSpyFS) snapshotAdvise() []adviseCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]adviseCall, len(a.adviseCalls))
	copy(out, a.adviseCalls)
	return out
}

func (a *advisingSpyFS) resetAdvise() {
	a.mu.Lock()
	a.adviseCalls = nil
	a.mu.Unlock()
}

type advisingSpyFile struct {
	sys.File
	parent *advisingSpyFS
	name   string
}

var _ sys.PageCacheAdviser = (*advisingSpyFile)(nil)

func (f *advisingSpyFile) AdviseDontNeed(off, length int64) error {
	f.parent.mu.Lock()
	f.parent.adviseCalls = append(f.parent.adviseCalls, adviseCall{
		filename: f.name,
		off:      off,
		length:   length,
	})
	f.parent.mu.Unlock()
	return nil
}

func TestWave2_ConcurrentWriteBlockFileBatchedSyncDirAndAdviseSpy(t *testing.T) {
	rng := sim.NewRand(202620)
	clk := sim.NewSimClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))

	srcBase := sim.NewSimFS(rng.Derive("src"))
	srcSpy := newAdvisingSpyFS(srcBase)
	src, err := Open(srcSpy, WithClock(clk), WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer func() { _ = src.Close() }()

	// Create 32 sealed standard blocks + 1 Jumbo block (also delete 1 run in block 1 for defrag test).
	const numStdBlocks = 32
	var liveRuns []ulid.ULID
	locs := make(map[ulid.ULID]ColdLoc)
	ts := uint64(clk.NowMS())
	for i := 0; i < numStdBlocks; i++ {
		ts++
		r := wave2TestRunData(rng, ts, 1, 8<<10)
		loc, err := src.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun %d: %v", i, err)
		}
		liveRuns = append(liveRuns, r.RunID)
		locs[r.RunID] = loc
		if err := src.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock %d: %v", i, err)
		}
	}
	// Verify AdviseDontNeed(0, 0) was called on sealed blocks.
	sealAdvise := srcSpy.snapshotAdvise()
	advisedWholeFile := make(map[string]bool)
	for _, c := range sealAdvise {
		if c.off == 0 && c.length == 0 {
			advisedWholeFile[c.filename] = true
		}
	}
	if len(advisedWholeFile) < numStdBlocks {
		t.Fatalf("expected >= %d sealed blocks advised (0,0), got %d", numStdBlocks, len(advisedWholeFile))
	}

	// Write a Jumbo run and verify AdviseDontNeed(0, 0) on the Jumbo block.
	srcSpy.resetAdvise()
	ts++
	jumboRun := wave2TestRunData(rng, ts, 1, 512<<10)
	jumboLoc, err := src.WriteRun(jumboRun)
	if err != nil {
		t.Fatalf("WriteRun jumbo: %v", err)
	}
	liveRuns = append(liveRuns, jumboRun.RunID)
	locs[jumboRun.RunID] = jumboLoc
	jumboAdvise := srcSpy.snapshotAdvise()
	foundJumboAdvise := false
	for _, c := range jumboAdvise {
		if c.off == 0 && c.length == 0 {
			foundJumboAdvise = true
			break
		}
	}
	if !foundJumboAdvise {
		t.Fatalf("expected AdviseDontNeed(0,0) after writing Jumbo block, got %v", jumboAdvise)
	}

	// Defrag a sparse sealed block and verify AdviseDontNeed on source block.
	srcSpy.resetAdvise()
	if _, err := src.DefragOneBlock(DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc ColdLoc) bool {
			return locs[runID] == oldLoc
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc ColdLoc) bool {
			if locs[runID] != oldLoc {
				return false
			}
			locs[runID] = newLoc
			return true
		},
	}); err != nil {
		t.Fatalf("DefragOneBlock: %v", err)
	}
	if len(srcSpy.snapshotAdvise()) == 0 {
		t.Fatalf("expected AdviseDontNeed calls during DefragOneBlock")
	}

	// Snapshot all blocks from src.
	blocks, unpin, err := src.SnapshotBlocks()
	if err != nil {
		t.Fatalf("SnapshotBlocks: %v", err)
	}
	defer unpin()
	if len(blocks) < numStdBlocks {
		t.Fatalf("expected >= %d snapshotted blocks, got %d", numStdBlocks, len(blocks))
	}

	// Read all blocks from src via ReadBlockChunk and verify chunk-level AdviseDontNeed(off, n).
	srcSpy.resetAdvise()
	rawBlocks := make([]RawBlockData, len(blocks))
	const chunkSz = 256 << 10
	for i, bi := range blocks {
		data := make([]byte, bi.Size)
		var off int64
		for off < bi.Size {
			end := off + chunkSz
			if end > bi.Size {
				end = bi.Size
			}
			n, rErr := src.ReadBlockChunk(bi.Filename, off, data[off:end])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadBlockChunk %s@%d: %v", bi.Filename, off, rErr)
			}
			if n == 0 {
				break
			}
			off += int64(n)
		}
		rawBlocks[i] = RawBlockData{Filename: bi.Filename, Data: data}
	}
	readAdvise := srcSpy.snapshotAdvise()
	if len(readAdvise) < len(blocks) {
		t.Fatalf("expected >= %d ReadBlockChunk AdviseDontNeed calls, got %d", len(blocks), len(readAdvise))
	}
	for _, c := range readAdvise {
		if c.length <= 0 {
			t.Fatalf("expected positive chunk length in ReadBlockChunk AdviseDontNeed, got %+v", c)
		}
	}

	// Install all blocks CONCURRENTLY into destination store using WriteBlockFile + FinalizeBlockFile.
	dstBase := sim.NewSimFS(rng.Derive("dst"))
	dstSpy := newAdvisingSpyFS(dstBase)
	dst, err := Open(dstSpy, WithClock(clk), WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer func() { _ = dst.Close() }()

	if err := dst.Wipe(); err != nil {
		t.Fatalf("dst.Wipe: %v", err)
	}
	syncBefore := dstSpy.syncDirCnt.Load()
	dstSpy.resetAdvise()

	var wg sync.WaitGroup
	errCh := make(chan error, len(rawBlocks))
	for _, rb := range rawBlocks {
		b := rb
		wg.Add(1)
		go func() {
			defer wg.Done()
			for off := int64(0); off < int64(len(b.Data)); off += chunkSz {
				end := off + chunkSz
				if end > int64(len(b.Data)) {
					end = int64(len(b.Data))
				}
				if err := dst.WriteBlockFile(b.Filename, off, b.Data[off:end]); err != nil {
					errCh <- fmt.Errorf("WriteBlockFile %s@%d: %w", b.Filename, off, err)
					return
				}
			}
			if err := dst.FinalizeBlockFile(b.Filename); err != nil {
				errCh <- fmt.Errorf("FinalizeBlockFile %s: %w", b.Filename, err)
				return
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent snapshot install error: %v", err)
	}

	// Assert ZERO per-block SyncDir calls during WriteBlockFile + FinalizeBlockFile!
	if got := dstSpy.syncDirCnt.Load() - syncBefore; got != 0 {
		t.Fatalf("expected 0 SyncDir calls during concurrent WriteBlockFile+FinalizeBlockFile, got %d", got)
	}

	// Assert AdviseDontNeed(0, 0) was called on every finalized block file!
	finAdvise := make(map[string]bool)
	for _, c := range dstSpy.snapshotAdvise() {
		if c.off == 0 && c.length == 0 {
			finAdvise[c.filename] = true
		}
	}
	for _, rb := range rawBlocks {
		if !finAdvise[rb.Filename] {
			t.Fatalf("expected AdviseDontNeed(0, 0) on finalized block %s", rb.Filename)
		}
	}

	// Call SyncColdDir() -> assert EXACTLY 1 SyncDir call!
	if err := dst.SyncColdDir(); err != nil {
		t.Fatalf("SyncColdDir: %v", err)
	}
	if got := dstSpy.syncDirCnt.Load() - syncBefore; got != 1 {
		t.Fatalf("expected exactly 1 SyncDir after SyncColdDir(), got %d", got)
	}

	// Call ResetAndRecover() -> assert EXACTLY 1 SyncDir call during recovery
	// AND AdviseDontNeed(0, 0) called on recovered blocks!
	syncBeforeRecover := dstSpy.syncDirCnt.Load()
	dstSpy.resetAdvise()
	recovered, err := dst.ResetAndRecover()
	if err != nil {
		t.Fatalf("ResetAndRecover: %v", err)
	}
	if got := dstSpy.syncDirCnt.Load() - syncBeforeRecover; got != 1 {
		t.Fatalf("expected exactly 1 SyncDir during ResetAndRecover(), got %d", got)
	}
	recAdvise := make(map[string]bool)
	for _, c := range dstSpy.snapshotAdvise() {
		if c.off == 0 && c.length == 0 {
			recAdvise[c.filename] = true
		}
	}
	for _, rb := range rawBlocks {
		if !recAdvise[rb.Filename] {
			t.Fatalf("expected AdviseDontNeed(0, 0) during recovery scan of %s", rb.Filename)
		}
	}

	// Verify all live runs recovered cleanly.
	gotIDs := make([]ulid.ULID, 0, len(recovered))
	for _, rr := range recovered {
		gotIDs = append(gotIDs, rr.RunID)
	}
	wantIDs := append([]ulid.ULID(nil), liveRuns...)
	sort.Slice(gotIDs, func(i, j int) bool { return gotIDs[i].Compare(gotIDs[j]) < 0 })
	sort.Slice(wantIDs, func(i, j int) bool { return wantIDs[i].Compare(wantIDs[j]) < 0 })
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("recovered run set mismatch: got %d want %d", len(gotIDs), len(wantIDs))
	}

	// Verify InstallSnapshotBlocks performs exactly 2 SyncDirs total (1 in Wipe + 1 batched at end).
	dst2Base := sim.NewSimFS(rng.Derive("dst2"))
	dst2Spy := newAdvisingSpyFS(dst2Base)
	dst2, err := Open(dst2Spy, WithClock(clk), WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open dst2: %v", err)
	}
	defer func() { _ = dst2.Close() }()
	if err := dst2.InstallSnapshotBlocks(rawBlocks); err != nil {
		t.Fatalf("InstallSnapshotBlocks: %v", err)
	}
	if got := dst2Spy.syncDirCnt.Load(); got != 2 {
		t.Fatalf("expected exactly 2 SyncDirs in InstallSnapshotBlocks (Wipe + batched end), got %d", got)
	}
}

func BenchmarkWave2_LRUHandleCacheHit256(b *testing.B) {
	fs := sim.NewSimFS(sim.NewRand(202630))
	st, err := Open(fs, WithMaxOpenHandles(256), WithSyncIO(true))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	for id := uint32(1); id <= 256; id++ {
		h, err := st.acquireHandle(id)
		if err != nil {
			b.Fatalf("acquire %d: %v", id, err)
		}
		st.releaseHandle(h)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bid := uint32(i&255) + 1
		h, err := st.acquireHandle(bid)
		if err != nil {
			b.Fatalf("acquire %d: %v", bid, err)
		}
		st.releaseHandle(h)
	}
}
