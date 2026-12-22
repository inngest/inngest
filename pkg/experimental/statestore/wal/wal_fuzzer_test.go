package wal_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	defaultWALFuzzSeeds = 16
	defaultWALFuzzSteps = 100
)

var (
	errFuzzCrash  = errors.New("wal_fuzzer: injected power-loss crash")
	fuzzCRC32CTab = crc32.MakeTable(crc32.Castagnoli)
	quietLogger   = slog.New(slog.DiscardHandler)
)

func walFuzzEnvInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func walFuzzTraceEnabled() bool {
	v := strings.TrimSpace(os.Getenv("WAL_FUZZ_TRACE"))
	return v == "1" || strings.EqualFold(v, "true")
}

func walPowerLossModeName(m sim.PowerLossMode) string {
	switch m {
	case sim.PowerLossDropAll:
		return "DropAll"
	case sim.PowerLossReorderSubset:
		return "ReorderSubset"
	case sim.PowerLossTornPage:
		return "TornPage"
	default:
		return fmt.Sprintf("Mode(%d)", int(m))
	}
}

// fuzzFS wraps *sim.SimFS to inject deterministic power-loss crashes at exact
// syscall boundaries (Open, Pwrite, Truncate, Fdatasync, Close, Remove, Rename,
// SyncDir). When a trigger fires, SimFS.Crash(mode) executes atomically and
// all subsequent calls return errFuzzCrash until disarmed.
type fuzzFS struct {
	*sim.SimFS

	mu      sync.Mutex
	armed   bool
	crashed bool
	mode    sim.PowerLossMode
	calls   int
	pred    func(op, name string, callIdx int, sawCkptRename bool) bool
	sawCkpt bool
}

func newFuzzFS(seed uint64) *fuzzFS {
	return &fuzzFS{
		SimFS: sim.NewSimFS(sim.NewRand(seed)),
	}
}

func (f *fuzzFS) armCrash(mode sim.PowerLossMode, pred func(op, name string, callIdx int, sawCkptRename bool) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = true
	f.crashed = false
	f.mode = mode
	f.calls = 0
	f.sawCkpt = false
	f.pred = pred
}

func (f *fuzzFS) disarm() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	didCrash := f.crashed
	f.armed = false
	f.crashed = false
	f.calls = 0
	f.sawCkpt = false
	f.pred = nil
	return didCrash
}

func (f *fuzzFS) didCrash() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.crashed
}

func (f *fuzzFS) maybeCrash(op, name string) error {
	f.mu.Lock()
	if !f.armed {
		f.mu.Unlock()
		return nil
	}
	if f.crashed {
		f.mu.Unlock()
		return errFuzzCrash
	}
	f.calls++
	callIdx := f.calls
	sawCkpt := f.sawCkpt
	pred := f.pred
	mode := f.mode
	if pred != nil && pred(op, name, callIdx, sawCkpt) {
		f.crashed = true
		f.mu.Unlock()
		f.SimFS.Crash(mode)
		return errFuzzCrash
	}
	f.mu.Unlock()
	return nil
}

func (f *fuzzFS) Open(name string) (sys.File, error) {
	if err := f.maybeCrash("open", name); err != nil {
		return nil, err
	}
	inner, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &fuzzFile{File: inner, fs: f, name: name}, nil
}

func (f *fuzzFS) Remove(name string) error {
	if err := f.maybeCrash("remove", name); err != nil {
		return err
	}
	return f.SimFS.Remove(name)
}

func (f *fuzzFS) Rename(oldName, newName string) error {
	if err := f.maybeCrash("rename", newName); err != nil {
		return err
	}
	err := f.SimFS.Rename(oldName, newName)
	if err == nil && newName == "wal.ckpt" {
		f.mu.Lock()
		f.sawCkpt = true
		f.mu.Unlock()
	}
	return err
}

func (f *fuzzFS) SyncDir() error {
	if err := f.maybeCrash("syncdir", ""); err != nil {
		return err
	}
	return f.SimFS.SyncDir()
}

func (f *fuzzFS) Lock(name string) (io.Closer, error) {
	return f.SimFS.Lock(name)
}

type fuzzFile struct {
	sys.File
	fs   *fuzzFS
	name string
}

func (ff *fuzzFile) Pwrite(p []byte, off int64) (int, error) {
	if err := ff.fs.maybeCrash("pwrite", ff.name); err != nil {
		return 0, err
	}
	return ff.File.Pwrite(p, off)
}

func (ff *fuzzFile) Truncate(size int64) error {
	if err := ff.fs.maybeCrash("truncate", ff.name); err != nil {
		return err
	}
	return ff.File.Truncate(size)
}

func (ff *fuzzFile) Fdatasync() error {
	if err := ff.fs.maybeCrash("fdatasync", ff.name); err != nil {
		return err
	}
	return ff.File.Fdatasync()
}

func (ff *fuzzFile) Close() error {
	if err := ff.fs.maybeCrash("close", ff.name); err != nil {
		_ = ff.File.Close()
		return err
	}
	return ff.File.Close()
}

// =============================================================================
// Ground-Truth Oracle & Strict Per-Step Invariant Checker
// =============================================================================

type fuzzPin struct {
	id      int
	shardID uint32
	fromLSN uint64
	unpin   func()
}

type shardOracle struct {
	shardID uint32

	// confirmed holds all durable non-reset/non-truncate records since the
	// shard's last RecShardReset (and not discarded by RecShardTruncate).
	confirmed []wal.Record
	// tentative holds records staged via AppendStaged(forceSync=false) under
	// WALDelay > 0 that have not yet been confirmed Fdatasync'd.
	tentative []wal.Record

	baseLSN    uint64
	baseTerm   uint64
	baseHash   uint64
	durableLSN uint64
	lastTerm   uint64
	prefixHash uint64

	// staged mirrors WAL's in-memory staged state (confirmed + tentative).
	stagedLSN  uint64
	stagedTerm uint64
	stagedHash uint64

	// durableCkpt / durableCommit are the guaranteed monotonic floors persisted
	// on disk (reset/clamped only on explicit RecShardReset / RecShardTruncate).
	durableCkpt   uint64
	durableCommit uint64

	// reclaimCutoff is the highest safeLSN ever permitted to be reclaimed since
	// the shard's last reset. All confirmed records with LSN >= reclaimCutoff
	// MUST remain readable on disk!
	reclaimCutoff uint64

	// forgotten tracks whether the shard is currently forgotten in WAL/coord.
	forgotten bool

	// pins tracks active NodeWALCoordinator.PinShard pins on this shard.
	pins []fuzzPin
}

func (s *shardOracle) minActivePinLSN() (uint64, bool) {
	if len(s.pins) == 0 {
		return 0, false
	}
	minL := s.pins[0].fromLSN
	for _, p := range s.pins[1:] {
		if p.fromLSN < minL {
			minL = p.fromLSN
		}
	}
	return minL, true
}

func (s *shardOracle) promoteTentativeToConfirmed() {
	if len(s.tentative) == 0 {
		return
	}
	s.confirmed = append(s.confirmed, s.tentative...)
	last := s.tentative[len(s.tentative)-1]
	s.durableLSN = last.LSN
	s.lastTerm = last.Term
	s.prefixHash = last.PrefixHash
	s.tentative = nil
}

func (s *shardOracle) applyReset(term, newLSN, prefixHash uint64) {
	s.confirmed = nil
	s.tentative = nil
	s.baseLSN = newLSN
	s.baseTerm = term
	s.baseHash = prefixHash
	s.durableLSN = newLSN
	s.lastTerm = term
	s.prefixHash = prefixHash
	s.stagedLSN = newLSN
	s.stagedTerm = term
	s.stagedHash = prefixHash
	s.reclaimCutoff = 0
	targetCkpt := uint64(0)
	if newLSN > 0 {
		targetCkpt = newLSN + 1
	}
	if s.durableCkpt > targetCkpt {
		s.durableCkpt = targetCkpt
	}
	if s.durableCommit > newLSN {
		s.durableCommit = newLSN
	}
	s.forgotten = false
}

func (s *shardOracle) applyTruncate(targetTerm, targetLSN, targetHash uint64) {
	s.promoteTentativeToConfirmed()
	kept := s.confirmed[:0]
	for _, r := range s.confirmed {
		if r.LSN <= targetLSN {
			kept = append(kept, r)
		}
	}
	s.confirmed = kept
	s.durableLSN = targetLSN
	s.lastTerm = targetTerm
	s.prefixHash = targetHash
	s.stagedLSN = targetLSN
	s.stagedTerm = targetTerm
	s.stagedHash = targetHash
	targetCkpt := uint64(0)
	if targetLSN > 0 {
		targetCkpt = targetLSN + 1
	}
	if s.durableCkpt > targetCkpt {
		s.durableCkpt = targetCkpt
	}
	if s.durableCommit > targetLSN {
		s.durableCommit = targetLSN
	}
	s.forgotten = false
}

type walOracle struct {
	perShardLSN bool
	shards      map[uint32]*shardOracle
	shardIDs    []uint32
	nextPinID   int
}

func newWALOracle(perShardLSN bool, shardIDs []uint32) *walOracle {
	o := &walOracle{
		perShardLSN: perShardLSN,
		shards:      make(map[uint32]*shardOracle, len(shardIDs)),
		shardIDs:    slices.Clone(shardIDs),
	}
	for _, sid := range shardIDs {
		o.shards[sid] = &shardOracle{shardID: sid}
	}
	return o
}

func (o *walOracle) promoteAllTentative() {
	for _, sid := range o.shardIDs {
		o.shards[sid].promoteTentativeToConfirmed()
	}
}

func (o *walOracle) hasAnyTentative() bool {
	for _, sid := range o.shardIDs {
		if len(o.shards[sid].tentative) > 0 {
			return true
		}
	}
	return false
}

func parseFuzzSegID(name string) (uint64, bool) {
	if !strings.HasPrefix(name, "wal-") || !strings.HasSuffix(name, ".seg") {
		return 0, false
	}
	num := name[len("wal-") : len(name)-len(".seg")]
	if len(num) == 0 {
		return 0, false
	}
	id, err := strconv.ParseUint(num, 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}
	return id, true
}

func verifyRawSegmentHeaderCRC(t *testing.T, fs *sim.SimFS, name string, wantSegID uint64) {
	t.Helper()
	f, err := fs.Open(name)
	if err != nil {
		t.Fatalf("raw open %s: %v", name, err)
	}
	defer func() { _ = f.Close() }()

	sz, err := f.Size()
	if err != nil {
		t.Fatalf("raw stat %s: %v", name, err)
	}
	if sz < wal.SegmentHeaderSize {
		t.Fatalf("raw %s size=%d < SegmentHeaderSize(%d)", name, sz, wal.SegmentHeaderSize)
	}
	var fixed [wal.SegmentHeaderSize]byte
	if _, err := f.Pread(fixed[:], 0); err != nil {
		t.Fatalf("raw pread header %s: %v", name, err)
	}
	if string(fixed[0:4]) != "IWAL" {
		t.Fatalf("raw %s bad magic %q", name, string(fixed[0:4]))
	}
	gotID := binary.LittleEndian.Uint64(fixed[8:16])
	if gotID != wantSegID {
		t.Fatalf("raw %s segID=%d, want %d", name, gotID, wantSegID)
	}
	stateLen := int64(binary.LittleEndian.Uint32(fixed[36:40]))
	if wal.SegmentHeaderSize+stateLen > sz {
		t.Fatalf("raw %s stateLen=%d exceeds file size %d", name, stateLen, sz)
	}
	buf := make([]byte, wal.SegmentHeaderSize+stateLen)
	if _, err := f.Pread(buf, 0); err != nil {
		t.Fatalf("raw pread full header %s: %v", name, err)
	}
	wantCRC := binary.LittleEndian.Uint32(buf[32:36])
	gotCRC := crc32.Update(0, fuzzCRC32CTab, buf[0:32])
	gotCRC = crc32.Update(gotCRC, fuzzCRC32CTab, buf[36:])
	if gotCRC != wantCRC {
		t.Fatalf("raw %s header CRC32C mismatch: got=0x%x want=0x%x", name, gotCRC, wantCRC)
	}
}

// assertWALInvariants performs strict per-step raw-storage and logical-oracle
// invariant checks on a live or freshly-recovered WAL + Coordinator.
func assertWALInvariants(
	t *testing.T,
	w *wal.WAL,
	coord *wal.NodeWALCoordinator,
	fs *sim.SimFS,
	oracle *walOracle,
	label string,
	checkCursorShard uint32,
) {
	t.Helper()

	if w.Halted() {
		t.Fatalf("[%s] WAL unexpectedly halted: %v", label, w.HaltErr())
	}

	// 1. Disk segment contiguity [minSeg..activeSeg] and raw header CRC32C.
	names, err := fs.List()
	if err != nil {
		t.Fatalf("[%s] fs.List: %v", label, err)
	}
	type segEntry struct {
		id   uint64
		name string
	}
	var segs []segEntry
	for _, name := range names {
		if id, ok := parseFuzzSegID(name); ok {
			segs = append(segs, segEntry{id: id, name: name})
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].id < segs[j].id })
	for i := 1; i < len(segs); i++ {
		if segs[i].id != segs[i-1].id+1 {
			t.Fatalf("[%s] non-contiguous surviving segments on disk: %v (gap between %d and %d)",
				label, segs, segs[i-1].id, segs[i].id)
		}
	}
	for _, se := range segs {
		verifyRawSegmentHeaderCRC(t, fs, se.name, se.id)
	}
	st := w.Stats()
	if st.Segments != len(segs) {
		t.Fatalf("[%s] Stats().Segments=%d != disk segment count %d (%v)", label, st.Segments, len(segs), segs)
	}

	// 2. Full-WAL Replay(0) to validate every batch CRC32C & LZ4/raw frame on disk.
	var fullReplayCount int
	if err := w.Replay(0, func(r wal.Record) error {
		fullReplayCount++
		return nil
	}); err != nil {
		t.Fatalf("[%s] full WAL Replay(0) failed (CRC32C/LZ4/framing): %v", label, err)
	}

	// 3. Per-shard exact prefix recovery, monotonic watermarks, and pin retention.
	globalDurable := w.DurableLSN()
	for _, sid := range oracle.shardIDs {
		so := oracle.shards[sid]
		shardDurable := w.ShardDurableLSN(sid)
		persistedCommit := w.PersistedCommittedLSN(sid)
		recordedCommit := w.CommittedLSN(sid)
		ckpt := w.Checkpoint(sid)

		// Watermark bounds: 0 <= PersistedCommittedLSN(s) <= DurableLSN(s).
		if persistedCommit > recordedCommit {
			t.Fatalf("[%s] shard %d: PersistedCommittedLSN(%d) > CommittedLSN(%d)", label, sid, persistedCommit, recordedCommit)
		}
		if oracle.perShardLSN {
			if persistedCommit > shardDurable {
				t.Fatalf("[%s] shard %d: PersistedCommittedLSN(%d) > ShardDurableLSN(%d)", label, sid, persistedCommit, shardDurable)
			}
		} else {
			if persistedCommit > globalDurable {
				t.Fatalf("[%s] shard %d: PersistedCommittedLSN(%d) > DurableLSN(%d)", label, sid, persistedCommit, globalDurable)
			}
			if shardDurable > 0 && persistedCommit > shardDurable {
				t.Fatalf("[%s] shard %d: PersistedCommittedLSN(%d) > ShardDurableLSN(%d)", label, sid, persistedCommit, shardDurable)
			}
		}

		// Monotonicity: persisted commit and checkpoint never regress below confirmed floor.
		if persistedCommit < so.durableCommit {
			t.Fatalf("[%s] shard %d: PersistedCommittedLSN regressed: got %d < floor %d", label, sid, persistedCommit, so.durableCommit)
		}
		if ckpt < so.durableCkpt {
			t.Fatalf("[%s] shard %d: Checkpoint regressed: got %d < floor %d", label, sid, ckpt, so.durableCkpt)
		}
		if !oracle.hasAnyTentative() && shardDurable != so.durableLSN {
			t.Fatalf("[%s] shard %d: ShardDurableLSN=%d != oracle durableLSN=%d", label, sid, shardDurable, so.durableLSN)
		}

		// ReplayShard byte-for-byte parity against durable oracle.
		var got []wal.Record
		if err := w.ReplayShard(sid, 0, func(r wal.Record) error {
			cp := r
			cp.Payload = bytes.Clone(r.Payload)
			got = append(got, cp)
			return nil
		}); err != nil {
			t.Fatalf("[%s] ReplayShard(%d, 0): %v", label, sid, err)
		}

		// When there are tentative records (WALDelay > 0 without flush), durable
		// replay may include a contiguous prefix of tentative records that auto-flushed.
		fullOracle := so.confirmed
		if len(so.tentative) > 0 {
			fullOracle = make([]wal.Record, 0, len(so.confirmed)+len(so.tentative))
			fullOracle = append(fullOracle, so.confirmed...)
			fullOracle = append(fullOracle, so.tentative...)
		}

		// Verify got is a contiguous slice of fullOracle (matching byte-for-byte),
		// contains ALL confirmed records >= reclaimCutoff, and contains ALL records
		// protected by active PinShard pins.
		if len(got) > 0 {
			// Locate first replayed LSN in fullOracle.
			startIdx := -1
			for i := range fullOracle {
				if fullOracle[i].LSN == got[0].LSN {
					startIdx = i
					break
				}
			}
			if startIdx < 0 {
				t.Fatalf("[%s] shard %d: replayed unexpected LSN %d not in oracle (len=%d)", label, sid, got[0].LSN, len(fullOracle))
			}
			if startIdx+len(got) > len(fullOracle) {
				t.Fatalf("[%s] shard %d: replayed %d records starting at oracle idx %d, exceeds oracle len %d",
					label, sid, len(got), startIdx, len(fullOracle))
			}
			for i, rec := range got {
				want := fullOracle[startIdx+i]
				if rec.ShardID != want.ShardID ||
					rec.Type != want.Type ||
					rec.Term != want.Term ||
					rec.LSN != want.LSN ||
					rec.PrefixHash != want.PrefixHash ||
					!bytes.Equal(rec.Payload, want.Payload) {
					t.Fatalf("[%s] shard %d replay[%d] mismatch:\n got:  Type=%v Shard=%d Term=%d LSN=%d Hash=0x%x Len=%d\n want: Type=%v Shard=%d Term=%d LSN=%d Hash=0x%x Len=%d",
						label, sid, i,
						rec.Type, rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash, len(rec.Payload),
						want.Type, want.ShardID, want.Term, want.LSN, want.PrefixHash, len(want.Payload))
				}
			}
			// Last replayed record must cover the end of confirmed (when confirmed has records >= reclaimCutoff).
			if len(so.confirmed) > 0 {
				lastConfirmed := so.confirmed[len(so.confirmed)-1]
				if lastConfirmed.LSN >= so.reclaimCutoff && got[len(got)-1].LSN < lastConfirmed.LSN {
					t.Fatalf("[%s] shard %d: missing tail confirmed record LSN %d (replayed up to %d)",
						label, sid, lastConfirmed.LSN, got[len(got)-1].LSN)
				}
			}
		}

		// Check retention floor: every confirmed record with LSN >= effectiveFloor
		// MUST be present in got.
		effectiveFloor := so.reclaimCutoff
		if pinLSN, hasPin := so.minActivePinLSN(); hasPin && pinLSN < effectiveFloor {
			// Active pin should have prevented reclaimCutoff from passing pinLSN;
			// check explicitly below.
			effectiveFloor = pinLSN
		}
		var wantRetained []wal.Record
		for _, r := range so.confirmed {
			if r.LSN >= effectiveFloor {
				wantRetained = append(wantRetained, r)
			}
		}
		if len(wantRetained) > 0 {
			if len(got) == 0 || got[0].LSN > wantRetained[0].LSN || got[len(got)-1].LSN < wantRetained[len(wantRetained)-1].LSN {
				var gotRange string
				if len(got) == 0 {
					gotRange = "empty"
				} else {
					gotRange = fmt.Sprintf("[%d..%d]", got[0].LSN, got[len(got)-1].LSN)
				}
				t.Fatalf("[%s] shard %d: retained range %s does not cover required floor %d (want [%d..%d], activePins=%d, forgotten=%v)",
					label, sid, gotRange, effectiveFloor, wantRetained[0].LSN, wantRetained[len(wantRetained)-1].LSN, len(so.pins), so.forgotten)
			}
		}

		// 4. Verify ShardReplayCursor with NextWithin pauses matches ReplayShard.
		if sid == checkCursorShard {
			cursor, err := w.NewShardReplayCursor(sid, 0, 0, wal.ReplayLimits{})
			if err != nil {
				t.Fatalf("[%s] NewShardReplayCursor(%d): %v", label, sid, err)
			}
			var curGot []wal.Record
			pausedOnce := false
			for {
				rec, err := cursor.NextWithin(context.Background(), func() bool {
					if !pausedOnce && len(curGot) > 0 {
						pausedOnce = true
						return true
					}
					return false
				})
				if errors.Is(err, wal.ErrReplayPaused) {
					continue
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					cursor.Close()
					t.Fatalf("[%s] ShardReplayCursor(%d).NextWithin: %v", label, sid, err)
				}
				rec.Payload = bytes.Clone(rec.Payload)
				curGot = append(curGot, rec)
			}
			cursor.Close()
			if len(curGot) != len(got) {
				t.Fatalf("[%s] ShardReplayCursor(%d) got %d records != ReplayShard %d", label, sid, len(curGot), len(got))
			}
			for i := range got {
				if curGot[i].LSN != got[i].LSN ||
					curGot[i].Term != got[i].Term ||
					curGot[i].Type != got[i].Type ||
					curGot[i].PrefixHash != got[i].PrefixHash ||
					!bytes.Equal(curGot[i].Payload, got[i].Payload) {
					t.Fatalf("[%s] ShardReplayCursor(%d)[%d] mismatch vs ReplayShard", label, sid, i)
				}
			}
		}
	}
	_ = coord
	_ = fullReplayCount
}

// reconcileOracleAfterCrash verifies that the recovered WAL after a crash is a
// valid durable prefix of (confirmed + tentative) and advances the oracle to
// match the recovered ground truth.
func reconcileOracleAfterCrash(
	t *testing.T,
	w *wal.WAL,
	coord *wal.NodeWALCoordinator,
	fs *sim.SimFS,
	oracle *walOracle,
	label string,
	inFlightReset *struct {
		shardID    uint32
		term       uint64
		newLSN     uint64
		prefixHash uint64
		wasTrunc   bool
	},
	reclaimPossible bool,
	reclaimFloors map[uint32]uint64,
) {
	t.Helper()

	if reclaimPossible {
		for sid, fl := range reclaimFloors {
			so := oracle.shards[sid]
			if fl > so.reclaimCutoff {
				so.reclaimCutoff = fl
			}
		}
	}

	// If an in-flight RecShardReset / RecShardTruncate crashed mid-way, determine
	// whether the record became durable on disk before crash.
	if inFlightReset != nil {
		sid := inFlightReset.shardID
		so := oracle.shards[sid]
		recSt, _ := w.ShardState(sid)
		// Check if the reset/truncate landed by inspecting ShardResetAnchor (for
		// reset) or recovered DurableLSN/Term/Hash (for truncate).
		landed := false
		if !inFlightReset.wasTrunc {
			if anc, ok := w.ShardResetAnchor(sid); ok &&
				anc.Term == inFlightReset.term &&
				anc.LSN == inFlightReset.newLSN &&
				anc.PrefixHash == inFlightReset.prefixHash &&
				recSt.DurableLSN == inFlightReset.newLSN &&
				recSt.PrefixHash == inFlightReset.prefixHash {
				landed = true
			}
		} else {
			if recSt.DurableLSN == inFlightReset.newLSN &&
				recSt.LastTerm == inFlightReset.term &&
				recSt.PrefixHash == inFlightReset.prefixHash {
				// Could match pre-truncate state only if targetLSN == oldDurableLSN;
				// in either case applying truncate to targetLSN is idempotent!
				landed = true
			}
		}
		if landed {
			if inFlightReset.wasTrunc {
				so.applyTruncate(inFlightReset.term, inFlightReset.newLSN, inFlightReset.prefixHash)
			} else {
				so.applyReset(inFlightReset.term, inFlightReset.newLSN, inFlightReset.prefixHash)
			}
		}
	}

	// On reboot, in-memory coordinator pins are gone; re-register active shards.
	for _, sid := range oracle.shardIDs {
		so := oracle.shards[sid]
		so.pins = nil
		so.forgotten = w.IsShardForgotten(sid)
		if !so.forgotten {
			coord.RegisterShard(sid)
			if ck := w.Checkpoint(sid); ck > 0 {
				coord.UpdateCheckpoint(sid, ck)
			}
		}
	}

	// First check invariants against pre-reconciliation confirmed + tentative.
	assertWALInvariants(t, w, coord, fs, oracle, label+"/pre-reconcile", oracle.shardIDs[0])

	// Promote whichever prefix of tentative actually survived on disk into confirmed.
	for _, sid := range oracle.shardIDs {
		so := oracle.shards[sid]
		recDurable := w.ShardDurableLSN(sid)
		if len(so.tentative) > 0 {
			for _, tr := range so.tentative {
				if tr.LSN <= recDurable {
					so.confirmed = append(so.confirmed, tr)
				}
			}
			so.tentative = nil
		}
		recSt, _ := w.ShardState(sid)
		so.durableLSN = recSt.DurableLSN
		so.lastTerm = recSt.LastTerm
		so.prefixHash = recSt.PrefixHash
		so.stagedLSN = recSt.DurableLSN
		so.stagedTerm = recSt.LastTerm
		so.stagedHash = recSt.PrefixHash
		so.durableCkpt = w.Checkpoint(sid)
		so.durableCommit = w.PersistedCommittedLSN(sid)
	}

	// Re-check invariants with zero tentative pending.
	assertWALInvariants(t, w, coord, fs, oracle, label+"/post-reconcile", oracle.shardIDs[1])
}

func makeFuzzPayload(rng *sim.Rand, kind int, seq int) []byte {
	switch kind {
	case 0:
		// Empty payload (0 B)
		return nil
	case 1:
		// Small compressible payload
		return bytes.Repeat([]byte(fmt.Sprintf("step-%04d-", seq)), 8)
	case 2:
		// 4 KiB - 1 (just below walInlineArenaThreshold)
		return bytes.Repeat([]byte{byte('A' + seq%26)}, 4095)
	case 3:
		// 4 KiB exact (walInlineArenaThreshold boundary)
		b := rng.Bytes(4096)
		return b
	case 4:
		// 4 KiB + 1 (just above walInlineArenaThreshold -> bufpool 8 KiB class!)
		b := make([]byte, 4097)
		copy(b, bytes.Repeat([]byte(fmt.Sprintf("pool-%04d", seq)), 460))
		return b
	case 5:
		// 16 KiB compressible (exercises LZ4 + bufpool 16 KiB class)
		pat := []byte(fmt.Sprintf(`{"k":"v-%04d","pad":"0123456789abcdef"}`, seq))
		return bytes.Repeat(pat, (16<<10)/len(pat)+1)[:16<<10]
	default:
		// 16 KiB incompressible (exercises LZ4 raw fallback + bufpool 16 KiB class)
		return rng.Bytes(16 << 10)
	}
}

func fuzzRecordType(rng *sim.Rand) wal.RecordType {
	types := []wal.RecordType{
		wal.RecCreateRun,
		wal.RecSaveStep,
		wal.RecUpdateMeta,
		wal.RecKVOp,
		wal.RecQueueOp,
		wal.RecRunOp,
		wal.RecPartitionBatch,
	}
	return types[rng.IntN(len(types))]
}

// =============================================================================
// 1. TestWALCrashAndReorderFuzzer
// =============================================================================

func TestWALCrashAndReorderFuzzer(t *testing.T) {
	numSeeds := walFuzzEnvInt("WAL_FUZZ_SEEDS", defaultWALFuzzSeeds)
	numSteps := walFuzzEnvInt("WAL_FUZZ_STEPS", defaultWALFuzzSteps)
	trace := walFuzzTraceEnabled()

	t.Run("DeterministicSeedBattery", func(t *testing.T) {
		for seedIdx := 0; seedIdx < numSeeds; seedIdx++ {
			perShardLSN := seedIdx%2 == 0
			primaryMode := sim.PowerLossMode(seedIdx % 3)
			seed := uint64(0x57414C00 + seedIdx*97 + 1)
			t.Run(fmt.Sprintf("seed=%d/perShard=%v/mode=%s", seedIdx, perShardLSN, walPowerLossModeName(primaryMode)), func(t *testing.T) {
				runWALFuzzSeed(t, seed, numSteps, perShardLSN, primaryMode, trace)
			})
		}
	})

	t.Run("TargetedCrashBoundaries", func(t *testing.T) {
		for _, perShard := range []bool{true, false} {
			for _, mode := range []sim.PowerLossMode{
				sim.PowerLossDropAll,
				sim.PowerLossReorderSubset,
				sim.PowerLossTornPage,
			} {
				t.Run(fmt.Sprintf("perShard=%v/mode=%s", perShard, walPowerLossModeName(mode)), func(t *testing.T) {
					runTargetedCrashBoundaries(t, perShard, mode)
				})
			}
		}
	})

	t.Run("StripesFreshInitAndBindCrashMatrix", func(t *testing.T) {
		runStripesCrashMatrix(t)
	})
}

func runWALFuzzSeed(t *testing.T, seed uint64, steps int, perShardLSN bool, primaryMode sim.PowerLossMode, trace bool) {
	rng := sim.NewRand(seed)
	ffs := newFuzzFS(seed ^ 0xA5A5)
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	segBytes := int64(8<<10) + int64(rng.IntN(8<<10))
	lz4Enabled := rng.IntN(4) != 0 // 75% LZ4 on, 25% LZ4 off

	openWAL := func(curClk *sim.SimClock) (*wal.WAL, *wal.NodeWALCoordinator) {
		t.Helper()
		w, err := wal.Open(ffs,
			wal.WithClock(curClk),
			wal.WithLogger(quietLogger),
			wal.WithSegmentBytes(segBytes),
			wal.WithLZ4(lz4Enabled),
			wal.WithPerShardLSN(perShardLSN),
		)
		if err != nil {
			t.Fatalf("wal.Open(seed=%d): %v", seed, err)
		}
		coord := wal.NewNodeWALCoordinator(w, curClk)
		return w, coord
	}

	shards := []uint32{1, 2, 3}
	oracle := newWALOracle(perShardLSN, shards)
	w, coord := openWAL(clk)
	for _, sid := range shards {
		coord.RegisterShard(sid)
	}
	defer func() {
		if w != nil {
			_ = coord.Close()
		}
	}()

	logf := func(step int, format string, args ...any) {
		if trace {
			t.Logf("[seed=%d step=%d] "+format, append([]any{seed, step}, args...)...)
		}
	}

	pickMode := func() sim.PowerLossMode {
		if rng.IntN(2) == 0 {
			return primaryMode
		}
		return sim.PowerLossMode(rng.IntN(3))
	}

	// Helper to ensure shard is registered & unforgotten before writing.
	ensureActive := func(sid uint32) {
		so := oracle.shards[sid]
		if so.forgotten {
			coord.RegisterShard(sid)
			so.forgotten = false
		}
	}

	// Helper to record a staged/confirmed write in the oracle.
	recordWrite := func(rec wal.Record, durable bool) {
		so := oracle.shards[rec.ShardID]
		so.forgotten = false
		so.stagedLSN = rec.LSN
		so.stagedTerm = rec.Term
		so.stagedHash = rec.PrefixHash
		cp := rec
		cp.Payload = bytes.Clone(rec.Payload)
		if durable {
			oracle.promoteAllTentative()
			so.confirmed = append(so.confirmed, cp)
			so.durableLSN = cp.LSN
			so.lastTerm = cp.Term
			so.prefixHash = cp.PrefixHash
		} else {
			so.tentative = append(so.tentative, cp)
		}
	}

	// Reboot helper: crashes SimFS, creates a fresh SimClock (no stale timers
	// from dead process), reopens WAL + Coordinator, reconciles oracle, and
	// optionally performs an immediate double crash right after Open()!
	rebootAfterCrash := func(step int, mode sim.PowerLossMode, alreadyCrashed bool, doDoubleCrash bool,
		inFlightReset *struct {
			shardID    uint32
			term       uint64
			newLSN     uint64
			prefixHash uint64
			wasTrunc   bool
		},
		reclaimPossible bool,
		reclaimFloors map[uint32]uint64,
	) {
		ffs.disarm()
		if !alreadyCrashed {
			ffs.SimFS.Crash(mode)
		}
		clk = sim.NewSimClock(clk.Now().Add(time.Second))
		w, coord = openWAL(clk)
		reconcileOracleAfterCrash(t, w, coord, ffs.SimFS, oracle,
			fmt.Sprintf("seed=%d/step=%d/crash(%s)", seed, step, walPowerLossModeName(mode)),
			inFlightReset, reclaimPossible, reclaimFloors)

		if doDoubleCrash {
			m2 := pickMode()
			logf(step, "immediate double-crash (%s) right after Open()", walPowerLossModeName(m2))
			ffs.SimFS.Crash(m2)
			clk = sim.NewSimClock(clk.Now().Add(time.Second))
			w, coord = openWAL(clk)
			reconcileOracleAfterCrash(t, w, coord, ffs.SimFS, oracle,
				fmt.Sprintf("seed=%d/step=%d/double-crash(%s)", seed, step, walPowerLossModeName(m2)),
				nil, false, nil)
		}
	}

	// Ensure at least one initial record is written before random ops.
	for _, sid := range shards {
		payload := makeFuzzPayload(rng, 2, int(sid))
		rec := wal.Record{Type: wal.RecCreateRun, ShardID: sid, Term: 1, Payload: payload}
		sa, err := w.AppendStaged(rec, true)
		if err != nil {
			t.Fatalf("init AppendStaged(%d): %v", sid, err)
		}
		if err := w.WaitDurable(sa); err != nil {
			t.Fatalf("init WaitDurable(%d): %v", sid, err)
		}
		rec.LSN = sa.LSN
		rec.PrefixHash = sa.PrefixHash
		recordWrite(rec, true)
	}

	for step := 0; step < steps; step++ {
		op := rng.IntN(100)
		sid := shards[rng.IntN(len(shards))]
		so := oracle.shards[sid]

		switch {
		case op < 16:
			// Append / AppendSync with mixed payload sizes (0B, 4KiB±1, 16KiB comp/incomp).
			ensureActive(sid)
			pKind := rng.IntN(7)
			payload := makeFuzzPayload(rng, pKind, step)
			orig := bytes.Clone(payload)
			term := max(uint64(1), so.stagedTerm)
			rec := wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: term, Payload: payload}
			var (
				lsn uint64
				err error
			)
			useSync := rng.IntN(2) == 0
			if useSync {
				lsn, err = w.AppendSync(rec)
			} else {
				lsn, err = w.Append(rec)
			}
			if err != nil {
				t.Fatalf("step %d Append(sync=%v, sid=%d): %v", step, useSync, sid, err)
			}
			// Mutate caller slice after append to verify zero aliasing.
			if len(payload) > 0 {
				payload[0] ^= 0xFF
			}
			rec.LSN = lsn
			rec.Payload = orig
			rec.PrefixHash = wal.NextPrefixHash(so.stagedHash, rec.Term, rec.LSN, rec.Type, orig)
			durable := useSync || w.WALDelay() == 0
			recordWrite(rec, durable)
			logf(step, "Append(sync=%v) sid=%d lsn=%d bytes=%d durable=%v", useSync, sid, lsn, len(orig), durable)

		case op < 26:
			// AppendBatch across 2..4 records spanning multiple shards.
			count := 2 + rng.IntN(3)
			batch := make([]wal.Record, count)
			origPayloads := make([][]byte, count)
			localTerm := make(map[uint32]uint64, 3)
			for _, s := range shards {
				localTerm[s] = max(uint64(1), oracle.shards[s].stagedTerm)
			}
			for i := 0; i < count; i++ {
				s := shards[rng.IntN(len(shards))]
				ensureActive(s)
				p := makeFuzzPayload(rng, rng.IntN(7), step*10+i)
				origPayloads[i] = bytes.Clone(p)
				batch[i] = wal.Record{
					Type:    fuzzRecordType(rng),
					ShardID: s,
					Term:    localTerm[s],
					Payload: p,
				}
			}
			sa, err := w.AppendBatchStaged(batch, rng.IntN(2) == 0)
			if err != nil {
				t.Fatalf("step %d AppendBatchStaged: %v", step, err)
			}
			forceDurable := rng.IntN(2) == 0 || w.WALDelay() == 0
			if forceDurable {
				if err := w.WaitDurable(sa); err != nil {
					t.Fatalf("step %d WaitDurable(batch): %v", step, err)
				}
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush(batch): %v", step, err)
				}
			}
			// Reconstruct exact assigned LSNs for oracle.
			if perShardLSN {
				for i := range batch {
					s := batch[i].ShardID
					ss := oracle.shards[s]
					rec := batch[i]
					rec.Payload = origPayloads[i]
					rec.LSN = ss.stagedLSN + 1
					rec.PrefixHash = wal.NextPrefixHash(ss.stagedHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
					recordWrite(rec, forceDurable)
				}
			} else {
				// Global LSN mode: batch assigned consecutive LSNs ending at sa.LSN.
				firstLSN := sa.LSN - uint64(count) + 1
				for i := range batch {
					s := batch[i].ShardID
					ss := oracle.shards[s]
					rec := batch[i]
					rec.Payload = origPayloads[i]
					rec.LSN = firstLSN + uint64(i)
					rec.PrefixHash = wal.NextPrefixHash(ss.stagedHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
					recordWrite(rec, forceDurable)
				}
			}
			logf(step, "AppendBatch count=%d lastLSN=%d durable=%v", count, sa.LSN, forceDurable)

		case op < 36:
			// AppendStaged (forceSync=false/true) or AppendStagedAutoCommit under WALDelay toggle.
			ensureActive(sid)
			if rng.IntN(2) == 0 {
				w.SetWALDelay(5 * time.Millisecond)
			} else {
				w.SetWALDelay(0)
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush after SetWALDelay(0): %v", step, err)
				}
				oracle.promoteAllTentative()
			}
			p := makeFuzzPayload(rng, rng.IntN(7), step)
			orig := bytes.Clone(p)
			rec := wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: max(uint64(1), so.stagedTerm), Payload: p}
			autoCommit := rng.IntN(2) == 0
			forceSync := rng.IntN(2) == 0
			var (
				sa  wal.StagedAppend
				err error
			)
			if autoCommit {
				sa, err = w.AppendStagedAutoCommit(rec, forceSync)
			} else {
				sa, err = w.AppendStaged(rec, forceSync)
			}
			if err != nil {
				t.Fatalf("step %d AppendStaged(auto=%v, force=%v): %v", step, autoCommit, forceSync, err)
			}
			rec.LSN = sa.LSN
			rec.PrefixHash = sa.PrefixHash
			rec.Payload = orig

			waitNow := forceSync || w.WALDelay() == 0
			if autoCommit && !waitNow {
				// Advance SimClock so auto-commit flush timer fires cleanly.
				clk.Advance(10 * time.Millisecond)
				waitNow = true
			}
			if waitNow {
				if err := w.WaitDurable(sa); err != nil {
					t.Fatalf("step %d WaitDurable: %v", step, err)
				}
				recordWrite(rec, true)
				if autoCommit {
					if pc := w.PersistedCommittedLSN(sid); pc > so.durableCommit {
						so.durableCommit = pc
					}
				}
			} else {
				recordWrite(rec, false)
			}
			logf(step, "AppendStaged(auto=%v, force=%v, delay=%v) sid=%d lsn=%d wait=%v", autoCommit, forceSync, w.WALDelay(), sid, sa.LSN, waitNow)

		case op < 42:
			// Flush or SealActiveSegment (plus optional AppendTermBarrier).
			switch rng.IntN(3) {
			case 0:
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush: %v", step, err)
				}
				oracle.promoteAllTentative()
				logf(step, "Flush")
			case 1:
				if err := w.SealActiveSegment(); err != nil {
					t.Fatalf("step %d SealActiveSegment: %v", step, err)
				}
				oracle.promoteAllTentative()
				logf(step, "SealActiveSegment")
			default:
				ensureActive(sid)
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before TermBarrier: %v", step, err)
				}
				oracle.promoteAllTentative()
				prevTerm := so.lastTerm
				prevLSN := so.durableLSN
				newTerm := prevTerm + 1
				lsn, err := w.AppendTermBarrier(sid, newTerm, prevTerm, prevLSN)
				if err != nil {
					t.Fatalf("step %d AppendTermBarrier(sid=%d, %d->%d): %v", step, sid, prevTerm, newTerm, err)
				}
				tbPayload := wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: newTerm, PrevTerm: prevTerm, PrevLSN: prevLSN})
				rec := wal.Record{
					Type:       wal.RecTermBarrier,
					ShardID:    sid,
					Term:       newTerm,
					LSN:        lsn,
					PrefixHash: wal.NextPrefixHash(so.prefixHash, newTerm, lsn, wal.RecTermBarrier, tbPayload),
					Payload:    tbPayload,
				}
				recordWrite(rec, true)
				// Negative control: stale term must fail with ErrStaleTerm.
				if prevTerm > 0 {
					_, staleErr := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: sid, Term: prevTerm, Payload: []byte("stale")})
					if !errors.Is(staleErr, wal.ErrStaleTerm) {
						t.Fatalf("step %d stale term append err=%v, want ErrStaleTerm", step, staleErr)
					}
				}
				logf(step, "AppendTermBarrier sid=%d term=%d lsn=%d", sid, newTerm, lsn)
			}

		case op < 52:
			// SetCheckpoint / WriteCheckpointsGuarded / PersistCommittedLSN / PersistCommittedAll.
			if err := w.Flush(); err != nil {
				t.Fatalf("step %d Flush before ckpt/commit: %v", step, err)
			}
			oracle.promoteAllTentative()
			sub := rng.IntN(4)
			switch sub {
			case 0:
				// SetCheckpoint (advancing within durable range).
				ensureActive(sid)
				if so.durableLSN > 0 {
					target := so.durableCkpt + uint64(rng.IntN(int(min(uint64(16), so.durableLSN+2))))
					if target > so.durableLSN+1 {
						target = so.durableLSN + 1
					}
					if err := w.SetCheckpoint(sid, target); err != nil {
						t.Fatalf("step %d SetCheckpoint(%d, %d): %v", step, sid, target, err)
					}
					gotCkpt := w.Checkpoint(sid)
					if gotCkpt > so.durableCkpt {
						so.durableCkpt = gotCkpt
					}
					coord.UpdateCheckpoint(sid, gotCkpt)
					logf(step, "SetCheckpoint sid=%d target=%d got=%d", sid, target, gotCkpt)
				}
			case 1:
				// WriteCheckpointsGuarded for all active shards.
				gens := w.ShardResetGens()
				ckpts := make(map[uint32]uint64, len(shards))
				for _, s := range shards {
					ss := oracle.shards[s]
					if !ss.forgotten && ss.durableLSN > 0 {
						cand := min(ss.durableLSN+1, ss.durableCkpt+1+uint64(rng.IntN(5)))
						ckpts[s] = cand
					}
				}
				if len(ckpts) > 0 {
					if err := w.WriteCheckpointsGuarded(ckpts, gens, nil); err != nil {
						t.Fatalf("step %d WriteCheckpointsGuarded: %v", step, err)
					}
					for s := range ckpts {
						got := w.Checkpoint(s)
						if got > oracle.shards[s].durableCkpt {
							oracle.shards[s].durableCkpt = got
						}
						coord.UpdateCheckpoint(s, got)
					}
					logf(step, "WriteCheckpointsGuarded %v", ckpts)
				}
			case 2:
				// PersistCommittedLSN
				ensureActive(sid)
				if so.durableLSN > 0 {
					target := so.durableCommit + 1 + uint64(rng.IntN(int(min(uint64(8), so.durableLSN+1))))
					if target > so.durableLSN {
						target = so.durableLSN
					}
					if err := w.PersistCommittedLSN(sid, target); err != nil {
						t.Fatalf("step %d PersistCommittedLSN(%d, %d): %v", step, sid, target, err)
					}
					if pc := w.PersistedCommittedLSN(sid); pc > so.durableCommit {
						so.durableCommit = pc
					}
					logf(step, "PersistCommittedLSN sid=%d target=%d persisted=%d", sid, target, w.PersistedCommittedLSN(sid))
				}
			default:
				// RecordCommittedLSN + PersistCommittedAll
				for _, s := range shards {
					ss := oracle.shards[s]
					if !ss.forgotten && ss.durableLSN > ss.durableCommit {
						cand := ss.durableCommit + 1 + uint64(rng.IntN(int(min(uint64(4), ss.durableLSN-ss.durableCommit))))
						w.RecordCommittedLSN(s, cand)
					}
				}
				if err := w.PersistCommittedAll(); err != nil {
					t.Fatalf("step %d PersistCommittedAll: %v", step, err)
				}
				for _, s := range shards {
					if pc := w.PersistedCommittedLSN(s); pc > oracle.shards[s].durableCommit {
						oracle.shards[s].durableCommit = pc
					}
				}
				logf(step, "PersistCommittedAll")
			}

		case op < 62:
			// PinShard / Unpin / ForgetShard / UnforgetShard / Coordinator Reclaim.
			sub := rng.IntN(4)
			switch sub {
			case 0:
				// Acquire a PinShard on sid at some retained confirmed LSN.
				if len(so.confirmed) > 0 && len(so.pins) < 3 {
					// Pick a record >= reclaimCutoff so it is currently retained.
					var candidates []uint64
					for _, r := range so.confirmed {
						if r.LSN >= so.reclaimCutoff {
							candidates = append(candidates, r.LSN)
						}
					}
					if len(candidates) > 0 {
						pinLSN := candidates[rng.IntN(len(candidates))]
						oracle.nextPinID++
						unpin := coord.PinShard(sid, pinLSN)
						so.pins = append(so.pins, fuzzPin{
							id:      oracle.nextPinID,
							shardID: sid,
							fromLSN: pinLSN,
							unpin:   unpin,
						})
						logf(step, "PinShard sid=%d fromLSN=%d (pins=%d)", sid, pinLSN, len(so.pins))
					}
				}
			case 1:
				// Release an active pin.
				if len(so.pins) > 0 {
					idx := rng.IntN(len(so.pins))
					p := so.pins[idx]
					p.unpin()
					so.pins = append(so.pins[:idx], so.pins[idx+1:]...)
					logf(step, "Unpin sid=%d fromLSN=%d (rem=%d)", sid, p.fromLSN, len(so.pins))
				}
			case 2:
				// ForgetShard (possibly WHILE holding an active pin to verify pin protection!) or Re-register.
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before ForgetShard: %v", step, err)
				}
				oracle.promoteAllTentative()
				if !so.forgotten {
					coord.ForgetShard(sid)
					so.forgotten = true
					logf(step, "ForgetShard sid=%d (activePins=%d)", sid, len(so.pins))
				} else {
					coord.RegisterShard(sid)
					if ck := w.Checkpoint(sid); ck > 0 {
						coord.UpdateCheckpoint(sid, ck)
					}
					so.forgotten = false
					logf(step, "RegisterShard(unforget) sid=%d", sid)
				}
			default:
				// Coordinator Reclaim (with keepReplayBytes = 0 or small value).
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before Reclaim: %v", step, err)
				}
				oracle.promoteAllTentative()
				keepBytes := int64(0)
				if rng.IntN(2) == 0 {
					keepBytes = int64(4<<10 + rng.IntN(16<<10))
				}
				// Compute what safeLSN each shard permits BEFORE calling Reclaim.
				preSafe := make(map[uint32]uint64, len(shards))
				for _, s := range shards {
					ss := oracle.shards[s]
					if pinLSN, hasPin := ss.minActivePinLSN(); hasPin {
						// Active pin MUST protect >= pinLSN even if forgotten!
						if ss.forgotten {
							preSafe[s] = pinLSN
						} else if eff, ok := coord.EffectiveSafeLSN(s); ok {
							preSafe[s] = min(eff, pinLSN)
						}
					} else if ss.forgotten {
						preSafe[s] = ^uint64(0)
					} else if eff, ok := coord.EffectiveSafeLSN(s); ok {
						preSafe[s] = eff
					}
				}
				n, err := coord.Reclaim(keepBytes)
				if err != nil {
					t.Fatalf("step %d coord.Reclaim(%d): %v", step, keepBytes, err)
				}
				for _, s := range shards {
					ss := oracle.shards[s]
					if ck := w.Checkpoint(s); ck > ss.durableCkpt {
						ss.durableCkpt = ck
					}
					if pc := w.PersistedCommittedLSN(s); pc > ss.durableCommit {
						ss.durableCommit = pc
					}
					if n > 0 && preSafe[s] > ss.reclaimCutoff {
						ss.reclaimCutoff = preSafe[s]
					}
				}
				logf(step, "coord.Reclaim(keep=%d) -> reclaimed=%d", keepBytes, n)
			}

		case op < 72:
			// AppendShardTruncate (across segment boundaries and to LSN 0!) or AppendShardReset (lower/same/higher).
			if err := w.Flush(); err != nil {
				t.Fatalf("step %d Flush before reset/truncate: %v", step, err)
			}
			oracle.promoteAllTentative()
			if rng.IntN(2) == 0 {
				// AppendShardTruncate
				commitFloor := max(w.CommittedLSN(sid), w.PersistedCommittedLSN(sid))
				// Negative control: if commitFloor > 0, truncating below commitFloor MUST fail.
				if commitFloor > 0 {
					if err := w.AppendShardTruncate(sid, so.lastTerm, commitFloor-1, 0xDEAD); !errors.Is(err, wal.ErrTruncateBelowCommitted) {
						t.Fatalf("step %d AppendShardTruncate below commit (%d < %d) err=%v, want ErrTruncateBelowCommitted",
							step, commitFloor-1, commitFloor, err)
					}
				}
				// Find a valid truncation target >= commitFloor (or LSN 0 when commitFloor == 0).
				var targetTerm, targetLSN, targetHash uint64
				canTrunc := false
				if commitFloor == 0 && rng.IntN(3) == 0 {
					// Truncate all the way to LSN 0!
					targetTerm, targetLSN, targetHash = 0, 0, 0
					canTrunc = true
				} else {
					var cands []wal.Record
					for _, r := range so.confirmed {
						if r.LSN >= commitFloor && r.LSN < so.durableLSN {
							cands = append(cands, r)
						}
					}
					if len(cands) > 0 {
						pick := cands[rng.IntN(len(cands))]
						targetTerm, targetLSN, targetHash = pick.Term, pick.LSN, pick.PrefixHash
						canTrunc = true
					}
				}
				if canTrunc {
					ensureActive(sid)
					if err := w.AppendShardTruncate(sid, targetTerm, targetLSN, targetHash); err != nil {
						t.Fatalf("step %d AppendShardTruncate(sid=%d, targetLSN=%d): %v", step, sid, targetLSN, err)
					}
					so.applyTruncate(targetTerm, targetLSN, targetHash)
					coord.ClampShardCheckpoint(sid, w.Checkpoint(sid))
					logf(step, "AppendShardTruncate sid=%d targetLSN=%d", sid, targetLSN)
				}
			} else {
				// AppendShardReset: lower (including 0), same, or higher LSN.
				ensureActive(sid)
				var newLSN uint64
				switch rng.IntN(4) {
				case 0:
					newLSN = 0
				case 1:
					if so.durableLSN > 1 {
						newLSN = uint64(rng.IntN(int(min(uint64(64), so.durableLSN))))
					}
				case 2:
					newLSN = so.durableLSN
				default:
					newLSN = so.durableLSN + 1 + uint64(rng.IntN(10))
				}
				newTerm := max(uint64(1), so.lastTerm+uint64(rng.IntN(2)))
				newHash := uint64(0x10000) + uint64(step)*131 + uint64(sid)
				if newLSN == 0 {
					newHash = 0
				}
				if err := w.AppendShardReset(sid, newTerm, newLSN, newHash); err != nil {
					t.Fatalf("step %d AppendShardReset(sid=%d, newLSN=%d): %v", step, sid, newLSN, err)
				}
				so.applyReset(newTerm, newLSN, newHash)
				coord.ResetShardCheckpoint(sid, w.Checkpoint(sid))
				logf(step, "AppendShardReset sid=%d newTerm=%d newLSN=%d", sid, newTerm, newLSN)
			}

		default:
			// Crash & Double-Crash scenarios!
			mode := pickMode()
			doDouble := rng.IntN(2) == 0
			crashKind := rng.IntN(6)
			switch crashKind {
			case 0:
				// Crash after unsynced append under WALDelay > 0.
				ensureActive(sid)
				w.SetWALDelay(50 * time.Millisecond)
				p := makeFuzzPayload(rng, rng.IntN(7), step)
				orig := bytes.Clone(p)
				rec := wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: max(uint64(1), so.stagedTerm), Payload: p}
				sa, err := w.AppendStaged(rec, false)
				if err != nil {
					t.Fatalf("step %d unsynced AppendStaged: %v", step, err)
				}
				rec.LSN = sa.LSN
				rec.PrefixHash = sa.PrefixHash
				rec.Payload = orig
				recordWrite(rec, false)
				logf(step, "CRASH(unsynced, %s, double=%v) sid=%d stagedLSN=%d", walPowerLossModeName(mode), doDouble, sid, sa.LSN)
				rebootAfterCrash(step, mode, false, doDouble, nil, false, nil)

			case 1:
				// Crash mid-rotation (during SealActiveSegment).
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before mid-rotate crash: %v", step, err)
				}
				oracle.promoteAllTentative()
				crashStep := 1 + rng.IntN(4)
				ffs.armCrash(mode, func(op, name string, callIdx int, _ bool) bool {
					return callIdx == crashStep
				})
				_ = w.SealActiveSegment()
				crashed := ffs.disarm()
				logf(step, "CRASH(mid-rotation call=%d fired=%v, %s, double=%v)", crashStep, crashed, walPowerLossModeName(mode), doDouble)
				rebootAfterCrash(step, mode, crashed, doDouble, nil, false, nil)

			case 2:
				// Crash post-wal.ckpt-rename pre-SyncDir.
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before post-ckpt-rename crash: %v", step, err)
				}
				oracle.promoteAllTentative()
				ensureActive(sid)
				ffs.armCrash(mode, func(op, _ string, _ int, sawCkpt bool) bool {
					return op == "syncdir" && sawCkpt
				})
				target := so.durableLSN + 1
				_ = w.SetCheckpoint(sid, target)
				crashed := ffs.disarm()
				logf(step, "CRASH(post-ckpt-rename-pre-syncdir fired=%v, %s, double=%v)", crashed, walPowerLossModeName(mode), doDouble)
				rebootAfterCrash(step, mode, crashed, doDouble, nil, false, nil)

			case 3:
				// Crash post-RecShardReset before wal.ckpt rewrite!
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before post-reset crash: %v", step, err)
				}
				oracle.promoteAllTentative()
				ensureActive(sid)
				newLSN := uint64(0)
				if so.durableLSN > 2 && rng.IntN(2) == 0 {
					newLSN = so.durableLSN / 2
				}
				newTerm := max(uint64(1), so.lastTerm+1)
				newHash := uint64(0xCAFE0000) + uint64(step)
				if newLSN == 0 {
					newHash = 0
				}
				ffs.armCrash(mode, func(op, name string, _ int, _ bool) bool {
					return name == "wal.ckpt.tmp" && (op == "open" || op == "pwrite")
				})
				_ = w.AppendShardReset(sid, newTerm, newLSN, newHash)
				crashed := ffs.disarm()
				logf(step, "CRASH(post-reset-pre-ckpt fired=%v, %s, double=%v) sid=%d newLSN=%d", crashed, walPowerLossModeName(mode), doDouble, sid, newLSN)
				rebootAfterCrash(step, mode, crashed, doDouble, &struct {
					shardID    uint32
					term       uint64
					newLSN     uint64
					prefixHash uint64
					wasTrunc   bool
				}{shardID: sid, term: newTerm, newLSN: newLSN, prefixHash: newHash, wasTrunc: false}, false, nil)

			case 4:
				// Crash mid-Reclaim (on Remove or SyncDir).
				if err := w.Flush(); err != nil {
					t.Fatalf("step %d Flush before mid-reclaim crash: %v", step, err)
				}
				oracle.promoteAllTentative()
				preSafe := make(map[uint32]uint64, len(shards))
				for _, s := range shards {
					ss := oracle.shards[s]
					if pinLSN, hasPin := ss.minActivePinLSN(); hasPin {
						if ss.forgotten {
							preSafe[s] = pinLSN
						} else if eff, ok := coord.EffectiveSafeLSN(s); ok {
							preSafe[s] = min(eff, pinLSN)
						}
					} else if ss.forgotten {
						preSafe[s] = ^uint64(0)
					} else if eff, ok := coord.EffectiveSafeLSN(s); ok {
						preSafe[s] = eff
					}
				}
				hitSyncDir := rng.IntN(2) == 0
				ffs.armCrash(mode, func(op, name string, _ int, _ bool) bool {
					if hitSyncDir {
						return op == "syncdir"
					}
					return op == "remove" && strings.HasPrefix(name, "wal-")
				})
				_, _ = coord.Reclaim(0)
				crashed := ffs.disarm()
				logf(step, "CRASH(mid-reclaim fired=%v, %s, double=%v)", crashed, walPowerLossModeName(mode), doDouble)
				rebootAfterCrash(step, mode, crashed, doDouble, nil, true, preSafe)

			default:
				// Clean abrupt crash (no fault hook) + immediate double crash right after Open().
				logf(step, "CRASH(abrupt, %s, double=true)", walPowerLossModeName(mode))
				rebootAfterCrash(step, mode, false, true, nil, false, nil)
			}
		}

		// Strict Per-Step Invariant Checker after EVERY step!
		assertWALInvariants(t, w, coord, ffs.SimFS, oracle,
			fmt.Sprintf("seed=%d/step=%d", seed, step), shards[step%len(shards)])
	}

	// =========================================================================
	// End-of-seed post-drain resource-return gate (Requirement #4)
	// =========================================================================
	w.SetWALDelay(0)
	if err := w.Flush(); err != nil {
		t.Fatalf("drain Flush: %v", err)
	}
	oracle.promoteAllTentative()

	// Unpin all pins, register all shards, advance checkpoints to DurableLSN+1.
	for _, sid := range shards {
		so := oracle.shards[sid]
		for _, p := range so.pins {
			p.unpin()
		}
		so.pins = nil
		if so.forgotten {
			coord.RegisterShard(sid)
			so.forgotten = false
		}
		targetCkpt := w.ShardDurableLSN(sid) + 1
		if !perShardLSN {
			targetCkpt = w.DurableLSN() + 1
		}
		if err := w.SetCheckpoint(sid, targetCkpt); err != nil {
			t.Fatalf("drain SetCheckpoint(%d, %d): %v", sid, targetCkpt, err)
		}
		coord.ResetShardCheckpoint(sid, targetCkpt)
		so.durableCkpt = w.Checkpoint(sid)
		so.reclaimCutoff = targetCkpt
	}

	if err := w.SealActiveSegment(); err != nil {
		t.Fatalf("drain SealActiveSegment: %v", err)
	}
	if _, err := coord.Reclaim(0); err != nil {
		t.Fatalf("drain coord.Reclaim(0): %v", err)
	}

	assertWALInvariants(t, w, coord, ffs.SimFS, oracle, fmt.Sprintf("seed=%d/post-drain", seed), shards[0])

	// Verify only 1 empty active segment remains on disk, zero leaked pins/FDs.
	st := w.Stats()
	if st.Segments != 1 || st.ActiveSegments != 1 || st.SealedSegments != 0 {
		t.Fatalf("seed=%d post-drain segments: got total=%d active=%d sealed=%d, want 1/1/0 (blockedBy=%+v)",
			seed, st.Segments, st.ActiveSegments, st.SealedSegments, st.ReclaimBlockedBy)
	}
	if st.PinnedSegments != 0 || st.PendingRecords != 0 || st.PendingBytes != 0 {
		t.Fatalf("seed=%d post-drain leaked state: pinned=%d pendingRecs=%d pendingBytes=%d",
			seed, st.PinnedSegments, st.PendingRecords, st.PendingBytes)
	}
	var drainedRecs int
	if err := w.Replay(0, func(wal.Record) error {
		drainedRecs++
		return nil
	}); err != nil {
		t.Fatalf("seed=%d post-drain Replay: %v", seed, err)
	}
	if drainedRecs != 0 {
		t.Fatalf("seed=%d post-drain expected 0 records in empty active segment, got %d", seed, drainedRecs)
	}
	if got := ffs.Stats().OpenHandles; got != 1 {
		t.Fatalf("seed=%d post-drain OpenHandles=%d, want 1 (only active segment)", seed, got)
	}
	if err := coord.Close(); err != nil {
		t.Fatalf("seed=%d post-drain Close: %v", seed, err)
	}
	w = nil
	if got := ffs.Stats().OpenHandles; got != 0 {
		t.Fatalf("seed=%d post-Close OpenHandles=%d, want 0 (FD leak!)", seed, got)
	}

	// Final reopen check after drain & close.
	clk = sim.NewSimClock(clk.Now().Add(time.Second))
	wFinal, coordFinal := openWAL(clk)
	defer func() { _ = coordFinal.Close() }()
	if st2 := wFinal.Stats(); st2.Segments != 1 || st2.SealedSegments != 0 {
		t.Fatalf("seed=%d final reopen segments=%d sealed=%d, want 1/0", seed, st2.Segments, st2.SealedSegments)
	}
	if err := coordFinal.Close(); err != nil {
		t.Fatalf("seed=%d final reopen Close: %v", seed, err)
	}
	if got := ffs.Stats().OpenHandles; got != 0 {
		t.Fatalf("seed=%d final OpenHandles=%d, want 0", seed, got)
	}
}

// runTargetedCrashBoundaries deterministically exercises every required crash
// and double-crash boundary under the given (perShardLSN, PowerLossMode) pair.
func runTargetedCrashBoundaries(t *testing.T, perShardLSN bool, mode sim.PowerLossMode) {
	seedBase := uint64(0x70000) + uint64(mode)*100
	if perShardLSN {
		seedBase += 1000
	}

	openW := func(ffs *fuzzFS, clk *sim.SimClock) *wal.WAL {
		t.Helper()
		w, err := wal.Open(ffs,
			wal.WithClock(clk),
			wal.WithLogger(quietLogger),
			wal.WithSegmentBytes(8<<10),
			wal.WithLZ4(true),
			wal.WithPerShardLSN(perShardLSN),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		return w
	}

	// 1. Crash post-RecShardTruncate (across segment boundaries AND to LSN 0)
	//    before wal.ckpt rewrite, followed by mid-Open crash + second Open!
	for _, truncToZero := range []bool{false, true} {
		ffs := newFuzzFS(seedBase + 1)
		clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
		w := openW(ffs, clk)
		var hashAt2 uint64
		var lsnAt2 uint64
		for i := 1; i <= 12; i++ {
			lsn, err := w.Append(wal.Record{
				Type:    wal.RecSaveStep,
				ShardID: 1,
				Term:    1,
				Payload: bytes.Repeat([]byte(fmt.Sprintf("seg-rec-%02d-", i)), 180),
			})
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			if i == 2 {
				st, _ := w.ShardState(1)
				hashAt2 = st.PrefixHash
				lsnAt2 = lsn
			}
		}
		if w.Stats().SealedSegments == 0 {
			if err := w.SealActiveSegment(); err != nil {
				t.Fatalf("SealActiveSegment: %v", err)
			}
		}
		// Set checkpoint above truncate target so AppendShardTruncate must rewrite wal.ckpt.
		if err := w.SetCheckpoint(1, w.ShardDurableLSN(1)); err != nil {
			t.Fatalf("SetCheckpoint: %v", err)
		}

		// Crash right when AppendShardTruncate tries to open wal.ckpt.tmp (after
		// RecShardTruncate is already Fdatasync'd to the active segment!).
		ffs.armCrash(mode, func(op, name string, _ int, _ bool) bool {
			return op == "open" && name == "wal.ckpt.tmp"
		})
		targetLSN, targetTerm, targetHash := lsnAt2, uint64(1), hashAt2
		if truncToZero {
			targetLSN, targetTerm, targetHash = 0, 0, 0
		}
		err := w.AppendShardTruncate(1, targetTerm, targetLSN, targetHash)
		if !ffs.disarm() || err == nil {
			t.Fatalf("expected crash during wal.ckpt rewrite in AppendShardTruncate(toZero=%v), err=%v", truncToZero, err)
		}

		// Mid-Open crash during Open()'s stale-checkpoint clamp rewrite!
		ffs.armCrash(mode, func(op, name string, _ int, _ bool) bool {
			return name == "wal.ckpt.tmp" && op == "fdatasync"
		})
		clk = sim.NewSimClock(clk.Now().Add(time.Second))
		_, openErr := wal.Open(ffs, wal.WithClock(clk), wal.WithLogger(quietLogger), wal.WithSegmentBytes(8<<10), wal.WithLZ4(true), wal.WithPerShardLSN(perShardLSN))
		if ffs.disarm() && openErr == nil {
			t.Fatalf("expected mid-Open crash error")
		}

		// Recovery after double crash MUST succeed and reflect truncated state!
		clk = sim.NewSimClock(clk.Now().Add(time.Second))
		w2 := openW(ffs, clk)
		if got := w2.ShardDurableLSN(1); got != targetLSN {
			t.Fatalf("after truncate(toZero=%v) double-crash: ShardDurableLSN=%d, want %d", truncToZero, got, targetLSN)
		}
		wantCkpt := uint64(0)
		if targetLSN > 0 {
			wantCkpt = targetLSN + 1
		}
		if got := w2.Checkpoint(1); got != wantCkpt {
			t.Fatalf("after truncate(toZero=%v) double-crash: Checkpoint=%d, want %d", truncToZero, got, wantCkpt)
		}
		var replayed []uint64
		if err := w2.ReplayShard(1, 0, func(r wal.Record) error {
			replayed = append(replayed, r.LSN)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard after truncate: %v", err)
		}
		if truncToZero {
			if len(replayed) != 0 {
				t.Fatalf("truncToZero expected 0 replayed records, got %v", replayed)
			}
		} else if len(replayed) != 2 || replayed[1] != lsnAt2 {
			t.Fatalf("cross-segment truncate expected 2 records ending at %d, got %v", lsnAt2, replayed)
		}
		if err := w2.Close(); err != nil {
			t.Fatalf("w2.Close: %v", err)
		}
		if ffs.Stats().OpenHandles != 0 {
			t.Fatalf("leaked OpenHandles=%d", ffs.Stats().OpenHandles)
		}
	}

	// 2. PinShard protects segments against Reclaim EVEN ACROSS ForgetShard!
	{
		ffs := newFuzzFS(seedBase + 20)
		clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
		w := openW(ffs, clk)
		coord := wal.NewNodeWALCoordinator(w, clk)
		coord.RegisterShard(1)

		var wantRecs []wal.Record
		for i := 1; i <= 15; i++ {
			p := bytes.Repeat([]byte(fmt.Sprintf("pin-rec-%02d-", i)), 120)
			lsn, err := w.Append(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: p})
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			wantRecs = append(wantRecs, wal.Record{LSN: lsn, Payload: p})
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		pinLSN := wantRecs[0].LSN
		unpin := coord.PinShard(1, pinLSN)
		coord.UpdateCheckpoint(1, wantRecs[len(wantRecs)-1].LSN+1)
		coord.ForgetShard(1)

		// Reclaim MUST NOT delete segments covering pinLSN while pin is active!
		if _, err := coord.Reclaim(0); err != nil {
			t.Fatalf("coord.Reclaim while pinned+forgotten: %v", err)
		}
		var got []uint64
		if err := w.ReplayShard(1, pinLSN, func(r wal.Record) error {
			got = append(got, r.LSN)
			return nil
		}); err != nil {
			t.Fatalf("ReplayShard while pinned+forgotten: %v", err)
		}
		if len(got) != len(wantRecs) {
			t.Fatalf("PinShard failed to protect segments across ForgetShard: got %d/%d records (pinLSN=%d)",
				len(got), len(wantRecs), pinLSN)
		}

		// After unpin, Reclaim CAN reclaim all sealed segments of the forgotten shard.
		unpin()
		n, err := coord.Reclaim(0)
		if err != nil {
			t.Fatalf("coord.Reclaim after unpin: %v", err)
		}
		if n == 0 || w.Stats().SealedSegments != 0 {
			t.Fatalf("after unpin Reclaim reclaimed=%d sealed=%d, want >0 reclaimed and 0 sealed", n, w.Stats().SealedSegments)
		}
		if err := coord.Close(); err != nil {
			t.Fatalf("coord.Close: %v", err)
		}
		if ffs.Stats().OpenHandles != 0 {
			t.Fatalf("leaked OpenHandles=%d", ffs.Stats().OpenHandles)
		}
	}

	// 3. Post-wal.ckpt-rename pre-SyncDir crash + immediate double crash.
	{
		ffs := newFuzzFS(seedBase + 30)
		clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
		w := openW(ffs, clk)
		for i := 1; i <= 6; i++ {
			if _, err := w.Append(wal.Record{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte(fmt.Sprintf("v-%d", i))}); err != nil {
				t.Fatalf("Append: %v", err)
			}
		}
		if err := w.SetCheckpoint(1, 3); err != nil {
			t.Fatalf("SetCheckpoint(3): %v", err)
		}
		ffs.armCrash(mode, func(op, _ string, _ int, sawCkpt bool) bool {
			return op == "syncdir" && sawCkpt
		})
		_ = w.SetCheckpoint(1, 6)
		if !ffs.disarm() {
			t.Fatalf("expected post-ckpt-rename pre-syncdir crash to fire")
		}
		clk = sim.NewSimClock(clk.Now().Add(time.Second))
		w2 := openW(ffs, clk)
		gotCkpt := w2.Checkpoint(1)
		if gotCkpt != 3 && gotCkpt != 6 {
			t.Fatalf("post-rename pre-SyncDir crash Checkpoint=%d, want 3 or 6", gotCkpt)
		}
		// Immediate double crash right after Open().
		ffs.SimFS.Crash(mode)
		clk = sim.NewSimClock(clk.Now().Add(time.Second))
		w3 := openW(ffs, clk)
		if w3.Checkpoint(1) != gotCkpt {
			t.Fatalf("double crash changed Checkpoint from %d to %d", gotCkpt, w3.Checkpoint(1))
		}
		if err := w3.Close(); err != nil {
			t.Fatalf("w3.Close: %v", err)
		}
	}
}

// runStripesCrashMatrix tests OpenStripes fresh-init crashes at every I/O step
// and StripeLayout.Bind crashes at every I/O step under all 3 PowerLossModes.
func runStripesCrashMatrix(t *testing.T) {
	modes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	for mi, mode := range modes {
		t.Run("FreshInit/"+walPowerLossModeName(mode), func(t *testing.T) {
			for crashAt := 1; crashAt <= 14; crashAt++ {
				ffs := newFuzzFS(uint64(90000 + mi*100 + crashAt))
				clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
				opts := []wal.Option{
					wal.WithClock(clk),
					wal.WithLogger(quietLogger),
					wal.WithPerShardLSN(true),
					wal.WithSegmentBytes(8 << 10),
				}
				ffs.armCrash(mode, func(op, _ string, callIdx int, _ bool) bool {
					return callIdx == crashAt
				})
				_, layout, err := wal.OpenStripes(ffs, 3, opts...)
				crashed := ffs.disarm()
				if !crashed {
					if err != nil {
						t.Fatalf("call %d: OpenStripes failed without crash: %v", crashAt, err)
					}
					if err := layout.Close(); err != nil {
						t.Fatalf("call %d: layout.Close: %v", crashAt, err)
					}
					break
				}
				if err == nil {
					t.Fatalf("call %d: OpenStripes returned nil after injected crash", crashAt)
				}
				if ffs.Stats().OpenHandles != 0 {
					t.Fatalf("call %d: leaked OpenHandles=%d after fresh-init crash", crashAt, ffs.Stats().OpenHandles)
				}

				// Reopen after crash during fresh init: must either succeed cleanly
				// (able to bind, append, crash, and recover) OR fail closed with
				// ErrCorruptSegment and zero leaked handles.
				clk = sim.NewSimClock(clk.Now().Add(time.Second))
				opts[0] = wal.WithClock(clk)
				logs, l2, reopenErr := wal.OpenStripes(ffs.SimFS, 3, opts...)
				if reopenErr != nil {
					if !errors.Is(reopenErr, wal.ErrCorruptSegment) {
						t.Fatalf("call %d: reopen after fresh-init crash got unexpected err %v, want nil or ErrCorruptSegment", crashAt, reopenErr)
					}
					if ffs.Stats().OpenHandles != 0 {
						t.Fatalf("call %d: leaked OpenHandles=%d on failed reopen", crashAt, ffs.Stats().OpenHandles)
					}
					continue
				}
				// Reopen succeeded: verify full end-to-end bind + durable append + restart!
				for _, sid := range []uint32{1, 2, 3} {
					if err := l2.Bind(sid); err != nil {
						t.Fatalf("call %d: Bind(%d): %v", crashAt, sid, err)
					}
					if _, err := logs[l2.Stripe(sid)].AppendSync(wal.Record{
						Type:    wal.RecSaveStep,
						ShardID: sid,
						Term:    1,
						Payload: []byte(fmt.Sprintf("stripe-ok-%d", sid)),
					}); err != nil {
						t.Fatalf("call %d: AppendSync(%d): %v", crashAt, sid, err)
					}
				}
				if err := l2.Close(); err != nil {
					t.Fatalf("call %d: l2.Close: %v", crashAt, err)
				}
				if ffs.Stats().OpenHandles != 0 {
					t.Fatalf("call %d: leaked OpenHandles=%d after l2.Close", crashAt, ffs.Stats().OpenHandles)
				}
			}
		})

		t.Run("Bind/"+walPowerLossModeName(mode), func(t *testing.T) {
			for crashAt := 1; crashAt <= 8; crashAt++ {
				ffs := newFuzzFS(uint64(95000 + mi*100 + crashAt))
				clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
				opts := []wal.Option{
					wal.WithClock(clk),
					wal.WithLogger(quietLogger),
					wal.WithPerShardLSN(true),
					wal.WithSegmentBytes(8 << 10),
				}
				logs, layout, err := wal.OpenStripes(ffs, 3, opts...)
				if err != nil {
					t.Fatalf("OpenStripes: %v", err)
				}
				if err := layout.Bind(1); err != nil {
					t.Fatalf("Bind(1): %v", err)
				}
				wantPayload := []byte("durable-shard-1")
				if _, err := logs[layout.Stripe(1)].AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: wantPayload,
				}); err != nil {
					t.Fatalf("AppendSync(1): %v", err)
				}

				ffs.armCrash(mode, func(op, _ string, callIdx int, _ bool) bool {
					return callIdx == crashAt
				})
				bindErr := layout.Bind(2)
				crashed := ffs.disarm()
				if !crashed {
					if bindErr != nil {
						t.Fatalf("call %d: Bind(2) failed without crash: %v", crashAt, bindErr)
					}
					ffs.SimFS.Crash(mode)
				} else if bindErr == nil {
					t.Fatalf("call %d: Bind(2) returned nil after injected crash", crashAt)
				}

				// Reopen after Bind crash MUST ALWAYS succeed and preserve shard 1!
				clk = sim.NewSimClock(clk.Now().Add(time.Second))
				opts[0] = wal.WithClock(clk)
				logs2, l2, err := wal.OpenStripes(ffs.SimFS, 3, opts...)
				if err != nil {
					t.Fatalf("call %d: reopen after Bind crash failed: %v", crashAt, err)
				}
				if got := logs2[l2.Stripe(1)].ShardDurableLSN(1); got != 1 {
					t.Fatalf("call %d: shard 1 DurableLSN=%d, want 1", crashAt, got)
				}
				// Re-binding shard 2 (idempotent if it survived, binds if it rolled back)
				// and appending MUST succeed cleanly.
				if err := l2.Bind(2); err != nil {
					t.Fatalf("call %d: retry Bind(2): %v", crashAt, err)
				}
				if _, err := logs2[l2.Stripe(2)].AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 2,
					Term:    1,
					Payload: []byte("shard-2-ok"),
				}); err != nil {
					t.Fatalf("call %d: AppendSync(2): %v", crashAt, err)
				}
				if err := l2.Close(); err != nil {
					t.Fatalf("call %d: l2.Close: %v", crashAt, err)
				}
				if ffs.Stats().OpenHandles != 0 {
					t.Fatalf("call %d: leaked OpenHandles=%d", crashAt, ffs.Stats().OpenHandles)
				}
			}
		})
	}
}

// =============================================================================
// 2. TestWALConcurrentGroupCommitReplayCloseRace
// =============================================================================

func TestWALConcurrentGroupCommitReplayCloseRace(t *testing.T) {
	t.Run("ConcurrentHammerAndPostDrainParity", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(0xC0FFEE1))
		clk := sys.NewRealClock()
		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithLogger(quietLogger),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(8<<10),
			wal.WithLZ4(true),
			wal.WithWALDelay(200*time.Microsecond),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(w, clk)
		coord.SetDiskSpaceLimits(1<<20, 90, 85)

		activeShards := []uint32{1, 2, 3}
		churnShard := uint32(4)
		for _, sid := range activeShards {
			coord.RegisterShard(sid)
		}
		coord.RegisterShard(churnShard)

		// Per-shard ground truth for continuously-active shards 1..3.
		type shardLog struct {
			mu   sync.Mutex
			recs []wal.Record
		}
		logs := map[uint32]*shardLog{
			1: {},
			2: {},
			3: {},
		}

		var (
			stop    atomic.Bool
			errOnce sync.Once
			firstMu sync.Mutex
			firstEr error
			wg      sync.WaitGroup
		)
		recordErr := func(format string, args ...any) {
			errOnce.Do(func() {
				firstMu.Lock()
				firstEr = fmt.Errorf(format, args...)
				firstMu.Unlock()
				stop.Store(true)
			})
		}

		// Goroutines 1..4: Group-commit appenders (one per shard 1..3 + churnShard 4).
		for _, sid := range []uint32{1, 2, 3, churnShard} {
			sid := sid
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := sim.NewRand(0x1000 + uint64(sid)*37)
				seq := 0
				for !stop.Load() {
					seq++
					mode := rng.IntN(5)
					switch mode {
					case 0, 1:
						// AppendStaged(forceSync=false/true) + WaitDurable
						p := makeFuzzPayload(rng, rng.IntN(6), seq)
						orig := bytes.Clone(p)
						rec := wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: 1, Payload: p}
						sa, err := w.AppendStaged(rec, mode == 1)
						if err != nil {
							recordErr("shard %d AppendStaged: %v", sid, err)
							return
						}
						if err := w.WaitDurable(sa); err != nil {
							recordErr("shard %d WaitDurable: %v", sid, err)
							return
						}
						if l := logs[sid]; l != nil {
							rec.LSN = sa.LSN
							rec.PrefixHash = sa.PrefixHash
							rec.Payload = orig
							l.mu.Lock()
							l.recs = append(l.recs, rec)
							l.mu.Unlock()
						}
					case 2:
						// AppendStagedAutoCommit + WaitDurable + WaitForCommitBatch
						p := makeFuzzPayload(rng, rng.IntN(5), seq)
						orig := bytes.Clone(p)
						rec := wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: 1, Payload: p}
						sa, err := w.AppendStagedAutoCommit(rec, rng.IntN(2) == 0)
						if err != nil {
							recordErr("shard %d AppendStagedAutoCommit: %v", sid, err)
							return
						}
						if err := w.WaitDurable(sa); err != nil {
							recordErr("shard %d WaitDurable(auto): %v", sid, err)
							return
						}
						w.WaitForCommitBatch(sid, sa.LSN)
						if l := logs[sid]; l != nil {
							rec.LSN = sa.LSN
							rec.PrefixHash = sa.PrefixHash
							rec.Payload = orig
							l.mu.Lock()
							l.recs = append(l.recs, rec)
							l.mu.Unlock()
						}
					case 3:
						// AppendBatchStaged (2..3 records) + WaitDurable
						cnt := 2 + rng.IntN(2)
						batch := make([]wal.Record, cnt)
						origs := make([][]byte, cnt)
						for i := 0; i < cnt; i++ {
							p := makeFuzzPayload(rng, rng.IntN(5), seq*10+i)
							origs[i] = bytes.Clone(p)
							batch[i] = wal.Record{Type: fuzzRecordType(rng), ShardID: sid, Term: 1, Payload: p}
						}
						sa, err := w.AppendBatchStaged(batch, rng.IntN(2) == 0)
						if err != nil {
							recordErr("shard %d AppendBatchStaged: %v", sid, err)
							return
						}
						if err := w.WaitDurable(sa); err != nil {
							recordErr("shard %d WaitDurable(batch): %v", sid, err)
							return
						}
						if l := logs[sid]; l != nil {
							firstLSN := sa.LSN - uint64(cnt) + 1
							l.mu.Lock()
							var prevHash uint64
							if len(l.recs) > 0 {
								prevHash = l.recs[len(l.recs)-1].PrefixHash
							}
							for i := 0; i < cnt; i++ {
								r := batch[i]
								r.LSN = firstLSN + uint64(i)
								r.Payload = origs[i]
								r.PrefixHash = wal.NextPrefixHash(prevHash, r.Term, r.LSN, r.Type, r.Payload)
								prevHash = r.PrefixHash
								l.recs = append(l.recs, r)
							}
							l.mu.Unlock()
						}
					default:
						if err := w.Flush(); err != nil {
							recordErr("shard %d Flush: %v", sid, err)
							return
						}
					}
				}
			}()
		}

		// Goroutine 5: WALDelay toggler (200µs <-> 0) + SealActiveSegment + Flush.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				if i%2 == 0 {
					w.SetWALDelay(200 * time.Microsecond)
				} else {
					w.SetWALDelay(0)
				}
				if i%7 == 0 {
					if err := w.SealActiveSegment(); err != nil {
						recordErr("SealActiveSegment: %v", err)
						return
					}
				}
				if i%5 == 0 {
					if err := w.Flush(); err != nil {
						recordErr("toggler Flush: %v", err)
						return
					}
				}
				time.Sleep(300 * time.Microsecond)
			}
		}()

		// Goroutines 6..7: Checkpoint & commit persisters.
		for g := 0; g < 2; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := sim.NewRand(0x2000 + uint64(g)*19)
				for !stop.Load() {
					sid := activeShards[rng.IntN(len(activeShards))]
					dur := w.ShardDurableLSN(sid)
					if dur > 2 {
						// Keep checkpoint at least 2 records behind durable so cursors have work.
						ckptTarget := dur - 2
						if g == 0 {
							if err := w.SetCheckpoint(sid, ckptTarget); err != nil {
								recordErr("SetCheckpoint(%d, %d): %v", sid, ckptTarget, err)
								return
							}
							coord.UpdateCheckpoint(sid, ckptTarget)
						} else {
							w.RecordCommittedLSN(sid, dur)
							if rng.IntN(2) == 0 {
								if err := w.PersistCommittedLSN(sid, dur); err != nil {
									recordErr("PersistCommittedLSN(%d, %d): %v", sid, dur, err)
									return
								}
							} else {
								if err := w.PersistCommittedAll(); err != nil {
									recordErr("PersistCommittedAll: %v", err)
									return
								}
							}
						}
					}
					time.Sleep(200 * time.Microsecond)
				}
			}()
		}

		// Goroutines 8..10: Replay cursors using NextWithin + concurrent Checkpoint() + Close().
		for g := 0; g < 3; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := sim.NewRand(0x3000 + uint64(g)*23)
				for !stop.Load() {
					sid := activeShards[rng.IntN(len(activeShards))]
					from := w.Checkpoint(sid)
					cursor, err := w.NewShardReplayCursor(sid, from, 0, wal.ReplayLimits{})
					if err != nil {
						recordErr("NewShardReplayCursor(%d): %v", sid, err)
						return
					}
					var prevLSN uint64
					steps := 0
					paused := false
					for steps < 16 {
						rec, err := cursor.NextWithin(context.Background(), func() bool {
							if !paused && steps > 0 && steps%3 == 0 {
								paused = true
								return true
							}
							return false
						})
						if errors.Is(err, wal.ErrReplayPaused) {
							// Exercise Checkpoint() while cursor pins segments!
							_ = w.Checkpoint(sid)
							_ = w.PersistedCommittedLSN(sid)
							continue
						}
						if errors.Is(err, io.EOF) {
							break
						}
						if err != nil {
							cursor.Close()
							recordErr("cursor(%d).NextWithin: %v", sid, err)
							return
						}
						if rec.ShardID != sid || rec.LSN <= prevLSN {
							cursor.Close()
							recordErr("cursor(%d) invalid record: sid=%d lsn=%d prev=%d", sid, rec.ShardID, rec.LSN, prevLSN)
							return
						}
						prevLSN = rec.LSN
						steps++
					}
					cursor.Close()
				}
			}()
		}

		// Goroutines 11..12: Coordinator reclaimers, pinners, and Forget/Unforget churn.
		for g := 0; g < 2; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := sim.NewRand(0x4000 + uint64(g)*29)
				for !stop.Load() {
					sid := activeShards[rng.IntN(len(activeShards))]
					dur := w.ShardDurableLSN(sid)
					var unpin func()
					if dur > 0 {
						pinAt := uint64(1)
						if dur > 4 {
							pinAt = dur - uint64(rng.IntN(4))
						}
						unpin = coord.PinShard(sid, pinAt)
					}
					if g == 1 {
						coord.ForgetShard(churnShard)
						if rng.IntN(2) == 0 {
							coord.UnforgetShard(churnShard)
						} else {
							coord.RegisterShard(churnShard)
						}
					}
					keep := int64(0)
					if rng.IntN(2) == 0 {
						keep = 8 << 10
					}
					if _, err := coord.Reclaim(keep); err != nil {
						if unpin != nil {
							unpin()
						}
						recordErr("coord.Reclaim(%d): %v", keep, err)
						return
					}
					if unpin != nil {
						unpin()
					}
					time.Sleep(300 * time.Microsecond)
				}
			}()
		}

		// Goroutine 13: Disk-space updater alternating vastly different volume sizes
		// (free <= total always) to expose any torn non-atomic DiskSpaceSnapshot read!
		wg.Add(1)
		go func() {
			defer wg.Done()
			volumes := [][2]uint64{
				{80 << 30, 100 << 30}, // large volume: 80 GiB free / 100 GiB total
				{500 << 20, 1 << 30},  // small volume: 500 MiB free / 1 GiB total
				{5 << 30, 100 << 30},  // full large volume: 5 GiB free / 100 GiB total
				{900 << 20, 1 << 30},  // healthy small volume: 900 MiB free / 1 GiB total
			}
			for i := 0; !stop.Load(); i++ {
				v := volumes[i%len(volumes)]
				coord.UpdateDiskSpace(v[0], v[1])
				v2 := volumes[(i+1)%len(volumes)]
				coord.UpdateDataDiskSpace(v2[0], v2[1])
			}
		}()

		// Goroutine 14: Disk-space snapshot reader asserting free <= total atomically!
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				free, total, _ := coord.DiskSpaceSnapshot()
				if free > total {
					recordErr("torn DiskSpaceSnapshot: free=%d > total=%d", free, total)
					return
				}
			}
		}()

		time.Sleep(250 * time.Millisecond)
		stop.Store(true)
		wg.Wait()

		firstMu.Lock()
		err = firstEr
		firstMu.Unlock()
		if err != nil {
			t.Fatalf("concurrent race stress failed: %v", err)
		}

		// Quiesce and verify exact replay parity for active shards 1..3!
		w.SetWALDelay(0)
		if err := w.Flush(); err != nil {
			t.Fatalf("post-quiesce Flush: %v", err)
		}
		for _, sid := range activeShards {
			logs[sid].mu.Lock()
			wantAll := slices.Clone(logs[sid].recs)
			logs[sid].mu.Unlock()
			if len(wantAll) == 0 {
				t.Fatalf("shard %d recorded 0 writes during stress", sid)
			}
			sort.Slice(wantAll, func(i, j int) bool { return wantAll[i].LSN < wantAll[j].LSN })

			if gotDur, wantDur := w.ShardDurableLSN(sid), wantAll[len(wantAll)-1].LSN; gotDur != wantDur {
				t.Fatalf("shard %d ShardDurableLSN=%d, want %d", sid, gotDur, wantDur)
			}
			if pc := w.PersistedCommittedLSN(sid); pc > w.ShardDurableLSN(sid) {
				t.Fatalf("shard %d PersistedCommittedLSN(%d) > ShardDurableLSN(%d)", sid, pc, w.ShardDurableLSN(sid))
			}

			ckpt := w.Checkpoint(sid)
			var wantFromCkpt []wal.Record
			for _, r := range wantAll {
				if r.LSN >= ckpt {
					wantFromCkpt = append(wantFromCkpt, r)
				}
			}
			var got []wal.Record
			if err := w.ReplayShard(sid, ckpt, func(r wal.Record) error {
				cp := r
				cp.Payload = bytes.Clone(r.Payload)
				got = append(got, cp)
				return nil
			}); err != nil {
				t.Fatalf("ReplayShard(%d, %d): %v", sid, ckpt, err)
			}
			if len(got) != len(wantFromCkpt) {
				t.Fatalf("shard %d replay parity from ckpt=%d: got %d records, want %d", sid, ckpt, len(got), len(wantFromCkpt))
			}
			for i := range wantFromCkpt {
				if got[i].LSN != wantFromCkpt[i].LSN ||
					got[i].Term != wantFromCkpt[i].Term ||
					got[i].Type != wantFromCkpt[i].Type ||
					got[i].PrefixHash != wantFromCkpt[i].PrefixHash ||
					!bytes.Equal(got[i].Payload, wantFromCkpt[i].Payload) {
					t.Fatalf("shard %d replay[%d] mismatch at LSN %d", sid, i, wantFromCkpt[i].LSN)
				}
			}
		}

		// Clean post-drain resource return gate.
		for _, sid := range []uint32{1, 2, 3, churnShard} {
			coord.RegisterShard(sid)
			nextLSN := w.ShardDurableLSN(sid) + 1
			if err := w.SetCheckpoint(sid, nextLSN); err != nil {
				t.Fatalf("drain SetCheckpoint(%d): %v", sid, err)
			}
			coord.ResetShardCheckpoint(sid, nextLSN)
		}
		if err := w.SealActiveSegment(); err != nil {
			t.Fatalf("drain SealActiveSegment: %v", err)
		}
		if _, err := coord.Reclaim(0); err != nil {
			t.Fatalf("drain Reclaim(0): %v", err)
		}
		st := w.Stats()
		if st.Segments != 1 || st.SealedSegments != 0 || st.ActiveSegments != 1 || st.PinnedSegments != 0 || st.PendingRecords != 0 || st.PendingBytes != 0 {
			t.Fatalf("post-drain stats unexpected: %+v", st)
		}
		if fs.Stats().OpenHandles != 1 {
			t.Fatalf("post-drain OpenHandles=%d, want 1", fs.Stats().OpenHandles)
		}
		if err := coord.Close(); err != nil {
			t.Fatalf("coord.Close: %v", err)
		}
		if fs.Stats().OpenHandles != 0 {
			t.Fatalf("post-Close OpenHandles=%d, want 0", fs.Stats().OpenHandles)
		}
	})

	t.Run("CloseWithActiveReplayCursorCallingCheckpointNoDeadlock", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			fs := sim.NewSimFS(sim.NewRand(uint64(0xDEAD00 + round)))
			clk := sys.NewRealClock()
			w, err := wal.Open(fs,
				wal.WithClock(clk),
				wal.WithLogger(quietLogger),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(4<<10),
			)
			if err != nil {
				t.Fatalf("round %d Open: %v", round, err)
			}
			for i := 1; i <= 10; i++ {
				if _, err := w.AppendSync(wal.Record{
					Type:    wal.RecSaveStep,
					ShardID: 1,
					Term:    1,
					Payload: bytes.Repeat([]byte("d"), 600),
				}); err != nil {
					t.Fatalf("round %d AppendSync %d: %v", round, i, err)
				}
			}
			if err := w.SetCheckpoint(1, 3); err != nil {
				t.Fatalf("round %d SetCheckpoint: %v", round, err)
			}

			cursor, err := w.NewShardReplayCursor(1, 1, 0, wal.ReplayLimits{})
			if err != nil {
				t.Fatalf("round %d NewShardReplayCursor: %v", round, err)
			}
			// Read one record so the cursor holds active segment pins + open handle.
			if _, err := cursor.Next(context.Background()); err != nil {
				cursor.Close()
				t.Fatalf("round %d cursor.Next: %v", round, err)
			}

			closeDone := make(chan error, 1)
			go func() {
				closeDone <- w.Close()
			}()

			// Wait briefly for Close() to enter closing state (waiting on activeReplays > 0).
			deadline := time.Now().Add(20 * time.Millisecond)
			for time.Now().Before(deadline) {
				if _, aErr := w.AppendSync(wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1}); errors.Is(aErr, wal.ErrWALClosed) {
					break
				}
				time.Sleep(200 * time.Microsecond)
			}

			// Calling w.Checkpoint(1) while holding an active ShardReplayCursor
			// concurrently with w.Close() MUST NOT deadlock!
			cursorDone := make(chan struct{})
			go func() {
				defer close(cursorDone)
				if ck := w.Checkpoint(1); ck != 3 {
					t.Errorf("round %d Checkpoint(1) = %d, want 3", round, ck)
				}
				_, _ = cursor.Next(context.Background())
				cursor.Close()
			}()

			select {
			case <-cursorDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("round %d DEADLOCK: ShardReplayCursor calling Checkpoint() blocked while Close() waited for activeReplays", round)
			}
			select {
			case err := <-closeDone:
				if err != nil {
					t.Fatalf("round %d Close: %v", round, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("round %d DEADLOCK: Close() did not return after cursor.Close()", round)
			}
			if fs.Stats().OpenHandles != 0 {
				t.Fatalf("round %d leaked OpenHandles=%d", round, fs.Stats().OpenHandles)
			}
		}
	})
}
