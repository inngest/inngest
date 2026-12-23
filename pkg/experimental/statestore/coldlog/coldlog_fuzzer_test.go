package coldlog

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	fuzzStreamImmediate   StreamKind = 1
	fuzzStreamFutureShort StreamKind = 2
	fuzzStreamFutureLong  StreamKind = 3
	fuzzStreamHeavy       StreamKind = 4
)

var fuzzStreamKinds = []StreamKind{
	fuzzStreamImmediate,
	fuzzStreamFutureShort,
	fuzzStreamFutureLong,
	fuzzStreamHeavy,
}

func coldlogFuzzEnvInt(name string, def int) int {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func coldlogFuzzTraceEnabled() bool {
	return os.Getenv("COLDLOG_FUZZ_TRACE") == "1"
}

// faultInjectFS wraps a *sim.SimFS to inject targeted transient or fatal I/O
// errors on Pwrite, Fdatasync, SyncDir, Rename, and Remove while preserving
// sys.FileStore, sys.Locker, and sys.DiskSpaceProvider.
type faultInjectFS struct {
	disk *sim.SimFS

	mu sync.Mutex

	pwriteErr      error
	pwriteSkip     int
	pwriteRemain   int
	fdatasyncErr   error
	fdatasyncSkip  int
	fdatasyncRem   int
	fdatasyncGate  bool // if true, inject via disk.InjectSyncError for Linux fsyncgate semantics
	syncDirErr     error
	syncDirSkip    int
	syncDirRemain  int
	renameErr      error
	renameSkip     int
	renameRemain   int
	removeErr      error
	removeSkip     int
	removeRemain   int
	firedCount     int64
}

var (
	_ sys.FileStore         = (*faultInjectFS)(nil)
	_ sys.Locker            = (*faultInjectFS)(nil)
	_ sys.DiskSpaceProvider = (*faultInjectFS)(nil)
)

func newFaultInjectFS(disk *sim.SimFS) *faultInjectFS {
	return &faultInjectFS{disk: disk}
}

func (f *faultInjectFS) ClearFaults() {
	f.mu.Lock()
	f.pwriteErr = nil
	f.pwriteSkip = 0
	f.pwriteRemain = 0
	f.fdatasyncErr = nil
	f.fdatasyncSkip = 0
	f.fdatasyncRem = 0
	f.fdatasyncGate = false
	f.syncDirErr = nil
	f.syncDirSkip = 0
	f.syncDirRemain = 0
	f.renameErr = nil
	f.renameSkip = 0
	f.renameRemain = 0
	f.removeErr = nil
	f.removeSkip = 0
	f.removeRemain = 0
	f.mu.Unlock()
	f.disk.ClearFaults()
}

func (f *faultInjectFS) FiredCount() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.firedCount
}

func (f *faultInjectFS) InjectPwrite(err error, skip, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pwriteErr = err
	f.pwriteSkip = skip
	f.pwriteRemain = count
}

func (f *faultInjectFS) InjectFdatasync(err error, skip, count int, fsyncGate bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fdatasyncErr = err
	f.fdatasyncSkip = skip
	f.fdatasyncRem = count
	f.fdatasyncGate = fsyncGate
}

func (f *faultInjectFS) InjectSyncDir(err error, skip, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.syncDirErr = err
	f.syncDirSkip = skip
	f.syncDirRemain = count
}

func (f *faultInjectFS) InjectRename(err error, skip, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameErr = err
	f.renameSkip = skip
	f.renameRemain = count
}

func (f *faultInjectFS) InjectRemove(err error, skip, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeErr = err
	f.removeSkip = skip
	f.removeRemain = count
}

func (f *faultInjectFS) Lock(name string) (io.Closer, error) {
	return f.disk.Lock(name)
}

func (f *faultInjectFS) DiskSpace() (freeBytes, totalBytes uint64, ok bool) {
	return f.disk.DiskSpace()
}

func (f *faultInjectFS) List() ([]string, error) {
	return f.disk.List()
}

func (f *faultInjectFS) Open(name string) (sys.File, error) {
	inner, err := f.disk.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultInjectFile{File: inner, fs: f}, nil
}

func (f *faultInjectFS) Remove(name string) error {
	f.mu.Lock()
	if f.removeErr != nil && f.removeRemain > 0 {
		if f.removeSkip > 0 {
			f.removeSkip--
		} else {
			f.removeRemain--
			err := f.removeErr
			f.firedCount++
			f.mu.Unlock()
			return err
		}
	}
	f.mu.Unlock()
	return f.disk.Remove(name)
}

func (f *faultInjectFS) Rename(oldName, newName string) error {
	f.mu.Lock()
	if f.renameErr != nil && f.renameRemain > 0 {
		if f.renameSkip > 0 {
			f.renameSkip--
		} else {
			f.renameRemain--
			err := f.renameErr
			f.firedCount++
			f.mu.Unlock()
			return err
		}
	}
	f.mu.Unlock()
	return f.disk.Rename(oldName, newName)
}

func (f *faultInjectFS) SyncDir() error {
	f.mu.Lock()
	if f.syncDirErr != nil && f.syncDirRemain > 0 {
		if f.syncDirSkip > 0 {
			f.syncDirSkip--
		} else {
			f.syncDirRemain--
			err := f.syncDirErr
			f.firedCount++
			f.mu.Unlock()
			return err
		}
	}
	f.mu.Unlock()
	return f.disk.SyncDir()
}

type faultInjectFile struct {
	sys.File
	fs *faultInjectFS
}

func (f *faultInjectFile) Pwrite(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	if f.fs.pwriteErr != nil && f.fs.pwriteRemain > 0 {
		if f.fs.pwriteSkip > 0 {
			f.fs.pwriteSkip--
		} else {
			f.fs.pwriteRemain--
			err := f.fs.pwriteErr
			f.fs.firedCount++
			f.fs.mu.Unlock()
			return 0, err
		}
	}
	f.fs.mu.Unlock()
	return f.File.Pwrite(p, off)
}

func (f *faultInjectFile) Fdatasync() error {
	f.fs.mu.Lock()
	if f.fs.fdatasyncErr != nil && f.fs.fdatasyncRem > 0 {
		if f.fs.fdatasyncSkip > 0 {
			f.fs.fdatasyncSkip--
		} else {
			f.fs.fdatasyncRem--
			err := f.fs.fdatasyncErr
			gate := f.fs.fdatasyncGate
			f.fs.firedCount++
			f.fs.mu.Unlock()
			if gate {
				f.fs.disk.InjectSyncError(err, 1)
				return f.File.Fdatasync()
			}
			return err
		}
	}
	f.fs.mu.Unlock()
	return f.File.Fdatasync()
}

// --- Oracle types for TestColdlogCrashAndFaultFuzzer ---

type fuzzOracleRecord struct {
	ref     PayloadRef
	kind    StreamKind
	walSeq  uint64
	flags   uint32
	meta    []byte
	payload []byte
	durable bool
}

type fuzzOracleSegment struct {
	segID           uint64
	kind            StreamKind
	oversized       bool
	records         []*fuzzOracleRecord // strictly ordered by Offset
	sealed          bool
	eligible        bool
	deleteUncertain bool // true if Remove or SyncDir failed while halted
	readPins        []*ReadPin
	relocHandle     *RelocateHandle
}

type fuzzTrackedSnapPin struct {
	pin    *SnapshotPin
	segIDs map[uint64]struct{}
}

type fuzzTrackedMovePin struct {
	pin    *MovePin
	segIDs map[uint64]struct{}
}

type fuzzPendingImport struct {
	segID     uint64
	writer    *ImportSegmentWriter
	raw       []byte
	written   int
	kind      StreamKind
	records   []*fuzzOracleRecord
	finalized bool
}

type coldlogFuzzHarness struct {
	t         *testing.T
	seed      int64
	rng       *rand.Rand
	trace     bool
	baseMode  sim.PowerLossMode
	targetSz  uint64
	flushThr  int
	maxFDs    int
	recWork   int
	minNextID uint64

	disk     *sim.SimFS
	fs       *faultInjectFS
	clk      *sim.SimClock
	readPool *ReadBufferPool
	sharedFD *SharedFDCache
	st       *Store

	segs                map[uint64]*fuzzOracleSegment
	activeSegByKind     map[StreamKind]uint64
	snapPins            []*fuzzTrackedSnapPin
	movePins            []*fuzzTrackedMovePin
	pendingImport       *fuzzPendingImport
	nextWALSeq          uint64
	incarnationMaxSegID uint64
	stepIdx             int
	crashIdx            int
	justReopened        bool
	totalFaultsInjected int
	totalCrashes        int
	totalExports        int
	totalImports        int
	totalRelocs         int
	totalRecycles       int
}

func newColdlogFuzzHarness(t *testing.T, seed int64, baseMode sim.PowerLossMode) *coldlogFuzzHarness {
	t.Helper()
	rng := rand.New(rand.NewSource(seed*7919 + 17))
	disk := newAlignedSimFS(uint64(seed*1009 + 31))
	fs := newFaultInjectFS(disk)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	readPool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   128 << 10,
		MaxTenantBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("seed=%d NewReadBufferPool: %v", seed, err)
	}
	t.Cleanup(func() { readPool.Close() })

	targetChoices := []uint64{32 << 10, 48 << 10, 64 << 10}
	targetSz := targetChoices[seed%int64(len(targetChoices))]
	flushThr := PageSize
	if seed%2 == 0 {
		flushThr = 2 * PageSize
	}
	recWork := 1
	if seed%3 != 0 {
		recWork = 2
	}

	maxFDs := 3 + int(seed%2)
	sharedFD := NewSharedFDCache(maxFDs)
	t.Cleanup(func() { sharedFD.Close() })

	h := &coldlogFuzzHarness{
		t:               t,
		seed:            seed,
		rng:             rng,
		trace:           coldlogFuzzTraceEnabled(),
		baseMode:        baseMode,
		targetSz:        targetSz,
		flushThr:        flushThr,
		maxFDs:          maxFDs,
		recWork:         recWork,
		disk:            disk,
		fs:              fs,
		clk:             clk,
		readPool:        readPool,
		sharedFD:        sharedFD,
		segs:            make(map[uint64]*fuzzOracleSegment),
		activeSegByKind: make(map[StreamKind]uint64),
	}
	h.openStore()
	return h
}

func (h *coldlogFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d step=%d] %s", h.seed, h.stepIdx, fmt.Sprintf(format, args...))
	}
}

func (h *coldlogFuzzHarness) storeConfig() Config {
	return Config{
		FS:                 h.fs,
		Clock:              h.clk,
		IOPoolSyncMode:     true,
		ReadPool:           h.readPool,
		SharedFDCache:      h.sharedFD,
		PartitionID:        uint32(10 + h.seed%7),
		Epoch:              uint64(1 + h.seed%5),
		MinNextSegID:       h.minNextID,
		SegmentTargetBytes: h.targetSz,
		FlushThreshold:     h.flushThr,
		MaxOpenFDs:         h.maxFDs,
		RecoveryWorkers:    h.recWork,
	}
}

func (h *coldlogFuzzHarness) openStore() {
	h.t.Helper()
	st, err := Open(h.storeConfig())
	if err != nil {
		h.t.Fatalf("seed=%d step=%d Open failed: %v", h.seed, h.stepIdx, err)
	}
	h.st = st
	h.incarnationMaxSegID = 0
	for _, info := range st.ListSegments() {
		if info.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = info.SegmentID
		}
	}
}

func (h *coldlogFuzzHarness) nextCrashMode() sim.PowerLossMode {
	h.crashIdx++
	switch h.crashIdx % 3 {
	case 1:
		return h.baseMode
	case 2:
		switch h.baseMode {
		case sim.PowerLossDropAll:
			return sim.PowerLossReorderSubset
		case sim.PowerLossReorderSubset:
			return sim.PowerLossTornPage
		default:
			return sim.PowerLossDropAll
		}
	default:
		switch h.baseMode {
		case sim.PowerLossDropAll:
			return sim.PowerLossTornPage
		case sim.PowerLossReorderSubset:
			return sim.PowerLossDropAll
		default:
			return sim.PowerLossReorderSubset
		}
	}
}

func (h *coldlogFuzzHarness) makePayloadAndMeta(kind StreamKind, walSeq uint64) (meta, payload []byte) {
	// Varied metadata: nil, 8 B, or 32 B.
	switch h.rng.Intn(4) {
	case 0:
		meta = nil
	case 1:
		meta = make([]byte, 8)
		binary.LittleEndian.PutUint64(meta, walSeq)
	default:
		meta = make([]byte, 32)
		binary.LittleEndian.PutUint64(meta[0:8], walSeq)
		binary.LittleEndian.PutUint16(meta[8:10], uint16(kind))
		binary.LittleEndian.PutUint64(meta[16:24], uint64(h.seed))
		binary.LittleEndian.PutUint64(meta[24:32], ^walSeq)
	}

	// Realistic mix: tiny (0-16 B), medium (512 B - 2 KiB), page-straddling
	// (4096 +/- 37 B, exact page fit), and multi-page (up to 12 KiB).
	maxPayload := int(h.targetSz-HeaderSize-FooterSize) - RecordHeaderSize - len(meta) - 64
	var sz int
	switch h.rng.Intn(8) {
	case 0:
		sz = h.rng.Intn(17) // 0..16 B
	case 1, 2:
		sz = 512 + h.rng.Intn(1537) // 512 B .. 2 KiB
	case 3:
		sz = PageSize - 37
	case 4:
		sz = PageSize + 37
	case 5:
		sz = PageSize - RecordHeaderSize - len(meta)
		if sz < 0 {
			sz = PageSize
		}
	case 6:
		sz = 2*PageSize + 113
	case 7:
		sz = 12 << 10
	}
	if sz > maxPayload {
		sz = maxPayload
	}
	if sz < 0 {
		sz = 0
	}

	if sz > 0 {
		payload = make([]byte, sz)
		// Deterministic, content-rich pattern so any offset shift or page tear is caught immediately.
		x := walSeq*0x9E3779B97F4A7C15 ^ uint64(kind)*0xBF58476D1CE4E5B9 ^ uint64(h.seed)
		for i := 0; i < sz; i += 8 {
			x ^= x >> 12
			x ^= x << 25
			x ^= x >> 27
			v := x * 0x2545F4914F6CDD1D
			rem := sz - i
			if rem >= 8 {
				binary.LittleEndian.PutUint64(payload[i:i+8], v)
			} else {
				var tmp [8]byte
				binary.LittleEndian.PutUint64(tmp[:], v)
				copy(payload[i:], tmp[:rem])
			}
		}
		// Occasionally embed "CFTR" at offsets that land on 4 KiB page boundaries
		// when a record starts at a page boundary (e.g. after HeaderSize or Sync),
		// exercising torn-tail CFTR disambiguation under PowerLossTornPage.
		if sz >= PageSize && h.rng.Intn(3) == 0 {
			for pageMult := 1; ; pageMult++ {
				idx := pageMult*PageSize - RecordHeaderSize - len(meta)
				if idx < 0 {
					continue
				}
				if idx+4 > sz {
					break
				}
				copy(payload[idx:idx+4], footerMagic[:])
			}
		}
	}
	return meta, payload
}

func (h *coldlogFuzzHarness) oraclePinsFor(segID uint64) (readPins, snapPins, movePins, relocPins int32) {
	if s, ok := h.segs[segID]; ok {
		readPins = int32(len(s.readPins))
		if s.relocHandle != nil {
			relocPins = 1
		}
	}
	for _, sp := range h.snapPins {
		if _, ok := sp.segIDs[segID]; ok {
			snapPins++
		}
	}
	for _, mp := range h.movePins {
		if _, ok := mp.segIDs[segID]; ok {
			movePins++
		}
	}
	return readPins, snapPins, movePins, relocPins
}

func (h *coldlogFuzzHarness) oracleTotalPins(segID uint64) int32 {
	r, s, m, rl := h.oraclePinsFor(segID)
	return r + s + m + rl
}

func (h *coldlogFuzzHarness) markSegmentDurableSealed(segID uint64) {
	seg, ok := h.segs[segID]
	if !ok {
		return
	}
	seg.sealed = true
	for _, rec := range seg.records {
		rec.durable = true
	}
	if h.activeSegByKind[seg.kind] == segID {
		delete(h.activeSegByKind, seg.kind)
	}
}

func (h *coldlogFuzzHarness) syncSealedFromStore() {
	listed := h.st.ListSegments()
	present := make(map[uint64]struct{}, len(listed))
	for _, info := range listed {
		present[info.SegmentID] = struct{}{}
		if info.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = info.SegmentID
		}
		seg, exists := h.segs[info.SegmentID]
		if !exists {
			// Can happen if a brand-new segment was created by Append and its
			// very first record rolled back due to ENOSPC on FlushThreshold.
			if info.RecordCount == 0 && !info.Sealed {
				h.segs[info.SegmentID] = &fuzzOracleSegment{
					segID: info.SegmentID,
					kind:  info.StreamKind,
				}
				h.activeSegByKind[info.StreamKind] = info.SegmentID
			}
			continue
		}
		if info.Sealed && !seg.sealed {
			h.markSegmentDurableSealed(info.SegmentID)
		}
	}
	for id, seg := range h.segs {
		if _, ok := present[id]; !ok && !seg.sealed && len(seg.records) == 0 {
			delete(h.segs, id)
			if h.activeSegByKind[seg.kind] == id {
				delete(h.activeSegByKind, seg.kind)
			}
		}
	}
}

// syncDeletedAfterUnpin reconciles segments that SnapshotPin.Release,
// MovePin.Release, CommitRelocate, or AbortRelocate deleted synchronously.
func (h *coldlogFuzzHarness) reconcileImmediateDeletes(candidateSegIDs []uint64) {
	halted := h.st.HaltedErr() != nil
	for _, segID := range candidateSegIDs {
		seg, ok := h.segs[segID]
		if !ok {
			continue
		}
		if seg.sealed && seg.eligible && h.oracleTotalPins(segID) == 0 && !halted {
			if _, stillThere := h.st.SegmentInfo(segID); stillThere {
				h.t.Fatalf("seed=%d step=%d seg %d became eligible with 0 pins after snap/move/reloc release but was not deleted",
					h.seed, h.stepIdx, segID)
			}
			delete(h.segs, segID)
		}
	}
}

// assertColdlogInvariants is the strict per-step raw-storage invariant checker
// invoked after every step, live I/O error, crash/reopen, and drain.
func (h *coldlogFuzzHarness) assertColdlogInvariants(phase string) {
	h.t.Helper()

	// 1. ReadBufferPool must have zero leaked credit between operations.
	if inUse := h.readPool.InUseBytes(); inUse != 0 {
		h.t.Fatalf("seed=%d step=%d [%s]: ReadBufferPool leaked %d bytes", h.seed, h.stepIdx, phase, inUse)
	}

	halted := h.st.HaltedErr() != nil
	ctx := context.Background()

	// 2. Verify ListSegments() and raw SimFS directory bijection.
	listed := h.st.ListSegments()
	listedMap := make(map[uint64]SegmentInfo, len(listed))
	for _, info := range listed {
		listedMap[info.SegmentID] = info
	}

	rawFiles, err := h.disk.List()
	if err != nil {
		h.t.Fatalf("seed=%d step=%d [%s]: disk.List failed: %v", h.seed, h.stepIdx, phase, err)
	}
	diskSegIDs := make(map[uint64]struct{})
	var tempFiles []string
	var maxDiskSegID uint64
	for _, name := range rawFiles {
		if name == LockFileName {
			continue
		}
		if isTempFileName(name) {
			tempFiles = append(tempFiles, name)
			continue
		}
		id, ok := parseSegmentFileName(name)
		if !ok {
			h.t.Fatalf("seed=%d step=%d [%s]: unexpected file in SimFS: %q", h.seed, h.stepIdx, phase, name)
		}
		diskSegIDs[id] = struct{}{}
		if id > maxDiskSegID {
			maxDiskSegID = id
		}
	}

	// NextSegID must always be strictly greater than every on-disk segment ID
	// and never regress below any segID allocated in this incarnation.
	nextID := h.st.NextSegID()
	if maxDiskSegID > 0 && nextID <= maxDiskSegID {
		h.t.Fatalf("seed=%d step=%d [%s]: NextSegID=%d <= maxDiskSegID=%d (segID reuse risk)",
			h.seed, h.stepIdx, phase, nextID, maxDiskSegID)
	}
	if h.incarnationMaxSegID > 0 && nextID <= h.incarnationMaxSegID {
		h.t.Fatalf("seed=%d step=%d [%s]: NextSegID=%d <= incarnationMaxSegID=%d",
			h.seed, h.stepIdx, phase, nextID, h.incarnationMaxSegID)
	}

	if !halted {
		// When healthy and no import writer is open, zero .tmp files may exist.
		if h.pendingImport == nil && len(tempFiles) > 0 {
			h.t.Fatalf("seed=%d step=%d [%s]: leaked .tmp files on disk: %v", h.seed, h.stepIdx, phase, tempFiles)
		}
		if h.pendingImport != nil {
			wantTmp := segmentTempName(h.pendingImport.segID)
			if len(tempFiles) != 1 || tempFiles[0] != wantTmp {
				h.t.Fatalf("seed=%d step=%d [%s]: unexpected .tmp files %v (want [%s])",
					h.seed, h.stepIdx, phase, tempFiles, wantTmp)
			}
		}

		// 1-to-1 bijection between raw disk seg-*.dat files and ListSegments().
		if len(diskSegIDs) != len(listedMap) {
			h.t.Fatalf("seed=%d step=%d [%s]: disk seg count %d != ListSegments count %d (disk=%v listed=%v)",
				h.seed, h.stepIdx, phase, len(diskSegIDs), len(listedMap), diskSegIDs, listedMap)
		}
		for id := range diskSegIDs {
			if _, ok := listedMap[id]; !ok {
				h.t.Fatalf("seed=%d step=%d [%s]: on-disk segment %d missing from ListSegments()",
					h.seed, h.stepIdx, phase, id)
			}
		}
		for id := range listedMap {
			if _, ok := diskSegIDs[id]; !ok {
				h.t.Fatalf("seed=%d step=%d [%s]: ListSegments() contains %d missing from disk",
					h.seed, h.stepIdx, phase, id)
			}
		}

		// 1-to-1 match between oracle segments and ListSegments().
		if len(h.segs) != len(listedMap) {
			h.t.Fatalf("seed=%d step=%d [%s]: oracle seg count %d != ListSegments count %d",
				h.seed, h.stepIdx, phase, len(h.segs), len(listedMap))
		}
		for id, oseg := range h.segs {
			info, ok := listedMap[id]
			if !ok {
				h.t.Fatalf("seed=%d step=%d [%s]: oracle segment %d missing from ListSegments()",
					h.seed, h.stepIdx, phase, id)
			}
			if info.Sealed != oseg.sealed {
				h.t.Fatalf("seed=%d step=%d [%s]: seg %d sealed=%v want %v",
					h.seed, h.stepIdx, phase, id, info.Sealed, oseg.sealed)
			}
			if isOversizedSingle(info.Flags) != oseg.oversized {
				h.t.Fatalf("seed=%d step=%d [%s]: seg %d oversized=%v want %v (flags=%#x)",
					h.seed, h.stepIdx, phase, id, isOversizedSingle(info.Flags), oseg.oversized, info.Flags)
			}
			if info.RecordCount != uint64(len(oseg.records)) {
				h.t.Fatalf("seed=%d step=%d [%s]: seg %d RecordCount=%d want %d",
					h.seed, h.stepIdx, phase, id, info.RecordCount, len(oseg.records))
			}
			if info.EligibleGC != oseg.eligible {
				h.t.Fatalf("seed=%d step=%d [%s]: seg %d EligibleGC=%v want %v",
					h.seed, h.stepIdx, phase, id, info.EligibleGC, oseg.eligible)
			}
			// Invariant #4: exact pin counts & pinned segment existence on disk.
			rp, sp, mp, rlp := h.oraclePinsFor(id)
			if info.ReadPins != rp || info.SnapPins != sp || info.MovePins != mp || info.RelocPins != rlp {
				h.t.Fatalf("seed=%d step=%d [%s]: seg %d pins got=(r=%d s=%d m=%d rel=%d) want=(r=%d s=%d m=%d rel=%d)",
					h.seed, h.stepIdx, phase, id,
					info.ReadPins, info.SnapPins, info.MovePins, info.RelocPins,
					rp, sp, mp, rlp)
			}
		}

		// Verify RecycleEligibleIDs matches oracle eligible segments exactly.
		var wantEligibleIDs []uint64
		for _, id := range h.sortedSegIDs(true) {
			if h.segs[id].eligible {
				wantEligibleIDs = append(wantEligibleIDs, id)
			}
		}
		gotEligibleIDs := h.st.RecycleEligibleIDs()
		if len(gotEligibleIDs) != len(wantEligibleIDs) {
			h.t.Fatalf("seed=%d step=%d [%s]: RecycleEligibleIDs=%v want %v",
				h.seed, h.stepIdx, phase, gotEligibleIDs, wantEligibleIDs)
		}
		for i := range wantEligibleIDs {
			if gotEligibleIDs[i] != wantEligibleIDs[i] {
				h.t.Fatalf("seed=%d step=%d [%s]: RecycleEligibleIDs=%v want %v",
					h.seed, h.stepIdx, phase, gotEligibleIDs, wantEligibleIDs)
			}
		}

		// WALReclaimFloor check against unsynced oracle records.
		var minUnsynced uint64
		for _, oseg := range h.segs {
			if oseg.sealed {
				continue
			}
			for _, rec := range oseg.records {
				if !rec.durable && rec.walSeq > 0 {
					if minUnsynced == 0 || rec.walSeq < minUnsynced {
						minUnsynced = rec.walSeq
					}
				}
			}
		}
		gotFloor := h.st.WALReclaimFloor()
		if minUnsynced == 0 {
			if gotFloor != 0 {
				h.t.Fatalf("seed=%d step=%d [%s]: WALReclaimFloor=%d want 0 (all records durable)",
					h.seed, h.stepIdx, phase, gotFloor)
			}
		} else if gotFloor == 0 || gotFloor > minUnsynced {
			h.t.Fatalf("seed=%d step=%d [%s]: WALReclaimFloor=%d invalid for minUnsynced=%d",
				h.seed, h.stepIdx, phase, gotFloor, minUnsynced)
		}
	}

	// 2b. Verify O(1) unsealedSegs and eligibleSegs indexes match s.segments exactly.
	h.st.metaMu.Lock()
	var wantUnsealed, wantEligible int
	for id, seg := range h.st.segments {
		if !seg.sealed && !seg.deleting && !seg.deleted {
			wantUnsealed++
			if h.st.unsealedSegs[id] != seg {
				h.st.metaMu.Unlock()
				h.t.Fatalf("seed=%d step=%d [%s]: unsealed seg %d missing from unsealedSegs", h.seed, h.stepIdx, phase, id)
			}
		}
		if seg.sealed && seg.liveRefEligible && !seg.deleting && !seg.deleted {
			wantEligible++
			if h.st.eligibleSegs[id] != seg {
				h.st.metaMu.Unlock()
				h.t.Fatalf("seed=%d step=%d [%s]: eligible seg %d missing from eligibleSegs", h.seed, h.stepIdx, phase, id)
			}
		}
	}
	if len(h.st.unsealedSegs) != wantUnsealed {
		got := len(h.st.unsealedSegs)
		h.st.metaMu.Unlock()
		h.t.Fatalf("seed=%d step=%d [%s]: unsealedSegs len=%d want %d", h.seed, h.stepIdx, phase, got, wantUnsealed)
	}
	if len(h.st.eligibleSegs) != wantEligible {
		got := len(h.st.eligibleSegs)
		h.st.metaMu.Unlock()
		h.t.Fatalf("seed=%d step=%d [%s]: eligibleSegs len=%d want %d", h.seed, h.stepIdx, phase, got, wantEligible)
	}
	h.st.metaMu.Unlock()

	// 3. Every sealed non-recycled segment passes full-file VerifySegment.
	for _, info := range listed {
		if !info.Sealed {
			continue
		}
		if verr := h.st.VerifySegment(info.SegmentID); verr != nil {
			h.t.Fatalf("seed=%d step=%d [%s]: VerifySegment(%d) failed: %v",
				h.seed, h.stepIdx, phase, info.SegmentID, verr)
		}
	}

	// 4. Every live record in the oracle (all durable + all unsynced while alive)
	//    is readable via ReadRecord AND ReadRangeLease with exact byte-for-byte
	//    meta, payload, walSeq, flags, and valid CRC32C.
	for id, oseg := range h.segs {
		if halted && oseg.deleteUncertain {
			continue
		}
		if _, ok := listedMap[id]; !ok {
			if halted {
				continue
			}
			h.t.Fatalf("seed=%d step=%d [%s]: segment %d missing from ListSegments()", h.seed, h.stepIdx, phase, id)
		}
		for i, rec := range oseg.records {
			h.verifyRecordBothPaths(ctx, phase, i, rec)
		}
	}

	// Re-check pool conservation after verification reads.
	if inUse := h.readPool.InUseBytes(); inUse != 0 {
		h.t.Fatalf("seed=%d step=%d [%s]: ReadBufferPool leaked %d bytes after invariant reads",
			h.seed, h.stepIdx, phase, inUse)
	}
}

func (h *coldlogFuzzHarness) verifyRecordBothPaths(ctx context.Context, phase string, idx int, rec *fuzzOracleRecord) {
	h.t.Helper()
	tenantID := uint64(rec.kind)

	// Path A: ReadRecord.
	got, err := h.st.ReadRecord(ctx, tenantID, rec.ref)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d [%s]: ReadRecord(seg=%d off=%d len=%d idx=%d walSeq=%d durable=%v) failed: %v",
			h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset, rec.ref.Length, idx, rec.walSeq, rec.durable, err)
	}
	if got.Ref != rec.ref || got.WALSeq != rec.walSeq || got.Flags != rec.flags ||
		!bytes.Equal(got.Meta, rec.meta) || !bytes.Equal(got.Payload, rec.payload) {
		h.t.Fatalf("seed=%d step=%d [%s]: ReadRecord mismatch for seg=%d off=%d walSeq=%d (got ref=%+v walSeq=%d flags=%d metaLen=%d payloadLen=%d)",
			h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset, rec.walSeq,
			got.Ref, got.WALSeq, got.Flags, len(got.Meta), len(got.Payload))
	}

	// Path B: ReadRangeLease + VerifyRecordView (when aligned span fits in a single pool lease).
	alignedSpan := alignUpU64(uint64(rec.ref.Offset)+uint64(rec.ref.Length), PageSize) - alignDownU64(uint64(rec.ref.Offset), PageSize)
	if int64(alignedSpan) <= h.readPool.MaxLeaseBytes() {
		rl, err := h.st.ReadRangeLease(ctx, tenantID, rec.ref.SegmentID, uint64(rec.ref.Offset), uint64(rec.ref.Length))
		if err != nil {
			h.t.Fatalf("seed=%d step=%d [%s]: ReadRangeLease(seg=%d off=%d len=%d) failed: %v",
				h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset, rec.ref.Length, err)
		}
		defer rl.Release()
		metaView, payloadView, gotSeq, gotFlags, gotCRC, verr := VerifyRecordView(rl.Bytes(), rec.ref.SegmentID, rec.ref.Offset)
		if verr != nil {
			h.t.Fatalf("seed=%d step=%d [%s]: VerifyRecordView(seg=%d off=%d) failed: %v",
				h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset, verr)
		}
		if gotSeq != rec.walSeq || gotFlags != rec.flags || gotCRC != rec.ref.CRC32C ||
			!bytes.Equal(metaView, rec.meta) || !bytes.Equal(payloadView, rec.payload) {
			h.t.Fatalf("seed=%d step=%d [%s]: ReadRangeLease content mismatch for seg=%d off=%d",
				h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset)
		}
	}

	// Path C: ReadRecordAtOffset for every 4 KiB-aligned record (including oversized records!).
	if rec.ref.Offset%PageSize == 0 {
		gotAt, err := h.st.ReadRecordAtOffset(ctx, tenantID, rec.ref.SegmentID, rec.ref.Offset)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d [%s]: ReadRecordAtOffset(seg=%d off=%d) failed: %v",
				h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset, err)
		}
		if gotAt.Ref != rec.ref || gotAt.WALSeq != rec.walSeq || gotAt.Flags != rec.flags ||
			!bytes.Equal(gotAt.Meta, rec.meta) || !bytes.Equal(gotAt.Payload, rec.payload) {
			h.t.Fatalf("seed=%d step=%d [%s]: ReadRecordAtOffset mismatch for seg=%d off=%d",
				h.seed, h.stepIdx, phase, rec.ref.SegmentID, rec.ref.Offset)
		}
	}
}

func (h *coldlogFuzzHarness) makeOversizedPayloadAndMeta(kind StreamKind, walSeq uint64) (meta, payload []byte) {
	meta = make([]byte, 24)
	binary.LittleEndian.PutUint64(meta[0:8], walSeq)
	binary.LittleEndian.PutUint16(meta[8:10], uint16(kind))
	binary.LittleEndian.PutUint64(meta[16:24], uint64(h.seed)^0xDEADBEEF)

	// Exceed both h.targetSz (<= 64 KiB) AND readPool.MaxTenantBytes (64 KiB)
	// so every oversized record exercises SegFlagOversizedSingle AND chunked ReadBufferPool reads.
	sz := int(max(h.targetSz, uint64(h.readPool.MaxLeaseBytes()))) + PageSize + 137 + h.rng.Intn(2*PageSize)
	payload = make([]byte, sz)
	x := walSeq*0x9E3779B97F4A7C15 ^ uint64(kind)*0xBF58476D1CE4E5B9 ^ uint64(h.seed) ^ 0xA5A5A5A5A5A5A5A5
	for i := 0; i < sz; i += 8 {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		v := x * 0x2545F4914F6CDD1D
		rem := sz - i
		if rem >= 8 {
			binary.LittleEndian.PutUint64(payload[i:i+8], v)
		} else {
			var tmp [8]byte
			binary.LittleEndian.PutUint64(tmp[:], v)
			copy(payload[i:], tmp[:rem])
		}
	}
	return meta, payload
}

// --- Operations ---

func (h *coldlogFuzzHarness) opAppend() {
	kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
	h.nextWALSeq++
	walSeq := h.nextWALSeq
	flags := uint32(walSeq ^ 0x5A5A5A5A)
	pageAligned := h.rng.Intn(3) == 0
	oversized := h.rng.Intn(7) == 0

	var meta, payload []byte
	if oversized {
		meta, payload = h.makeOversizedPayloadAndMeta(kind, walSeq)
	} else {
		meta, payload = h.makePayloadAndMeta(kind, walSeq)
	}
	prevActive := h.activeSegByKind[kind]

	var ref PayloadRef
	var err error
	if pageAligned {
		ref, err = h.st.AppendPageAligned(kind, walSeq, flags, meta, payload)
	} else {
		ref, err = h.st.Append(kind, walSeq, flags, meta, payload)
	}
	if err != nil {
		h.t.Fatalf("seed=%d step=%d Append(kind=%d walSeq=%d len=%d aligned=%v oversized=%v) unexpected error: %v",
			h.seed, h.stepIdx, kind, walSeq, len(payload), pageAligned, oversized, err)
	}
	if pageAligned && ref.Offset%PageSize != 0 {
		h.t.Fatalf("seed=%d step=%d AppendPageAligned returned unaligned offset %d", h.seed, h.stepIdx, ref.Offset)
	}
	h.logf("Append kind=%d walSeq=%d payloadLen=%d aligned=%v oversized=%v -> seg=%d off=%d len=%d",
		kind, walSeq, len(payload), pageAligned, oversized, ref.SegmentID, ref.Offset, ref.Length)

	if oversized {
		if ref.Offset != HeaderSize {
			h.t.Fatalf("seed=%d step=%d oversized Append offset=%d want %d", h.seed, h.stepIdx, ref.Offset, HeaderSize)
		}
		if prevActive != 0 && ref.SegmentID == prevActive {
			h.t.Fatalf("seed=%d step=%d oversized Append reused active seg %d", h.seed, h.stepIdx, prevActive)
		}
		// Active segment on kind must remain untouched and unsealed!
		if prevActive != 0 {
			if info, ok := h.st.SegmentInfo(prevActive); !ok || info.Sealed {
				h.t.Fatalf("seed=%d step=%d oversized Append disturbed active seg %d (ok=%v sealed=%v)",
					h.seed, h.stepIdx, prevActive, ok, info.Sealed)
			}
		}
		h.segs[ref.SegmentID] = &fuzzOracleSegment{
			segID:     ref.SegmentID,
			kind:      kind,
			oversized: true,
			sealed:    true,
			records: []*fuzzOracleRecord{{
				ref:     ref,
				kind:    kind,
				walSeq:  walSeq,
				flags:   flags,
				meta:    meta,
				payload: payload,
				durable: true,
			}},
		}
		if ref.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = ref.SegmentID
		}
		return
	}

	if prevActive != 0 && prevActive != ref.SegmentID {
		// Previous active segment was auto-sealed!
		h.markSegmentDurableSealed(prevActive)
	}
	h.syncSealedFromStore()

	seg, ok := h.segs[ref.SegmentID]
	if !ok {
		seg = &fuzzOracleSegment{
			segID: ref.SegmentID,
			kind:  kind,
		}
		h.segs[ref.SegmentID] = seg
	}
	seg.records = append(seg.records, &fuzzOracleRecord{
		ref:     ref,
		kind:    kind,
		walSeq:  walSeq,
		flags:   flags,
		meta:    meta,
		payload: payload,
		durable: false,
	})
	h.activeSegByKind[kind] = ref.SegmentID
	if ref.SegmentID > h.incarnationMaxSegID {
		h.incarnationMaxSegID = ref.SegmentID
	}
}

func (h *coldlogFuzzHarness) opFlush() {
	if h.rng.Intn(2) == 0 {
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		if err := h.st.Flush(kind); err != nil {
			h.t.Fatalf("seed=%d step=%d Flush(%d) failed: %v", h.seed, h.stepIdx, kind, err)
		}
		h.logf("Flush kind=%d", kind)
	} else {
		if err := h.st.FlushAll(); err != nil {
			h.t.Fatalf("seed=%d step=%d FlushAll failed: %v", h.seed, h.stepIdx, err)
		}
		h.logf("FlushAll")
	}
}

func (h *coldlogFuzzHarness) opSync() {
	if h.rng.Intn(3) == 0 {
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		if err := h.st.Sync(kind); err != nil {
			h.t.Fatalf("seed=%d step=%d Sync(%d) failed: %v", h.seed, h.stepIdx, kind, err)
		}
		if segID := h.activeSegByKind[kind]; segID != 0 {
			if seg, ok := h.segs[segID]; ok {
				for _, rec := range seg.records {
					rec.durable = true
				}
			}
		}
		h.logf("Sync kind=%d", kind)
		return
	}
	if err := h.st.SyncAll(); err != nil {
		h.t.Fatalf("seed=%d step=%d SyncAll failed: %v", h.seed, h.stepIdx, err)
	}
	for _, seg := range h.segs {
		for _, rec := range seg.records {
			rec.durable = true
		}
	}
	h.logf("SyncAll")
}

func (h *coldlogFuzzHarness) opSeal() {
	switch h.rng.Intn(3) {
	case 0:
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		info, sealed, err := h.st.Seal(kind)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d Seal(%d) failed: %v", h.seed, h.stepIdx, kind, err)
		}
		if sealed {
			h.markSegmentDurableSealed(info.SegmentID)
		}
		h.logf("Seal kind=%d sealed=%v seg=%d", kind, sealed, info.SegmentID)
	case 1:
		infos, err := h.st.SealAll()
		if err != nil {
			h.t.Fatalf("seed=%d step=%d SealAll failed: %v", h.seed, h.stepIdx, err)
		}
		for _, info := range infos {
			h.markSegmentDurableSealed(info.SegmentID)
		}
		h.logf("SealAll count=%d", len(infos))
	case 2:
		advance := time.Duration(1+h.rng.Intn(10)) * time.Second
		h.clk.Advance(advance)
		n, err := h.st.SealIdleOlderThan(5 * time.Second)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d SealIdleOlderThan failed: %v", h.seed, h.stepIdx, err)
		}
		h.syncSealedFromStore()
		h.logf("SealIdleOlderThan(adv=%v) sealed=%d", advance, n)
	}
}

func (h *coldlogFuzzHarness) opMultiRecordReadRangeInto() {
	// Exercise ReadRangeInto + AcquireReadBuffer spanning 1..3 contiguous records
	// that fit within a single ReadBufferPool lease.
	var candidates []*fuzzOracleSegment
	for _, seg := range h.segs {
		if len(seg.records) > 0 && !seg.oversized {
			candidates = append(candidates, seg)
		}
	}
	if len(candidates) == 0 {
		h.opAppend()
		return
	}
	seg := candidates[h.rng.Intn(len(candidates))]
	startIdx := h.rng.Intn(len(seg.records))
	endIdx := startIdx
	for endIdx+1 < len(seg.records) && endIdx-startIdx < 2 {
		cur := seg.records[endIdx]
		nxt := seg.records[endIdx+1]
		spanEnd := uint64(nxt.ref.Offset) + uint64(nxt.ref.Length)
		spanStart := uint64(seg.records[startIdx].ref.Offset)
		if spanEnd-spanStart > 32<<10 {
			break
		}
		// Contiguous or separated by sync pad; ReadRangeInto can read the whole span!
		_ = cur
		endIdx++
	}
	startOff := uint64(seg.records[startIdx].ref.Offset)
	last := seg.records[endIdx]
	totalLen := uint64(last.ref.Offset) + uint64(last.ref.Length) - startOff
	alignedOff := alignDownU64(startOff, PageSize)
	alignedEnd := alignUpU64(startOff+totalLen, PageSize)
	alignedLen := int(alignedEnd - alignedOff)

	ctx := context.Background()
	bufLease, err := h.st.AcquireReadBuffer(ctx, uint64(seg.kind), alignedLen)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d AcquireReadBuffer(%d) failed: %v", h.seed, h.stepIdx, alignedLen, err)
	}
	defer bufLease.Release()

	view, sealed, err := h.st.ReadRangeInto(ctx, seg.segID, startOff, totalLen, bufLease.Bytes())
	if err != nil {
		h.t.Fatalf("seed=%d step=%d ReadRangeInto(seg=%d off=%d len=%d) failed: %v",
			h.seed, h.stepIdx, seg.segID, startOff, totalLen, err)
	}
	if sealed != seg.sealed {
		h.t.Fatalf("seed=%d step=%d ReadRangeInto seg=%d sealed=%v want %v",
			h.seed, h.stepIdx, seg.segID, sealed, seg.sealed)
	}
	for i := startIdx; i <= endIdx; i++ {
		rec := seg.records[i]
		rel := uint64(rec.ref.Offset) - startOff
		rawRec := view[rel : rel+uint64(rec.ref.Length)]
		m, p, verr := h.st.VerifyRecordInRange(rawRec, seg.segID, rec.ref.Offset, rec.ref.CRC32C, sealed)
		if verr != nil {
			h.t.Fatalf("seed=%d step=%d VerifyRecordInRange(seg=%d off=%d) failed: %v",
				h.seed, h.stepIdx, seg.segID, rec.ref.Offset, verr)
		}
		if !bytes.Equal(m, rec.meta) || !bytes.Equal(p, rec.payload) {
			h.t.Fatalf("seed=%d step=%d ReadRangeInto payload mismatch seg=%d off=%d",
				h.seed, h.stepIdx, seg.segID, rec.ref.Offset)
		}
	}
	h.logf("ReadRangeInto seg=%d recs=%d..%d bytes=%d", seg.segID, startIdx, endIdx, totalLen)
}

func (h *coldlogFuzzHarness) sortedSegIDs(sealedOnly bool) []uint64 {
	var ids []uint64
	for id, seg := range h.segs {
		if sealedOnly && !seg.sealed {
			continue
		}
		ids = append(ids, id)
	}
	// Deterministic order so rng draws are reproducible.
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	return ids
}

func (h *coldlogFuzzHarness) opPinLifecycle() {
	switch h.rng.Intn(6) {
	case 0: // AcquireReadPin
		ids := h.sortedSegIDs(false)
		if len(ids) == 0 {
			h.opAppend()
			return
		}
		segID := ids[h.rng.Intn(len(ids))]
		pin, err := h.st.AcquireReadPin(segID)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d AcquireReadPin(%d) failed: %v", h.seed, h.stepIdx, segID, err)
		}
		h.segs[segID].readPins = append(h.segs[segID].readPins, pin)
		h.logf("AcquireReadPin seg=%d", segID)

	case 1: // Release ReadPin
		var pinned []uint64
		for _, id := range h.sortedSegIDs(false) {
			if len(h.segs[id].readPins) > 0 {
				pinned = append(pinned, id)
			}
		}
		if len(pinned) == 0 {
			return
		}
		segID := pinned[h.rng.Intn(len(pinned))]
		seg := h.segs[segID]
		pin := seg.readPins[len(seg.readPins)-1]
		seg.readPins = seg.readPins[:len(seg.readPins)-1]
		pin.Release()
		pin.Release() // idempotency check
		h.logf("ReleaseReadPin seg=%d", segID)

	case 2: // BeginPinSnapshot
		sp, err := h.st.BeginPinSnapshot()
		if err != nil {
			h.t.Fatalf("seed=%d step=%d BeginPinSnapshot failed: %v", h.seed, h.stepIdx, err)
		}
		m := make(map[uint64]struct{}, len(sp.SegmentIDs()))
		for _, id := range sp.SegmentIDs() {
			m[id] = struct{}{}
		}
		h.snapPins = append(h.snapPins, &fuzzTrackedSnapPin{pin: sp, segIDs: m})
		h.logf("BeginPinSnapshot segs=%d", len(m))

	case 3: // Release SnapshotPin
		if len(h.snapPins) == 0 {
			return
		}
		idx := h.rng.Intn(len(h.snapPins))
		sp := h.snapPins[idx]
		h.snapPins = append(h.snapPins[:idx], h.snapPins[idx+1:]...)
		var cands []uint64
		for id := range sp.segIDs {
			cands = append(cands, id)
		}
		sp.pin.Release()
		sp.pin.Release() // idempotency check
		h.reconcileImmediateDeletes(cands)
		h.logf("ReleaseSnapshotPin cands=%d", len(cands))

	case 4: // BeginMovePin or PinAllDurableForMove
		sealedIDs := h.sortedSegIDs(true)
		if len(sealedIDs) == 0 {
			return
		}
		var mp *MovePin
		var err error
		if h.rng.Intn(2) == 0 {
			subset := sealedIDs[:1+h.rng.Intn(len(sealedIDs))]
			mp, err = h.st.BeginMovePin(subset)
		} else {
			mp, err = h.st.PinAllDurableForMove()
		}
		if err != nil {
			h.t.Fatalf("seed=%d step=%d BeginMovePin failed: %v", h.seed, h.stepIdx, err)
		}
		m := make(map[uint64]struct{}, len(mp.Manifest()))
		for _, entry := range mp.Manifest() {
			m[entry.SegmentID] = struct{}{}
		}
		h.movePins = append(h.movePins, &fuzzTrackedMovePin{pin: mp, segIDs: m})
		h.logf("BeginMovePin segs=%d", len(m))

	case 5: // Release MovePin
		if len(h.movePins) == 0 {
			return
		}
		idx := h.rng.Intn(len(h.movePins))
		mp := h.movePins[idx]
		h.movePins = append(h.movePins[:idx], h.movePins[idx+1:]...)
		var cands []uint64
		for id := range mp.segIDs {
			cands = append(cands, id)
		}
		mp.pin.Release()
		mp.pin.Release()
		h.reconcileImmediateDeletes(cands)
		h.logf("ReleaseMovePin cands=%d", len(cands))
	}
}

func (h *coldlogFuzzHarness) opRelocateLifecycle() {
	// Collect segments currently relocating vs available sealed segments.
	var activeRelocs, availSealed []uint64
	for _, id := range h.sortedSegIDs(true) {
		if h.segs[id].relocHandle != nil {
			activeRelocs = append(activeRelocs, id)
		} else {
			availSealed = append(availSealed, id)
		}
	}

	if len(activeRelocs) > 0 && (len(availSealed) == 0 || h.rng.Intn(2) == 0) {
		segID := activeRelocs[h.rng.Intn(len(activeRelocs))]
		seg := h.segs[segID]
		rh := seg.relocHandle

		// Verify ForEachRecord returns exact ordered records; occasionally perform
		// a re-entrant Append inside the callback (production relocation pattern).
		doReentrantAppend := h.rng.Intn(3) == 0
		var seen int
		err := rh.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
			if seen >= len(seg.records) {
				return fmt.Errorf("too many records yielded (%d > %d)", seen+1, len(seg.records))
			}
			want := seg.records[seen]
			if ref != want.ref || walSeq != want.walSeq || !bytes.Equal(meta, want.meta) || !bytes.Equal(payload, want.payload) {
				return fmt.Errorf("ForEachRecord mismatch at idx=%d seg=%d", seen, segID)
			}
			if doReentrantAppend && seen == 0 {
				dstKind := fuzzStreamKinds[(int(seg.kind))%len(fuzzStreamKinds)]
				h.nextWALSeq++
				newSeq := h.nextWALSeq
				prevActive := h.activeSegByKind[dstKind]
				newRef, aerr := h.st.Append(dstKind, newSeq, want.flags, meta, payload)
				if aerr != nil {
					return fmt.Errorf("re-entrant Append in ForEachRecord: %w", aerr)
				}
				if prevActive != 0 && prevActive != newRef.SegmentID && !seg.oversized {
					h.markSegmentDurableSealed(prevActive)
				}
				h.syncSealedFromStore()
				dseg, ok := h.segs[newRef.SegmentID]
				if !ok {
					dseg = &fuzzOracleSegment{
						segID:     newRef.SegmentID,
						kind:      dstKind,
						oversized: seg.oversized,
						sealed:    seg.oversized,
					}
					h.segs[newRef.SegmentID] = dseg
				}
				dseg.records = append(dseg.records, &fuzzOracleRecord{
					ref:     newRef,
					kind:    dstKind,
					walSeq:  newSeq,
					flags:   want.flags,
					meta:    append([]byte(nil), meta...),
					payload: append([]byte(nil), payload...),
					durable: seg.oversized,
				})
				if !seg.oversized {
					h.activeSegByKind[dstKind] = newRef.SegmentID
				}
				if newRef.SegmentID > h.incarnationMaxSegID {
					h.incarnationMaxSegID = newRef.SegmentID
				}
			}
			seen++
			return nil
		})
		if err != nil {
			h.t.Fatalf("seed=%d step=%d ForEachRecord(seg=%d) failed: %v", h.seed, h.stepIdx, segID, err)
		}
		if seen != len(seg.records) {
			h.t.Fatalf("seed=%d step=%d ForEachRecord(seg=%d) yielded %d records, want %d",
				h.seed, h.stepIdx, segID, seen, len(seg.records))
		}

		// CommitRelocate or AbortRelocate.
		seg.relocHandle = nil
		if h.rng.Intn(2) == 0 {
			seg.eligible = true
			if err := h.st.CommitRelocate(rh); err != nil {
				h.t.Fatalf("seed=%d step=%d CommitRelocate(seg=%d) failed: %v", h.seed, h.stepIdx, segID, err)
			}
			h.reconcileImmediateDeletes([]uint64{segID})
			h.totalRelocs++
			h.logf("CommitRelocate seg=%d", segID)
		} else {
			if err := h.st.AbortRelocate(rh); err != nil {
				h.t.Fatalf("seed=%d step=%d AbortRelocate(seg=%d) failed: %v", h.seed, h.stepIdx, segID, err)
			}
			rh.Abort() // idempotency check
			h.reconcileImmediateDeletes([]uint64{segID})
			h.logf("AbortRelocate seg=%d", segID)
		}
		return
	}

	if len(availSealed) == 0 {
		return
	}
	segID := availSealed[h.rng.Intn(len(availSealed))]
	rh, err := h.st.BeginRelocate(segID)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d BeginRelocate(%d) failed: %v", h.seed, h.stepIdx, segID, err)
	}
	// Duplicate BeginRelocate on same segment must fail with ErrSegmentRelocating.
	if _, dupErr := h.st.BeginRelocate(segID); !errors.Is(dupErr, ErrSegmentRelocating) {
		h.t.Fatalf("seed=%d step=%d duplicate BeginRelocate(%d) = %v, want ErrSegmentRelocating",
			h.seed, h.stepIdx, segID, dupErr)
	}
	h.segs[segID].relocHandle = rh
	h.logf("BeginRelocate seg=%d", segID)
}

func (h *coldlogFuzzHarness) opRecycle() {
	sealedIDs := h.sortedSegIDs(true)
	if len(sealedIDs) == 0 {
		return
	}
	switch h.rng.Intn(2) {
	case 0: // MarkEligibleForRecycle (including on pinned segments!)
		segID := sealedIDs[h.rng.Intn(len(sealedIDs))]
		seg := h.segs[segID]
		hadPins := h.oracleTotalPins(segID) > 0
		deletedNow, err := h.st.MarkEligibleForRecycle(segID)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d MarkEligibleForRecycle(%d) failed: %v", h.seed, h.stepIdx, segID, err)
		}
		seg.eligible = true
		if hadPins && deletedNow {
			h.t.Fatalf("seed=%d step=%d pinned segment %d was deleted by MarkEligibleForRecycle", h.seed, h.stepIdx, segID)
		}
		if !hadPins && !deletedNow {
			h.t.Fatalf("seed=%d step=%d unpinned sealed segment %d was NOT deleted by MarkEligibleForRecycle", h.seed, h.stepIdx, segID)
		}
		if deletedNow {
			delete(h.segs, segID)
			h.totalRecycles++
		}
		h.logf("MarkEligibleForRecycle seg=%d hadPins=%v deletedNow=%v", segID, hadPins, deletedNow)

	case 1: // RecycleEligible
		var expectDeleted []uint64
		for _, id := range sealedIDs {
			seg := h.segs[id]
			if seg.eligible && h.oracleTotalPins(id) == 0 {
				expectDeleted = append(expectDeleted, id)
			}
		}
		n, err := h.st.RecycleEligible()
		if err != nil {
			h.t.Fatalf("seed=%d step=%d RecycleEligible failed: %v", h.seed, h.stepIdx, err)
		}
		if n != len(expectDeleted) {
			h.t.Fatalf("seed=%d step=%d RecycleEligible deleted %d, want %d", h.seed, h.stepIdx, n, len(expectDeleted))
		}
		for _, id := range expectDeleted {
			delete(h.segs, id)
			h.totalRecycles++
		}
		h.logf("RecycleEligible deleted=%d", n)
	}
}

func (h *coldlogFuzzHarness) opExportImportRoundTrip() {
	// Mode A: Export a sealed segment from primary store -> import into a second Store & verify.
	// Mode B: Build a fresh sealed segment in a temporary producer Store -> stream-import into primary Store.
	if h.pendingImport != nil {
		// Finish or advance an in-progress primary import.
		h.advancePendingImport()
		return
	}

	sealedIDs := h.sortedSegIDs(true)
	if len(sealedIDs) > 0 && h.rng.Intn(2) == 0 {
		segID := sealedIDs[h.rng.Intn(len(sealedIDs))]
		seg := h.segs[segID]
		mp, err := h.st.BeginMovePin([]uint64{segID})
		if err != nil {
			h.t.Fatalf("seed=%d step=%d BeginMovePin(%d) for export: %v", h.seed, h.stepIdx, segID, err)
		}
		defer mp.Release()

		var raw []byte
		var off int64
		for {
			chunkSz := 1337 + h.rng.Intn(6000) // intentionally unaligned chunk sizes
			chunk, eof, rerr := h.st.ReadSegmentChunk(segID, off, chunkSz)
			if rerr != nil {
				h.t.Fatalf("seed=%d step=%d ReadSegmentChunk(%d, %d): %v", h.seed, h.stepIdx, segID, off, rerr)
			}
			raw = append(raw, chunk...)
			off += int64(len(chunk))
			if eof {
				break
			}
		}

		// Import into a fresh secondary Store and verify every record + VerifySegment.
		dstDisk := newAlignedSimFS(uint64(h.seed*313 + int64(h.stepIdx) + 99))
		dstSt, err := Open(Config{
			FS:                 dstDisk,
			Clock:              h.clk,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: h.targetSz,
			FlushThreshold:     h.flushThr,
		})
		if err != nil {
			h.t.Fatalf("seed=%d step=%d open dst store: %v", h.seed, h.stepIdx, err)
		}
		defer dstSt.Close()

		w, err := dstSt.NewImportSegmentWriter(segID)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d dst NewImportSegmentWriter(%d): %v", h.seed, h.stepIdx, segID, err)
		}
		// Stream with midpoint Close + ResumeImportSegmentWriter + overlapping chunk!
		mid := len(raw) / 2
		if mid > PageSize {
			if err := w.WriteChunk(0, raw[:mid]); err != nil {
				h.t.Fatalf("seed=%d step=%d dst WriteChunk(0..%d): %v", h.seed, h.stepIdx, mid, err)
			}
			if err := w.Sync(); err != nil {
				h.t.Fatalf("seed=%d step=%d dst Sync: %v", h.seed, h.stepIdx, err)
			}
			if err := w.Close(); err != nil {
				h.t.Fatalf("seed=%d step=%d dst Close: %v", h.seed, h.stepIdx, err)
			}
			w, err = dstSt.ResumeImportSegmentWriter(segID)
			if err != nil {
				h.t.Fatalf("seed=%d step=%d dst ResumeImportSegmentWriter(%d): %v", h.seed, h.stepIdx, segID, err)
			}
			resumeOff := w.Offset()
			// Send an overlapping prefix before resumeOff to test idempotent overlap handling.
			overlapStart := resumeOff - 128
			if overlapStart < 0 {
				overlapStart = 0
			}
			if err := w.WriteChunk(overlapStart, raw[overlapStart:]); err != nil {
				h.t.Fatalf("seed=%d step=%d dst WriteChunk(overlap): %v", h.seed, h.stepIdx, err)
			}
		} else {
			if err := w.WriteChunk(0, raw); err != nil {
				h.t.Fatalf("seed=%d step=%d dst WriteChunk(all): %v", h.seed, h.stepIdx, err)
			}
		}
		if _, err := w.Finalize(); err != nil {
			h.t.Fatalf("seed=%d step=%d dst Finalize(%d): %v", h.seed, h.stepIdx, segID, err)
		}
		if err := dstSt.VerifySegment(segID); err != nil {
			h.t.Fatalf("seed=%d step=%d dst VerifySegment(%d): %v", h.seed, h.stepIdx, segID, err)
		}
		ctx := context.Background()
		for _, rec := range seg.records {
			got, rerr := dstSt.ReadRecord(ctx, uint64(rec.kind), rec.ref)
			if rerr != nil {
				h.t.Fatalf("seed=%d step=%d dst ReadRecord(%d, %d): %v", h.seed, h.stepIdx, segID, rec.ref.Offset, rerr)
			}
			if got.WALSeq != rec.walSeq || !bytes.Equal(got.Meta, rec.meta) || !bytes.Equal(got.Payload, rec.payload) {
				h.t.Fatalf("seed=%d step=%d dst ReadRecord mismatch seg=%d off=%d", h.seed, h.stepIdx, segID, rec.ref.Offset)
			}
		}
		h.totalExports++
		h.logf("ExportImportToSecondStore seg=%d bytes=%d recs=%d", segID, len(raw), len(seg.records))
		return
	}

	// Mode B: Produce a sealed segment with a fresh segID and stream-import it into primary store.
	newSegID := h.st.NextSegID() + uint64(h.rng.Intn(2))
	srcDisk := newAlignedSimFS(uint64(h.seed*521 + int64(h.stepIdx) + 7))
	srcSt, err := Open(Config{
		FS:                 srcDisk,
		Clock:              h.clk,
		IOPoolSyncMode:     true,
		MinNextSegID:       newSegID,
		PartitionID:        uint32(10 + h.seed%7),
		Epoch:              uint64(1 + h.seed%5),
		SegmentTargetBytes: h.targetSz,
		FlushThreshold:     h.flushThr,
	})
	if err != nil {
		h.t.Fatalf("seed=%d step=%d open producer store: %v", h.seed, h.stepIdx, err)
	}

	kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
	nRecs := 1 + h.rng.Intn(3)
	var recs []*fuzzOracleRecord
	for i := 0; i < nRecs; i++ {
		h.nextWALSeq++
		ws := h.nextWALSeq
		fl := uint32(ws ^ 0x13572468)
		m, p := h.makePayloadAndMeta(kind, ws)
		if len(p) > 4096 {
			p = p[:1024]
		}
		ref, aerr := srcSt.Append(kind, ws, fl, m, p)
		if aerr != nil {
			_ = srcSt.Close()
			h.t.Fatalf("seed=%d step=%d producer Append: %v", h.seed, h.stepIdx, aerr)
		}
		if ref.SegmentID != newSegID {
			break // don't spill into a 2nd segment
		}
		recs = append(recs, &fuzzOracleRecord{
			ref:     ref,
			kind:    kind,
			walSeq:  ws,
			flags:   fl,
			meta:    m,
			payload: p,
			durable: true,
		})
	}
	if _, sealed, serr := srcSt.Seal(kind); serr != nil || !sealed {
		_ = srcSt.Close()
		h.t.Fatalf("seed=%d step=%d producer Seal: sealed=%v err=%v", h.seed, h.stepIdx, sealed, serr)
	}
	var raw []byte
	var off int64
	for {
		chunk, eof, rerr := srcSt.ReadSegmentChunk(newSegID, off, 8192)
		if rerr != nil {
			_ = srcSt.Close()
			h.t.Fatalf("seed=%d step=%d producer ReadSegmentChunk: %v", h.seed, h.stepIdx, rerr)
		}
		raw = append(raw, chunk...)
		off += int64(len(chunk))
		if eof {
			break
		}
	}
	_ = srcSt.Close()

	// Reserve newSegID in the allocator so interleaved live Appends while this
	// import is open cannot claim the same segment ID before Finalize.
	h.st.AdvanceNextSegID(newSegID + 1)

	w, err := h.st.NewImportSegmentWriter(newSegID)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d primary NewImportSegmentWriter(%d): %v", h.seed, h.stepIdx, newSegID, err)
	}
	// Either write half now (leaving pendingImport open so a crash may hit mid-import!)
	// or finish immediately.
	if h.rng.Intn(3) == 0 && len(raw) >= 2*PageSize {
		half := len(raw) / 2
		if err := w.WriteChunk(0, raw[:half]); err != nil {
			_ = w.Abort()
			h.t.Fatalf("seed=%d step=%d primary WriteChunk(half): %v", h.seed, h.stepIdx, err)
		}
		if h.rng.Intn(2) == 0 {
			if err := w.Sync(); err != nil {
				_ = w.Abort()
				h.t.Fatalf("seed=%d step=%d primary import Sync: %v", h.seed, h.stepIdx, err)
			}
		}
		h.pendingImport = &fuzzPendingImport{
			segID:   newSegID,
			writer:  w,
			raw:     raw,
			written: half,
			kind:    kind,
			records: recs,
		}
		h.logf("BeginPrimaryImport seg=%d partial=%d/%d", newSegID, half, len(raw))
		return
	}

	if err := w.WriteChunk(0, raw); err != nil {
		_ = w.Abort()
		h.t.Fatalf("seed=%d step=%d primary WriteChunk(full): %v", h.seed, h.stepIdx, err)
	}
	if _, err := w.Finalize(); err != nil {
		h.t.Fatalf("seed=%d step=%d primary Finalize(%d): %v", h.seed, h.stepIdx, newSegID, err)
	}
	h.segs[newSegID] = &fuzzOracleSegment{
		segID:   newSegID,
		kind:    kind,
		records: recs,
		sealed:  true,
	}
	h.syncSealedFromStore()
	if newSegID > h.incarnationMaxSegID {
		h.incarnationMaxSegID = newSegID
	}
	h.totalImports++
	h.logf("ImportIntoPrimary seg=%d bytes=%d recs=%d", newSegID, len(raw), len(recs))
}

func (h *coldlogFuzzHarness) advancePendingImport() {
	pi := h.pendingImport
	if pi == nil {
		return
	}
	if h.rng.Intn(4) == 0 {
		// Abort import cleanly.
		if err := pi.writer.Abort(); err != nil {
			h.t.Fatalf("seed=%d step=%d pendingImport Abort(%d): %v", h.seed, h.stepIdx, pi.segID, err)
		}
		h.pendingImport = nil
		h.logf("AbortPrimaryImport seg=%d", pi.segID)
		return
	}
	if err := pi.writer.WriteChunk(int64(pi.written), pi.raw[pi.written:]); err != nil {
		h.t.Fatalf("seed=%d step=%d pendingImport WriteChunk(%d): %v", h.seed, h.stepIdx, pi.segID, err)
	}
	if _, err := pi.writer.Finalize(); err != nil {
		h.t.Fatalf("seed=%d step=%d pendingImport Finalize(%d): %v", h.seed, h.stepIdx, pi.segID, err)
	}
	h.pendingImport = nil
	h.segs[pi.segID] = &fuzzOracleSegment{
		segID:   pi.segID,
		kind:    pi.kind,
		records: pi.records,
		sealed:  true,
	}
	h.syncSealedFromStore()
	if pi.segID > h.incarnationMaxSegID {
		h.incarnationMaxSegID = pi.segID
	}
	h.totalImports++
	h.logf("FinalizePendingImport seg=%d recs=%d", pi.segID, len(pi.records))
}

func (h *coldlogFuzzHarness) opScrubAndVerify() {
	res, err := h.st.ScrubNextSegment(context.Background(), int64(2*PageSize))
	if err != nil {
		h.t.Fatalf("seed=%d step=%d ScrubNextSegment failed: %v", h.seed, h.stepIdx, err)
	}
	if res.Corrupt {
		h.t.Fatalf("seed=%d step=%d ScrubNextSegment reported corruption on healthy seg %d: %+v",
			h.seed, h.stepIdx, res.SegmentID, res)
	}
	h.logf("ScrubNextSegment seg=%d bytes=%d recs=%d completed=%v",
		res.SegmentID, res.BytesRead, res.RecordsVerified, res.SegmentCompleted)
}

// opLiveIOFault injects transient ENOSPC / EIO on Write, Fdatasync, SyncDir,
// Rename, or Remove during live operations, verifying recoverable ENOSPC keeps
// the store alive for live retry and fatal faults latch ErrColdHalted cleanly
// before recovery.
func (h *coldlogFuzzHarness) opLiveIOFault() {
	h.totalFaultsInjected++
	choice := h.rng.Intn(9)
	switch choice {
	case 0: // Recoverable ENOSPC on Pwrite during Append (keep store ALIVE, retry live!)
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		h.nextWALSeq++
		walSeq := h.nextWALSeq
		flags := uint32(walSeq ^ 0xCAFEBABE)
		// Force payload >= FlushThreshold so Append actually triggers Pwrite!
		meta := make([]byte, 32)
		binary.LittleEndian.PutUint64(meta[0:8], walSeq)
		payload := bytes.Repeat([]byte{byte(walSeq)}, h.flushThr+37)
		maxP := int(h.targetSz-HeaderSize-FooterSize) - RecordHeaderSize - len(meta) - 64
		if len(payload) > maxP {
			payload = payload[:maxP]
		}
		prevActive := h.activeSegByKind[kind]

		failCount := 1 + h.rng.Intn(2) // 2 exercises dirtyTailPage fallback too!
		skip := h.rng.Intn(2)          // 0 hits first Pwrite; 1 hits auto-seal footer or header Pwrite
		h.fs.InjectPwrite(syscall.ENOSPC, skip, failCount)
		ref, err := h.st.Append(kind, walSeq, flags, meta, payload)
		h.fs.ClearFaults()
		h.syncSealedFromStore()

		if err == nil {
			// Fault didn't trigger (e.g. skip=1 with single Pwrite), record normally.
			if prevActive != 0 && prevActive != ref.SegmentID {
				h.markSegmentDurableSealed(prevActive)
			}
			seg, ok := h.segs[ref.SegmentID]
			if !ok {
				seg = &fuzzOracleSegment{segID: ref.SegmentID, kind: kind}
				h.segs[ref.SegmentID] = seg
			}
			seg.records = append(seg.records, &fuzzOracleRecord{
				ref: ref, kind: kind, walSeq: walSeq, flags: flags, meta: meta, payload: payload,
			})
			h.activeSegByKind[kind] = ref.SegmentID
			if ref.SegmentID > h.incarnationMaxSegID {
				h.incarnationMaxSegID = ref.SegmentID
			}
			return
		}
		if !errors.Is(err, ErrNoSpace) {
			h.t.Fatalf("seed=%d step=%d ENOSPC Append returned %v, want ErrNoSpace", h.seed, h.stepIdx, err)
		}
		if h.st.HaltedErr() != nil {
			h.t.Fatalf("seed=%d step=%d ENOSPC Pwrite during Append must NOT halt store, got %v",
				h.seed, h.stepIdx, h.st.HaltedErr())
		}
		h.assertColdlogInvariants("after-enospc-append")

		// Occasionally crash immediately after ENOSPC (including dirtyTailPage!) before retrying.
		if h.rng.Intn(4) == 0 {
			h.logf("LiveFault ENOSPC Append(skip=%d count=%d) -> immediate crash before retry", skip, failCount)
			h.crashAndReopen(h.nextCrashMode(), "crash-after-enospc-append")
			return
		}

		// Live retry WITHOUT restarting!
		prevActive = h.activeSegByKind[kind]
		ref, err = h.st.Append(kind, walSeq, flags, meta, payload)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d live retry Append after ENOSPC failed: %v", h.seed, h.stepIdx, err)
		}
		if prevActive != 0 && prevActive != ref.SegmentID {
			h.markSegmentDurableSealed(prevActive)
		}
		h.syncSealedFromStore()
		seg, ok := h.segs[ref.SegmentID]
		if !ok {
			seg = &fuzzOracleSegment{segID: ref.SegmentID, kind: kind}
			h.segs[ref.SegmentID] = seg
		}
		seg.records = append(seg.records, &fuzzOracleRecord{
			ref: ref, kind: kind, walSeq: walSeq, flags: flags, meta: meta, payload: payload,
		})
		h.activeSegByKind[kind] = ref.SegmentID
		if ref.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = ref.SegmentID
		}
		h.logf("LiveFault ENOSPC Append(skip=%d count=%d) -> recovered & retried seg=%d", skip, failCount, ref.SegmentID)

	case 1: // Recoverable ENOSPC on Pwrite during SyncAll or Seal (data flush OR footer write!)
		// Ensure there is buffered data to flush.
		h.opAppend()
		doSeal := h.rng.Intn(2) == 0
		skip := 0
		if doSeal && h.rng.Intn(2) == 0 {
			// Skip data flush Pwrite to hit ENOSPC specifically on Seal's footer Pwrite!
			skip = 1
		}
		h.fs.InjectPwrite(syscall.ENOSPC, skip, 1)
		var err error
		if doSeal {
			_, err = h.st.SealAll()
		} else {
			err = h.st.SyncAll()
		}
		h.fs.ClearFaults()
		h.syncSealedFromStore()

		if err != nil {
			if !errors.Is(err, ErrNoSpace) {
				h.t.Fatalf("seed=%d step=%d ENOSPC Sync/Seal returned %v, want ErrNoSpace", h.seed, h.stepIdx, err)
			}
			if h.st.HaltedErr() != nil {
				h.t.Fatalf("seed=%d step=%d ENOSPC Pwrite on Sync/Seal must NOT halt store, got %v",
					h.seed, h.stepIdx, h.st.HaltedErr())
			}
			h.assertColdlogInvariants("after-enospc-sync-or-seal")
			if h.rng.Intn(4) == 0 {
				h.logf("LiveFault ENOSPC doSeal=%v skip=%d -> immediate crash before retry", doSeal, skip)
				h.crashAndReopen(h.nextCrashMode(), "crash-after-enospc-sync-or-seal")
				return
			}
		}
		// Retry live!
		if doSeal {
			infos, rerr := h.st.SealAll()
			if rerr != nil {
				h.t.Fatalf("seed=%d step=%d live retry SealAll failed: %v", h.seed, h.stepIdx, rerr)
			}
			for _, info := range infos {
				h.markSegmentDurableSealed(info.SegmentID)
			}
		} else {
			if rerr := h.st.SyncAll(); rerr != nil {
				h.t.Fatalf("seed=%d step=%d live retry SyncAll failed: %v", h.seed, h.stepIdx, rerr)
			}
			for _, seg := range h.segs {
				for _, rec := range seg.records {
					rec.durable = true
				}
			}
		}
		h.logf("LiveFault ENOSPC doSeal=%v skip=%d -> recovered & retried live", doSeal, skip)

	case 2: // Recoverable ENOSPC on WriteChunk during ImportSegmentWriter (keep store ALIVE, retry live!)
		if h.pendingImport != nil {
			h.advancePendingImport()
		}
		newSegID := h.st.NextSegID()
		raw, recs, kind := h.buildProducerSegment(newSegID)
		// Reserve newSegID in the allocator so interleaved live Appends while this
	// import is open cannot claim the same segment ID before Finalize.
	h.st.AdvanceNextSegID(newSegID + 1)

	w, err := h.st.NewImportSegmentWriter(newSegID)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d NewImportSegmentWriter(%d): %v", h.seed, h.stepIdx, newSegID, err)
		}
		h.fs.InjectPwrite(syscall.ENOSPC, 0, 1)
		werr := w.WriteChunk(0, raw)
		h.fs.ClearFaults()
		if werr == nil {
			h.t.Fatalf("seed=%d step=%d expected ENOSPC on import WriteChunk", h.seed, h.stepIdx)
		}
		if h.st.HaltedErr() != nil {
			h.t.Fatalf("seed=%d step=%d ENOSPC on import WriteChunk must NOT halt store: %v",
				h.seed, h.stepIdx, h.st.HaltedErr())
		}
		// Live retry WriteChunk from offset 0 without reopening!
		if err := w.WriteChunk(0, raw); err != nil {
			_ = w.Abort()
			h.t.Fatalf("seed=%d step=%d live retry WriteChunk failed: %v", h.seed, h.stepIdx, err)
		}
		if _, err := w.Finalize(); err != nil {
			h.t.Fatalf("seed=%d step=%d Finalize after ENOSPC retry failed: %v", h.seed, h.stepIdx, err)
		}
		h.segs[newSegID] = &fuzzOracleSegment{segID: newSegID, kind: kind, records: recs, sealed: true}
		h.syncSealedFromStore()
		if newSegID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = newSegID
		}
		h.totalImports++
		h.logf("LiveFault ENOSPC ImportSegmentWriter.WriteChunk -> retried live seg=%d", newSegID)

	case 3: // Fatal Fdatasync error (ENOSPC or EIO, with fsyncgate, data OR footer!) -> Halt -> Kill+Reopen+PowerLoss!
		h.opAppend()
		injErr := syscall.EIO
		if h.rng.Intn(2) == 0 {
			injErr = syscall.ENOSPC
		}
		fsyncGate := h.rng.Intn(2) == 0
		doSeal := h.rng.Intn(2) == 0
		skip := 0
		if doSeal && h.rng.Intn(2) == 0 {
			// Skip data Fdatasync to hit failure specifically on Seal's footer Fdatasync!
			skip = 1
		}
		h.fs.InjectFdatasync(injErr, skip, 1, fsyncGate)
		var err error
		if !doSeal {
			err = h.st.SyncAll()
		} else {
			_, err = h.st.SealAll()
		}
		h.fs.ClearFaults()
		h.syncSealedFromStore()
		if !errors.Is(err, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d failed Fdatasync (doSeal=%v skip=%d) returned %v, want ErrColdHalted",
				h.seed, h.stepIdx, doSeal, skip, err)
		}
		if h.st.HaltedErr() == nil {
			h.t.Fatalf("seed=%d step=%d store not halted after Fdatasync error", h.seed, h.stepIdx)
		}
		// Verify further mutations fail with ErrColdHalted.
		if serr := h.st.SyncAll(); !errors.Is(serr, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d SyncAll while halted = %v, want ErrColdHalted", h.seed, h.stepIdx, serr)
		}
		h.assertColdlogInvariants("after-fdatasync-halt")
		h.logf("LiveFault Fdatasync(%v, gate=%v) -> halted, recovering", injErr, fsyncGate)
		if h.rng.Intn(2) == 0 {
			// Kill (page cache intact) -> Open -> immediate PowerLossDropAll double-crash!
			h.killAndReopen("after-fdatasync-halt-kill")
			h.crashAndReopen(sim.PowerLossDropAll, "double-crash-after-fdatasync-reopen")
		} else {
			h.crashAndReopen(h.nextCrashMode(), "after-fdatasync-halt-crash")
		}

	case 4: // Fatal SyncDir error during SyncAll / Seal -> Halt -> Crash+Reopen!
		// Seal any active segment on stream 1 so next Append creates a brand-new dirSynced=false file.
		if info, sealed, err := h.st.Seal(fuzzStreamImmediate); err == nil && sealed {
			h.markSegmentDurableSealed(info.SegmentID)
		}
		h.nextWALSeq++
		ws := h.nextWALSeq
		m, p := h.makePayloadAndMeta(fuzzStreamImmediate, ws)
		ref, err := h.st.Append(fuzzStreamImmediate, ws, 0, m, p)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d Append before SyncDir fault: %v", h.seed, h.stepIdx, err)
		}
		seg, ok := h.segs[ref.SegmentID]
		if !ok {
			seg = &fuzzOracleSegment{segID: ref.SegmentID, kind: fuzzStreamImmediate}
			h.segs[ref.SegmentID] = seg
		}
		seg.records = append(seg.records, &fuzzOracleRecord{
			ref: ref, kind: fuzzStreamImmediate, walSeq: ws, meta: m, payload: p,
		})
		h.activeSegByKind[fuzzStreamImmediate] = ref.SegmentID

		h.fs.InjectSyncDir(syscall.EIO, 0, 1)
		err = h.st.Sync(fuzzStreamImmediate)
		h.fs.ClearFaults()
		if !errors.Is(err, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d SyncDir fault returned %v, want ErrColdHalted", h.seed, h.stepIdx, err)
		}
		h.assertColdlogInvariants("after-syncdir-halt")
		h.logf("LiveFault SyncDir(EIO) -> halted, crashing")
		h.crashAndReopen(h.nextCrashMode(), "after-syncdir-halt-crash")

	case 5: // Fatal Rename or SyncDir error during ImportSegmentWriter.Finalize -> Halt -> Crash+Reopen!
		if h.pendingImport != nil {
			h.advancePendingImport()
		}
		newSegID := h.st.NextSegID()
		raw, recs, kind := h.buildProducerSegment(newSegID)
		// Reserve newSegID in the allocator so interleaved live Appends while this
	// import is open cannot claim the same segment ID before Finalize.
	h.st.AdvanceNextSegID(newSegID + 1)

	w, err := h.st.NewImportSegmentWriter(newSegID)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d NewImportSegmentWriter(%d): %v", h.seed, h.stepIdx, newSegID, err)
		}
		if err := w.WriteChunk(0, raw); err != nil {
			_ = w.Abort()
			h.t.Fatalf("seed=%d step=%d WriteChunk before Finalize fault: %v", h.seed, h.stepIdx, err)
		}
		failRename := h.rng.Intn(2) == 0
		if failRename {
			h.fs.InjectRename(syscall.EIO, 0, 1)
		} else {
			h.fs.InjectSyncDir(syscall.EIO, 0, 1)
		}
		_, ferr := w.Finalize()
		h.fs.ClearFaults()
		if !errors.Is(ferr, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d Finalize fault (rename=%v) = %v, want ErrColdHalted",
				h.seed, h.stepIdx, failRename, ferr)
		}
		if !failRename {
			// Rename succeeded before SyncDir failed; on PowerLossReorderSubset or Kill
			// the renamed segment might survive reopen as a valid sealed segment!
			h.segs[newSegID] = &fuzzOracleSegment{
				segID:           newSegID,
				kind:            kind,
				records:         recs,
				sealed:          true,
				deleteUncertain: true, // may or may not survive crash
			}
		}
		h.logf("LiveFault Import Finalize (failRename=%v) -> halted, crashing", failRename)
		h.crashAndReopen(h.nextCrashMode(), "after-import-finalize-halt")

	case 6: // Fatal Remove or SyncDir error during Recycle -> Halt -> Crash+Reopen!
		var targetID uint64
		for _, id := range h.sortedSegIDs(true) {
			if h.oracleTotalPins(id) == 0 {
				targetID = id
				break
			}
		}
		if targetID == 0 {
			return
		}
		failRemove := h.rng.Intn(2) == 0
		if failRemove {
			h.fs.InjectRemove(syscall.EIO, 0, 1)
		} else {
			h.fs.InjectSyncDir(syscall.EIO, 0, 1)
		}
		_, rerr := h.st.MarkEligibleForRecycle(targetID)
		h.fs.ClearFaults()
		if !errors.Is(rerr, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d Recycle fault (failRemove=%v) = %v, want ErrColdHalted",
				h.seed, h.stepIdx, failRemove, rerr)
		}
		// Mark deleteUncertain: if Remove failed, it stays on disk; if SyncDir failed,
		// DropAll resurrects it while Kill drops it.
		h.segs[targetID].deleteUncertain = true
		h.logf("LiveFault Recycle seg=%d (failRemove=%v) -> halted, crashing", targetID, failRemove)
		h.crashAndReopen(h.nextCrashMode(), "after-recycle-halt")

	case 7: // Recoverable ENOSPC during oversized Append / AppendPageAligned -> clean unlink, NO halt, live retry!
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		h.nextWALSeq++
		walSeq := h.nextWALSeq
		flags := uint32(walSeq ^ 0xFEEDFACE)
		meta, payload := h.makeOversizedPayloadAndMeta(kind, walSeq)
		prevActive := h.activeSegByKind[kind]
		skip := h.rng.Intn(3) // 0=header, 1=data, 2=meta/footer

		h.fs.InjectPwrite(syscall.ENOSPC, skip, 1)
		var ref PayloadRef
		var err error
		if h.rng.Intn(2) == 0 {
			ref, err = h.st.AppendPageAligned(kind, walSeq, flags, meta, payload)
		} else {
			ref, err = h.st.Append(kind, walSeq, flags, meta, payload)
		}
		h.fs.ClearFaults()

		if err == nil {
			h.segs[ref.SegmentID] = &fuzzOracleSegment{
				segID: ref.SegmentID, kind: kind, oversized: true, sealed: true,
				records: []*fuzzOracleRecord{{ref: ref, kind: kind, walSeq: walSeq, flags: flags, meta: meta, payload: payload, durable: true}},
			}
			if ref.SegmentID > h.incarnationMaxSegID {
				h.incarnationMaxSegID = ref.SegmentID
			}
			return
		}
		if !errors.Is(err, ErrNoSpace) {
			h.t.Fatalf("seed=%d step=%d ENOSPC oversized Append returned %v, want ErrNoSpace", h.seed, h.stepIdx, err)
		}
		if h.st.HaltedErr() != nil {
			h.t.Fatalf("seed=%d step=%d ENOSPC oversized Append must NOT halt store, got %v", h.seed, h.stepIdx, h.st.HaltedErr())
		}
		if h.activeSegByKind[kind] != prevActive {
			h.t.Fatalf("seed=%d step=%d ENOSPC oversized Append altered active segment on kind %d", h.seed, h.stepIdx, kind)
		}
		h.assertColdlogInvariants("after-enospc-oversized-append")

		// Live retry without restart must succeed cleanly!
		ref, err = h.st.AppendPageAligned(kind, walSeq, flags, meta, payload)
		if err != nil {
			h.t.Fatalf("seed=%d step=%d live retry oversized AppendPageAligned failed: %v", h.seed, h.stepIdx, err)
		}
		h.segs[ref.SegmentID] = &fuzzOracleSegment{
			segID: ref.SegmentID, kind: kind, oversized: true, sealed: true,
			records: []*fuzzOracleRecord{{ref: ref, kind: kind, walSeq: walSeq, flags: flags, meta: meta, payload: payload, durable: true}},
		}
		if ref.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = ref.SegmentID
		}
		h.logf("LiveFault ENOSPC oversized Append(skip=%d) -> clean unlink + live retry seg=%d", skip, ref.SegmentID)

	case 8: // fsyncgate crash after oversized + normal seal on the SAME StreamKind!
		kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
		// 1. Ensure a normal active segment exists on kind.
		if h.activeSegByKind[kind] == 0 {
			h.nextWALSeq++
			ws := h.nextWALSeq
			m, p := h.makePayloadAndMeta(kind, ws)
			ref, aerr := h.st.Append(kind, ws, 0, m, p)
			if aerr != nil {
				h.t.Fatalf("seed=%d step=%d Append normal before oversized fsyncgate: %v", h.seed, h.stepIdx, aerr)
			}
			h.segs[ref.SegmentID] = &fuzzOracleSegment{
				segID: ref.SegmentID, kind: kind,
				records: []*fuzzOracleRecord{{ref: ref, kind: kind, walSeq: ws, meta: m, payload: p}},
			}
			h.activeSegByKind[kind] = ref.SegmentID
			if ref.SegmentID > h.incarnationMaxSegID {
				h.incarnationMaxSegID = ref.SegmentID
			}
		}
		normalSegID := h.activeSegByKind[kind]

		// 2. Append an oversized segment on the SAME kind (allocating segID > normalSegID).
		h.nextWALSeq++
		ows := h.nextWALSeq
		om, op := h.makeOversizedPayloadAndMeta(kind, ows)
		oref, oerr := h.st.AppendPageAligned(kind, ows, 0, om, op)
		if oerr != nil {
			h.t.Fatalf("seed=%d step=%d oversized Append before fsyncgate: %v", h.seed, h.stepIdx, oerr)
		}
		h.segs[oref.SegmentID] = &fuzzOracleSegment{
			segID: oref.SegmentID, kind: kind, oversized: true, sealed: true,
			records: []*fuzzOracleRecord{{ref: oref, kind: kind, walSeq: ows, meta: om, payload: op, durable: true}},
		}
		if oref.SegmentID > h.incarnationMaxSegID {
			h.incarnationMaxSegID = oref.SegmentID
		}

		// 3. Fail normalSegID's footer Fdatasync with fsyncgate -> Kill -> Open -> PowerLossDropAll!
		// Because oversized segID > normalSegID on the same StreamKind, recover() MUST
		// key lastSealed by (kind, oversized) so saveFooter still runs on normalSegID!
		h.fs.InjectFdatasync(syscall.EIO, 1, 1, true)
		_, _, serr := h.st.Seal(kind)
		h.fs.ClearFaults()
		if !errors.Is(serr, ErrColdHalted) {
			h.t.Fatalf("seed=%d step=%d Seal(%d) fsyncgate after oversized seg = %v, want ErrColdHalted",
				h.seed, h.stepIdx, kind, serr)
		}
		h.logf("LiveFault fsyncgate normalSeg=%d masked-by oversizedSeg=%d kind=%d -> kill+reopen+dropall",
			normalSegID, oref.SegmentID, kind)
		h.killAndReopen("after-oversized-fsyncgate-kill")
		h.crashAndReopen(sim.PowerLossDropAll, "after-oversized-fsyncgate-dropall")
	}
}

func (h *coldlogFuzzHarness) buildProducerSegment(segID uint64) ([]byte, []*fuzzOracleRecord, StreamKind) {
	h.t.Helper()
	srcDisk := newAlignedSimFS(uint64(h.seed*977 + int64(h.stepIdx) + int64(segID)))
	srcSt, err := Open(Config{
		FS:                 srcDisk,
		Clock:              h.clk,
		IOPoolSyncMode:     true,
		MinNextSegID:       segID,
		PartitionID:        uint32(10 + h.seed%7),
		Epoch:              uint64(1 + h.seed%5),
		SegmentTargetBytes: h.targetSz,
		FlushThreshold:     h.flushThr,
	})
	if err != nil {
		h.t.Fatalf("seed=%d step=%d producer Open: %v", h.seed, h.stepIdx, err)
	}
	defer srcSt.Close()

	kind := fuzzStreamKinds[h.rng.Intn(len(fuzzStreamKinds))]
	h.nextWALSeq++
	ws := h.nextWALSeq
	fl := uint32(ws ^ 0x24681357)
	m := make([]byte, 32)
	binary.LittleEndian.PutUint64(m[0:8], ws)
	p := bytes.Repeat([]byte{byte(ws ^ 0x3C)}, 1500)
	ref, err := srcSt.Append(kind, ws, fl, m, p)
	if err != nil {
		h.t.Fatalf("seed=%d step=%d producer Append: %v", h.seed, h.stepIdx, err)
	}
	if _, sealed, err := srcSt.Seal(kind); err != nil || !sealed {
		h.t.Fatalf("seed=%d step=%d producer Seal: sealed=%v err=%v", h.seed, h.stepIdx, sealed, err)
	}
	var raw []byte
	var off int64
	for {
		chunk, eof, rerr := srcSt.ReadSegmentChunk(segID, off, 4096)
		if rerr != nil {
			h.t.Fatalf("seed=%d step=%d producer ReadSegmentChunk: %v", h.seed, h.stepIdx, rerr)
		}
		raw = append(raw, chunk...)
		off += int64(len(chunk))
		if eof {
			break
		}
	}
	return raw, []*fuzzOracleRecord{{
		ref: ref, kind: kind, walSeq: ws, flags: fl, meta: m, payload: p, durable: true,
	}}, kind
}

// crashAndReopen simulates an abrupt power loss (without clean Close first),
// closes the dead Store handles, reopens from SimFS, reconciles the oracle
// with the strict prefix durability invariant, and runs assertColdlogInvariants.
func (h *coldlogFuzzHarness) crashAndReopen(mode sim.PowerLossMode, reason string) {
	h.t.Helper()
	h.fs.ClearFaults()
	h.disk.Crash(mode)
	_ = h.st.Close()
	h.totalCrashes++
	h.reopenAndReconcile(reason)
}

func (h *coldlogFuzzHarness) killAndReopen(reason string) {
	h.t.Helper()
	h.fs.ClearFaults()
	h.disk.Kill()
	_ = h.st.Close()
	h.totalCrashes++
	h.reopenAndReconcile(reason)
}

func (h *coldlogFuzzHarness) reopenAndReconcile(reason string) {
	h.t.Helper()
	// All in-memory pins and pending import writers vanish on process death.
	h.snapPins = nil
	h.movePins = nil
	h.pendingImport = nil
	h.activeSegByKind = make(map[StreamKind]uint64)

	// Occasionally inject a transient SyncDir failure during Open() recovery and
	// verify Open() fails cleanly without corrupting or losing data on retry.
	if h.rng.Intn(6) == 0 {
		h.fs.InjectSyncDir(syscall.ENOSPC, 0, 1)
		_, openErr := Open(h.storeConfig())
		h.fs.ClearFaults()
		if !errors.Is(openErr, syscall.ENOSPC) {
			h.t.Fatalf("seed=%d step=%d [%s]: transient Open SyncDir fault returned %v, want ENOSPC",
				h.seed, h.stepIdx, reason, openErr)
		}
	}

	h.openStore()

	listed := h.st.ListSegments()
	listedMap := make(map[uint64]SegmentInfo, len(listed))
	for _, info := range listed {
		listedMap[info.SegmentID] = info
	}

	// Reconcile every segment in oracle against recovered segments:
	// 1. Every durable non-uncertain record MUST survive.
	// 2. Every surviving segment's records MUST be an exact prefix of length
	//    info.RecordCount >= durableCount.
	// 3. Every surviving record is promoted to durable=true (since Open()
	//    persists & fsyncs all recovered segments + SyncDir!).
	nextSegs := make(map[uint64]*fuzzOracleSegment, len(listedMap))
	for id, oseg := range h.segs {
		var durableCount int
		for _, rec := range oseg.records {
			if rec.durable {
				durableCount++
			}
		}
		info, ok := listedMap[id]
		if !ok {
			if durableCount > 0 && !oseg.deleteUncertain {
				h.t.Fatalf("seed=%d step=%d [%s]: DURABLE DATA LOSS! seg %d with %d durable records vanished after crash/reopen",
					h.seed, h.stepIdx, reason, id, durableCount)
			}
			continue
		}
		if int(info.RecordCount) < durableCount {
			h.t.Fatalf("seed=%d step=%d [%s]: DURABLE RECORD LOSS! seg %d recovered RecordCount=%d < durableCount=%d",
				h.seed, h.stepIdx, reason, id, info.RecordCount, durableCount)
		}
		if int(info.RecordCount) > len(oseg.records) {
			h.t.Fatalf("seed=%d step=%d [%s]: PHANTOM RECORDS! seg %d recovered RecordCount=%d > appended %d",
				h.seed, h.stepIdx, reason, id, info.RecordCount, len(oseg.records))
		}
		if oseg.sealed && !info.Sealed && !oseg.deleteUncertain {
			h.t.Fatalf("seed=%d step=%d [%s]: durable sealed seg %d regressed to unsealed on reopen",
				h.seed, h.stepIdx, reason, id)
		}

		surviving := make([]*fuzzOracleRecord, info.RecordCount)
		for i := 0; i < int(info.RecordCount); i++ {
			rec := oseg.records[i]
			rec.durable = true // Open() durably persisted + SyncDir'd every surviving record!
			surviving[i] = rec
		}
		nextSegs[id] = &fuzzOracleSegment{
			segID:     id,
			kind:      info.StreamKind,
			oversized: isOversizedSingle(info.Flags),
			records:   surviving,
			sealed:    info.Sealed,
		}
		if !info.Sealed {
			h.activeSegByKind[info.StreamKind] = id
		}
	}

	// Ensure no unknown phantom segments appeared on disk.
	for id := range listedMap {
		if _, ok := nextSegs[id]; !ok {
			h.t.Fatalf("seed=%d step=%d [%s]: unexpected phantom segment %d appeared after reopen",
				h.seed, h.stepIdx, reason, id)
		}
	}

	h.segs = nextSegs
	h.justReopened = true
	h.assertColdlogInvariants(reason)
}

func (h *coldlogFuzzHarness) opCrashScenario() {
	mode := h.nextCrashMode()
	// If we just reopened, perform a DOUBLE CRASH immediately before any new sync/seal!
	if h.justReopened {
		h.logf("DOUBLE CRASH right after reopen (mode=%v)", mode)
		h.crashAndReopen(mode, "double-crash-after-reopen")
		return
	}

	// Otherwise perform a targeted crash after a specific interesting boundary.
	switch h.rng.Intn(5) {
	case 0: // Crash right after unsynced Append (+ optional Flush without Sync)
		h.opAppend()
		if h.rng.Intn(2) == 0 {
			h.opFlush()
		}
		h.logf("Crash after unsynced Append (mode=%v)", mode)
		h.crashAndReopen(mode, "crash-after-unsynced-append")

	case 1: // Crash right after SyncAll (without Seal)
		h.opAppend()
		h.opSync()
		h.logf("Crash after SyncAll without Seal (mode=%v)", mode)
		h.crashAndReopen(mode, "crash-after-sync-no-seal")

	case 2: // Crash right after Seal
		h.opAppend()
		h.opSeal()
		h.logf("Crash after Seal (mode=%v)", mode)
		h.crashAndReopen(mode, "crash-after-seal")

	case 3: // Crash mid-BeginRelocate or after MarkEligibleForRecycle (pinned)
		sealedIDs := h.sortedSegIDs(true)
		if len(sealedIDs) > 0 {
			segID := sealedIDs[h.rng.Intn(len(sealedIDs))]
			if h.segs[segID].relocHandle == nil {
				if rh, err := h.st.BeginRelocate(segID); err == nil {
					h.segs[segID].relocHandle = rh
				}
			}
			_, _ = h.st.MarkEligibleForRecycle(segID)
		}
		h.logf("Crash mid-relocate/pinned-eligible (mode=%v)", mode)
		h.crashAndReopen(mode, "crash-mid-relocate-eligible")

	case 4: // Double crash: crash -> reopen -> immediate second crash!
		h.opAppend()
		h.logf("Immediate double-crash pair (mode1=%v)", mode)
		h.crashAndReopen(mode, "double-crash-1")
		mode2 := h.nextCrashMode()
		h.crashAndReopen(mode2, "double-crash-2")
	}
}

func (h *coldlogFuzzHarness) stepRandom() {
	h.stepIdx++
	prevJustReopened := h.justReopened
	h.justReopened = false

	// 25% chance right after reopen to do an immediate double crash!
	if prevJustReopened && h.rng.Intn(4) == 0 {
		h.justReopened = true
		h.opCrashScenario()
		return
	}

	r := h.rng.Intn(100)
	switch {
	case r < 24:
		h.opAppend()
	case r < 30:
		h.opFlush()
	case r < 40:
		h.opSync()
	case r < 50:
		h.opSeal()
	case r < 56:
		h.opMultiRecordReadRangeInto()
	case r < 68:
		h.opPinLifecycle()
	case r < 77:
		h.opRelocateLifecycle()
	case r < 85:
		h.opRecycle()
	case r < 91:
		h.opExportImportRoundTrip()
	case r < 94:
		h.opScrubAndVerify()
	case r < 97:
		h.opLiveIOFault()
	default:
		h.opCrashScenario()
	}

	h.assertColdlogInvariants("post-step")
}

// drainAndVerifyResourceReturn implements the end-of-seed post-drain
// resource-return gate (Rule #2 & Rule #7): release all pins, seal all active
// streams, mark all segments eligible, recycle all, and verify 0 segments,
// 0 segment files on disk, 0 bytes on disk, 0 open FDs, 0 leaked pool bytes,
// and clean Close().
func (h *coldlogFuzzHarness) drainAndVerifyResourceReturn() {
	h.t.Helper()
	h.fs.ClearFaults()

	if h.st.HaltedErr() != nil {
		h.killAndReopen("drain-reopen")
	}

	if h.pendingImport != nil {
		if err := h.pendingImport.writer.Abort(); err != nil {
			h.t.Fatalf("seed=%d drain Abort pendingImport: %v", h.seed, err)
		}
		h.pendingImport = nil
	}

	// Release all ReadPins, SnapshotPins, MovePins, and RelocateHandles.
	for _, seg := range h.segs {
		for _, pin := range seg.readPins {
			pin.Release()
		}
		seg.readPins = nil
		if seg.relocHandle != nil {
			if err := h.st.AbortRelocate(seg.relocHandle); err != nil {
				h.t.Fatalf("seed=%d drain AbortRelocate(%d): %v", h.seed, seg.segID, err)
			}
			seg.relocHandle = nil
		}
	}
	for _, sp := range h.snapPins {
		sp.pin.Release()
	}
	h.snapPins = nil
	for _, mp := range h.movePins {
		mp.pin.Release()
	}
	h.movePins = nil

	// Seal all non-empty active segments.
	if _, err := h.st.SealAll(); err != nil {
		h.t.Fatalf("seed=%d drain SealAll: %v", h.seed, err)
	}
	// If any 0-record active segment exists (e.g. from an ENOSPC rollback), reopen cleans it up.
	hasEmpty := false
	for _, info := range h.st.ListSegments() {
		if !info.Sealed && info.RecordCount == 0 {
			hasEmpty = true
			break
		}
	}
	if hasEmpty {
		if err := h.st.Close(); err != nil {
			h.t.Fatalf("seed=%d drain Close for empty cleanup: %v", h.seed, err)
		}
		h.openStore()
	}

	// Mark every remaining segment eligible and recycle.
	for _, info := range h.st.ListSegments() {
		if !info.Sealed {
			h.t.Fatalf("seed=%d drain segment %d still unsealed after SealAll", h.seed, info.SegmentID)
		}
		if _, err := h.st.MarkEligibleForRecycle(info.SegmentID); err != nil {
			h.t.Fatalf("seed=%d drain MarkEligibleForRecycle(%d): %v", h.seed, info.SegmentID, err)
		}
	}
	if _, err := h.st.RecycleEligible(); err != nil {
		h.t.Fatalf("seed=%d drain RecycleEligible: %v", h.seed, err)
	}
	h.segs = make(map[uint64]*fuzzOracleSegment)
	h.activeSegByKind = make(map[StreamKind]uint64)

	// Final invariant verification on empty drained store.
	h.assertColdlogInvariants("post-drain")

	if got := len(h.st.ListSegments()); got != 0 {
		h.t.Fatalf("seed=%d post-drain ListSegments = %d, want 0", h.seed, got)
	}
	rawFiles, err := h.disk.List()
	if err != nil {
		h.t.Fatalf("seed=%d post-drain disk.List: %v", h.seed, err)
	}
	for _, name := range rawFiles {
		if name == LockFileName {
			continue
		}
		h.t.Fatalf("seed=%d post-drain leftover file on disk: %q", h.seed, name)
	}
	if stats := h.disk.Stats(); stats.TotalDurableBytes != 0 {
		h.t.Fatalf("seed=%d post-drain TotalDurableBytes = %d, want 0", h.seed, stats.TotalDurableBytes)
	}
	if oc := h.st.fdCache.openCount(); oc != 0 {
		h.t.Fatalf("seed=%d post-drain fdCache.openCount = %d, want 0", h.seed, oc)
	}
	if inUse := h.readPool.InUseBytes(); inUse != 0 {
		h.t.Fatalf("seed=%d post-drain ReadBufferPool.InUseBytes = %d, want 0", h.seed, inUse)
	}
	if err := h.st.Close(); err != nil {
		h.t.Fatalf("seed=%d post-drain Close: %v", h.seed, err)
	}
	if stats := h.sharedFD.Stats(); stats.OpenCount != 0 || stats.DrainingCount != 0 || stats.StoreCount != 0 {
		h.t.Fatalf("seed=%d post-drain SharedFDCache.Stats() = %+v, want OpenCount=0 DrainingCount=0 StoreCount=0",
			h.seed, stats)
	}
	if stats := h.disk.Stats(); stats.OpenHandles != 0 {
		h.t.Fatalf("seed=%d post-close OpenHandles = %d, want 0", h.seed, stats.OpenHandles)
	}
}

// TestColdlogCrashAndFaultFuzzer runs an always-on deterministic seed battery
// exercising multi-stream appends, sync-without-seal, auto-sealing, pins,
// relocation, recycling, export/import, scrub, live non-crash ENOSPC/EIO I/O
// faults, and PowerLossDropAll/PowerLossReorderSubset crashes (including double
// crashes) with strict per-step raw-storage invariant verification and a
// post-drain resource-return gate.
func TestColdlogCrashAndFaultFuzzer(t *testing.T) {
	seeds := coldlogFuzzEnvInt("COLDLOG_FUZZ_SEEDS", 16)
	steps := coldlogFuzzEnvInt("COLDLOG_FUZZ_STEPS", 120)
	if lockrank.Enabled {
		steps = coldlogFuzzEnvInt("COLDLOG_FUZZ_STEPS", 60)
	}

	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
		{"tornpage", sim.PowerLossTornPage},
	}

	for s := 0; s < seeds; s++ {
		seed := int64(s + 1)
		m := modes[s%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_%s", seed, m.name), func(t *testing.T) {
			t.Parallel()
			h := newColdlogFuzzHarness(t, seed, m.mode)
			for i := 0; i < steps; i++ {
				h.stepRandom()
			}
			// Guarantee every seed exercises at least one crash/reopen and live fault.
			if h.totalCrashes == 0 {
				h.opCrashScenario()
			}
			if h.totalFaultsInjected == 0 {
				h.opLiveIOFault()
			}
			if h.fs.FiredCount() == 0 {
				// Ensure at least one injected I/O fault actually fired on this seed.
				h.fs.InjectPwrite(syscall.ENOSPC, 0, 1)
				_, _ = h.st.Append(fuzzStreamImmediate, h.nextWALSeq+1, 0, nil, bytes.Repeat([]byte("f"), h.flushThr+32))
				h.fs.ClearFaults()
				h.syncSealedFromStore()
			}
			h.drainAndVerifyResourceReturn()
		})
	}
}

// --- Test 2: Below-TLA+ Concurrent -race Pipeline Stress Test ---

type concRec struct {
	ref     PayloadRef
	kind    StreamKind
	walSeq  uint64
	flags   uint32
	meta    []byte
	payload []byte
}

type concRegistry struct {
	mu       sync.RWMutex
	bySeg    map[uint64][]*concRec
	segOrder []uint64
}

func newConcRegistry() *concRegistry {
	return &concRegistry{
		bySeg: make(map[uint64][]*concRec),
	}
}

func (r *concRegistry) add(rec *concRec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.bySeg[rec.ref.SegmentID]; !ok {
		r.segOrder = append(r.segOrder, rec.ref.SegmentID)
	}
	r.bySeg[rec.ref.SegmentID] = append(r.bySeg[rec.ref.SegmentID], rec)
}

func (r *concRegistry) snapshotSegs() []uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]uint64, len(r.segOrder))
	copy(out, r.segOrder)
	return out
}

func (r *concRegistry) recordsFor(segID uint64) []*concRec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	recs := r.bySeg[segID]
	out := make([]*concRec, len(recs))
	copy(out, recs)
	return out
}

// TestColdlogConcurrentPinEvictRelocRace stresses the below-TLA+ concurrency
// boundaries of coldlog: tiny MaxOpenFDs (2) forcing continuous FD-LRU eviction,
// tiny SegmentTargetBytes (16 KiB) forcing continuous auto-sealing, bounded
// ReadBufferPool contention, and real async IOPool workers racing Appenders,
// SyncAll/Seal, Pinned & Unpinned Readers (ReadRecord + ReadRangeLease),
// Snapshot/Move Pinners, Relocators (BeginRelocate/ForEachRecord/Commit/Abort),
// Recyclers (MarkEligibleForRecycle/RecycleEligible), and Scrubbers
// (VerifySegment/ScrubNextSegment).
func TestColdlogConcurrentPinEvictRelocRace(t *testing.T) {
	disk := newAlignedSimFS(77701)
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	readPool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   64 << 10,
		MaxTenantBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer readPool.Close()

	st, err := Open(Config{
		FS:                 disk,
		Clock:              clk,
		IOPoolWorkers:      4,
		IOPoolSyncMode:     false,
		ReadPool:           readPool,
		PartitionID:        42,
		Epoch:              9,
		SegmentTargetBytes: 16 << 10, // 4 pages -> frequent auto-seal!
		FlushThreshold:     PageSize,
		MaxOpenFDs:         2, // tiny -> continuous FD-LRU eviction!
		RecoveryWorkers:    2,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	reg := newConcRegistry()
	var walSeqGen atomic.Uint64
	var failMu sync.Mutex
	var firstErr error
	recordErr := func(format string, args ...any) {
		failMu.Lock()
		if firstErr == nil {
			firstErr = fmt.Errorf(format, args...)
		}
		failMu.Unlock()
	}

	// Seed a few initial sealed segments so readers/relocators/scrubbers start hot immediately.
	for i := 0; i < 16; i++ {
		kind := fuzzStreamKinds[i%len(fuzzStreamKinds)]
		ws := walSeqGen.Add(1)
		meta := []byte(fmt.Sprintf("init-%04d", ws))
		payload := bytes.Repeat([]byte{byte('A' + (i % 26))}, 1800)
		ref, aerr := st.Append(kind, ws, uint32(ws), meta, payload)
		if aerr != nil {
			t.Fatalf("seed Append: %v", aerr)
		}
		reg.add(&concRec{ref: ref, kind: kind, walSeq: ws, flags: uint32(ws), meta: meta, payload: payload})
	}
	if _, err := st.SealAll(); err != nil {
		t.Fatalf("seed SealAll: %v", err)
	}

	appendIters := 300
	workerIters := 400
	if lockrank.Enabled {
		appendIters = 120
		workerIters = 160
	}

	stopCh := make(chan struct{})
	var appenderWG sync.WaitGroup
	var workerWG sync.WaitGroup

	// 2 Appender goroutines hammering multiple streams + SyncAll + Seal.
	for a := 0; a < 2; a++ {
		appenderWG.Add(1)
		go func(id int) {
			defer appenderWG.Done()
			rng := rand.New(rand.NewSource(int64(9001 + id*37)))
			for i := 0; i < appendIters; i++ {
				kind := fuzzStreamKinds[rng.Intn(len(fuzzStreamKinds))]
				ws := walSeqGen.Add(1)
				fl := uint32(ws ^ 0xA5A5)
				meta := make([]byte, 32)
				binary.LittleEndian.PutUint64(meta[0:8], ws)
				binary.LittleEndian.PutUint16(meta[8:10], uint16(kind))

				var pLen int
				switch rng.Intn(5) {
				case 0:
					pLen = rng.Intn(32)
				case 1:
					pLen = 512 + rng.Intn(1024)
				case 2:
					pLen = 2048 + rng.Intn(1500)
				case 3:
					pLen = PageSize - 37
				case 4:
					pLen = PageSize + 37
				}
				payload := make([]byte, pLen)
				for j := range payload {
					payload[j] = byte((ws + uint64(j*13)) & 0xFF)
				}

				ref, aerr := st.Append(kind, ws, fl, meta, payload)
				if aerr != nil {
					recordErr("appender %d Append: %v", id, aerr)
					return
				}
				reg.add(&concRec{
					ref: ref, kind: kind, walSeq: ws, flags: fl, meta: meta, payload: payload,
				})

				if i%7 == 0 {
					if serr := st.SyncAll(); serr != nil {
						recordErr("appender %d SyncAll: %v", id, serr)
						return
					}
				} else if i%11 == 0 {
					if _, _, serr := st.Seal(kind); serr != nil {
						recordErr("appender %d Seal(%d): %v", id, kind, serr)
						return
					}
				}
			}
		}(a)
	}

	// 3 Reader goroutines: pinned ReadRecord + ReadRangeLease (must NEVER fail
	// while pinned!) and unpinned ReadRecord/ReadRangeLease (only ErrSegmentNotFound
	// allowed; never EBADF/ErrFileClosed/ErrCorruptRecord!).
	for r := 0; r < 3; r++ {
		workerWG.Add(1)
		go func(id int) {
			defer workerWG.Done()
			rng := rand.New(rand.NewSource(int64(11001 + id*53)))
			ctx := context.Background()
			for i := 0; i < workerIters; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				segs := reg.snapshotSegs()
				if len(segs) == 0 {
					continue
				}
				segID := segs[rng.Intn(len(segs))]
				recs := reg.recordsFor(segID)
				if len(recs) == 0 {
					continue
				}

				if rng.Intn(3) != 0 {
					// Pinned read path: once AcquireReadPin succeeds, EVERY read
					// on this segment MUST succeed with exact CRC/payload bytes!
					pin, perr := st.AcquireReadPin(segID)
					if errors.Is(perr, ErrSegmentNotFound) {
						continue
					}
					if perr != nil {
						recordErr("reader %d AcquireReadPin(%d): %v", id, segID, perr)
						return
					}
					func() {
						defer pin.Release()
						rec := recs[rng.Intn(len(recs))]
						got, gerr := st.ReadRecord(ctx, uint64(id+1), rec.ref)
						if gerr != nil {
							recordErr("reader %d PINNED ReadRecord(seg=%d off=%d): %v", id, segID, rec.ref.Offset, gerr)
							return
						}
						if got.WALSeq != rec.walSeq || got.Flags != rec.flags ||
							!bytes.Equal(got.Meta, rec.meta) || !bytes.Equal(got.Payload, rec.payload) {
							recordErr("reader %d PINNED ReadRecord byte mismatch seg=%d off=%d", id, segID, rec.ref.Offset)
							return
						}
						rl, lerr := st.ReadRangeLease(ctx, uint64(id+1), segID, uint64(rec.ref.Offset), uint64(rec.ref.Length))
						if lerr != nil {
							recordErr("reader %d PINNED ReadRangeLease(seg=%d off=%d): %v", id, segID, rec.ref.Offset, lerr)
							return
						}
						defer rl.Release()
						mv, pv, ws, fl, crc, verr := VerifyRecordView(rl.Bytes(), segID, rec.ref.Offset)
						if verr != nil {
							recordErr("reader %d PINNED VerifyRecordView(seg=%d off=%d): %v", id, segID, rec.ref.Offset, verr)
							return
						}
						if ws != rec.walSeq || fl != rec.flags || crc != rec.ref.CRC32C ||
							!bytes.Equal(mv, rec.meta) || !bytes.Equal(pv, rec.payload) {
							recordErr("reader %d PINNED ReadRangeLease byte mismatch seg=%d off=%d", id, segID, rec.ref.Offset)
							return
						}
					}()
				} else {
					// Unpinned read path: ErrSegmentNotFound is legal if recycled
					// before acquiring internal readPin; EBADF/ErrFileClosed/corrupt is NOT!
					rec := recs[rng.Intn(len(recs))]
					got, gerr := st.ReadRecord(ctx, uint64(id+1), rec.ref)
					if gerr != nil {
						if !errors.Is(gerr, ErrSegmentNotFound) {
							recordErr("reader %d UNPINNED ReadRecord(seg=%d off=%d) unexpected err: %v",
								id, segID, rec.ref.Offset, gerr)
							return
						}
						continue
					}
					if got.WALSeq != rec.walSeq || !bytes.Equal(got.Meta, rec.meta) || !bytes.Equal(got.Payload, rec.payload) {
						recordErr("reader %d UNPINNED ReadRecord mismatch seg=%d off=%d", id, segID, rec.ref.Offset)
						return
					}
				}
			}
		}(r)
	}

	// 1 Snapshot & Move Pinner goroutine.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		rng := rand.New(rand.NewSource(13001))
		ctx := context.Background()
		for i := 0; i < workerIters/2; i++ {
			select {
			case <-stopCh:
				return
			default:
			}
			if rng.Intn(2) == 0 {
				sp, perr := st.BeginPinSnapshot()
				if perr != nil {
					recordErr("snapPinner BeginPinSnapshot: %v", perr)
					return
				}
				ids := sp.SegmentIDs()
				if len(ids) > 0 {
					segID := ids[rng.Intn(len(ids))]
					if recs := reg.recordsFor(segID); len(recs) > 0 {
						rec := recs[rng.Intn(len(recs))]
						got, gerr := st.ReadRecord(ctx, 9, rec.ref)
						if gerr != nil {
							sp.Release()
							recordErr("snapPinner ReadRecord(seg=%d): %v", segID, gerr)
							return
						}
						if !bytes.Equal(got.Payload, rec.payload) {
							sp.Release()
							recordErr("snapPinner payload mismatch seg=%d", segID)
							return
						}
					}
				}
				sp.Release()
			} else {
				mp, perr := st.PinAllDurableForMove()
				if perr != nil {
					recordErr("movePinner PinAllDurableForMove: %v", perr)
					return
				}
				man := mp.Manifest()
				if len(man) > 0 {
					m := man[rng.Intn(len(man))]
					if _, _, rerr := st.ReadSegmentChunk(m.SegmentID, 0, PageSize); rerr != nil {
						mp.Release()
						recordErr("movePinner ReadSegmentChunk(seg=%d): %v", m.SegmentID, rerr)
						return
					}
				}
				mp.Release()
			}
		}
	}()

	// 2 Relocator goroutines: BeginRelocate -> ForEachRecord -> Abort / CommitRelocate.
	for rl := 0; rl < 2; rl++ {
		workerWG.Add(1)
		go func(id int) {
			defer workerWG.Done()
			rng := rand.New(rand.NewSource(int64(15001 + id*71)))
			for i := 0; i < workerIters/2; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				segs := st.ListSegments()
				var sealed []SegmentInfo
				for _, info := range segs {
					if info.Sealed {
						sealed = append(sealed, info)
					}
				}
				if len(sealed) == 0 {
					continue
				}
				pick := sealed[rng.Intn(len(sealed))]
				h, berr := st.BeginRelocate(pick.SegmentID)
				if berr != nil {
					if errors.Is(berr, ErrSegmentNotFound) || errors.Is(berr, ErrSegmentNotSealed) || errors.Is(berr, ErrSegmentRelocating) {
						continue
					}
					recordErr("relocator %d BeginRelocate(%d): %v", id, pick.SegmentID, berr)
					return
				}
				expected := reg.recordsFor(pick.SegmentID)
				expectedByOff := make(map[uint32]*concRec, len(expected))
				for _, er := range expected {
					expectedByOff[er.ref.Offset] = er
				}
				var count uint64
				doCopy := id == 0 && rng.Intn(4) == 0
				ferr := h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
					count++
					if want, ok := expectedByOff[ref.Offset]; ok {
						if want.walSeq != walSeq || !bytes.Equal(want.meta, meta) || !bytes.Equal(want.payload, payload) {
							return fmt.Errorf("ForEachRecord mismatch seg=%d off=%d", pick.SegmentID, ref.Offset)
						}
						if doCopy && count == 1 {
							// Real production relocation pattern: re-entrant Append inside ForEachRecord!
							dstKind := fuzzStreamKinds[int(want.kind)%len(fuzzStreamKinds)]
							newSeq := walSeqGen.Add(1)
							newRef, aerr := st.Append(dstKind, newSeq, want.flags, meta, payload)
							if aerr != nil {
								return fmt.Errorf("re-entrant Append in ForEachRecord: %w", aerr)
							}
							reg.add(&concRec{
								ref:     newRef,
								kind:    dstKind,
								walSeq:  newSeq,
								flags:   want.flags,
								meta:    append([]byte(nil), meta...),
								payload: append([]byte(nil), payload...),
							})
						}
					}
					return nil
				})
				if ferr != nil {
					_ = st.AbortRelocate(h)
					recordErr("relocator %d ForEachRecord(%d): %v", id, pick.SegmentID, ferr)
					return
				}
				if count != h.Info().RecordCount {
					_ = st.AbortRelocate(h)
					recordErr("relocator %d ForEachRecord(%d) count=%d want=%d", id, pick.SegmentID, count, h.Info().RecordCount)
					return
				}
				if rng.Intn(2) == 0 {
					if cerr := st.CommitRelocate(h); cerr != nil {
						recordErr("relocator %d CommitRelocate(%d): %v", id, pick.SegmentID, cerr)
						return
					}
				} else {
					if aerr := st.AbortRelocate(h); aerr != nil {
						recordErr("relocator %d AbortRelocate(%d): %v", id, pick.SegmentID, aerr)
						return
					}
				}
			}
		}(rl)
	}

	// 1 Recycler goroutine: MarkEligibleForRecycle + RecycleEligible on older sealed segments.
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		rng := rand.New(rand.NewSource(17001))
		for i := 0; i < workerIters; i++ {
			select {
			case <-stopCh:
				return
			default:
			}
			segs := st.ListSegments()
			var sealed []SegmentInfo
			for _, info := range segs {
				if info.Sealed {
					sealed = append(sealed, info)
				}
			}
			// Keep at least 2 sealed segments alive when possible so readers have targets,
			// while aggressively marking and recycling all older ones.
			if len(sealed) > 2 {
				pick := sealed[rng.Intn(len(sealed)-2)]
				if _, merr := st.MarkEligibleForRecycle(pick.SegmentID); merr != nil {
					if !errors.Is(merr, ErrSegmentNotFound) && !errors.Is(merr, ErrSegmentNotSealed) {
						recordErr("recycler MarkEligibleForRecycle(%d): %v", pick.SegmentID, merr)
						return
					}
				}
			}
			if _, rerr := st.RecycleEligible(); rerr != nil {
				recordErr("recycler RecycleEligible: %v", rerr)
				return
			}
		}
	}()

	// 2 Scrubber goroutines: VerifySegment + ScrubNextSegment.
	for sc := 0; sc < 2; sc++ {
		workerWG.Add(1)
		go func(id int) {
			defer workerWG.Done()
			rng := rand.New(rand.NewSource(int64(19001 + id*89)))
			ctx := context.Background()
			for i := 0; i < workerIters/2; i++ {
				select {
				case <-stopCh:
					return
				default:
				}
				if rng.Intn(2) == 0 {
					segs := st.ListSegments()
					var sealed []SegmentInfo
					for _, info := range segs {
						if info.Sealed {
							sealed = append(sealed, info)
						}
					}
					if len(sealed) > 0 {
						pick := sealed[rng.Intn(len(sealed))]
						if verr := st.VerifySegment(pick.SegmentID); verr != nil {
							if !errors.Is(verr, ErrSegmentNotFound) && !errors.Is(verr, ErrSegmentNotSealed) {
								recordErr("scrubber %d VerifySegment(%d): %v", id, pick.SegmentID, verr)
								return
							}
						}
					}
				} else {
					res, serr := st.ScrubNextSegment(ctx, int64(2*PageSize))
					if serr != nil {
						recordErr("scrubber %d ScrubNextSegment: %v", id, serr)
						return
					}
					if res.Corrupt {
						recordErr("scrubber %d ScrubNextSegment reported corrupt seg %d", id, res.SegmentID)
						return
					}
				}
			}
		}(sc)
	}

	appenderWG.Wait()
	close(stopCh)
	workerWG.Wait()

	if firstErr != nil {
		_ = st.Close()
		t.Fatalf("concurrent race test failed: %v", firstErr)
	}
	if herr := st.HaltedErr(); herr != nil {
		_ = st.Close()
		t.Fatalf("store unexpectedly halted: %v", herr)
	}

	// Post-drain resource-return gate: seal all, recycle all, assert 0 segments,
	// 0 files, 0 bytes, 0 open FDs, 0 leaked pool bytes, clean Close.
	if _, err := st.SealAll(); err != nil {
		t.Fatalf("post-race SealAll: %v", err)
	}
	for _, info := range st.ListSegments() {
		if _, err := st.MarkEligibleForRecycle(info.SegmentID); err != nil {
			t.Fatalf("post-race MarkEligibleForRecycle(%d): %v", info.SegmentID, err)
		}
	}
	if _, err := st.RecycleEligible(); err != nil {
		t.Fatalf("post-race RecycleEligible: %v", err)
	}
	if got := len(st.ListSegments()); got != 0 {
		t.Fatalf("post-drain ListSegments = %d, want 0", got)
	}
	rawFiles, err := disk.List()
	if err != nil {
		t.Fatalf("post-drain disk.List: %v", err)
	}
	for _, name := range rawFiles {
		if name == LockFileName {
			continue
		}
		t.Fatalf("post-drain leftover file: %q", name)
	}
	if stats := disk.Stats(); stats.TotalDurableBytes != 0 {
		t.Fatalf("post-drain TotalDurableBytes = %d, want 0", stats.TotalDurableBytes)
	}
	if oc := st.fdCache.openCount(); oc != 0 {
		t.Fatalf("post-drain fdCache.openCount = %d, want 0", oc)
	}
	if inUse := readPool.InUseBytes(); inUse != 0 {
		t.Fatalf("post-drain ReadBufferPool.InUseBytes = %d, want 0", inUse)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("post-drain Close: %v", err)
	}
	if stats := disk.Stats(); stats.OpenHandles != 0 {
		t.Fatalf("post-close OpenHandles = %d, want 0", stats.OpenHandles)
	}
}
