package shardconform_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	runcold "github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// allFactories returns all 7 engine backend factories across the 4 engines.
func allFactories() []Factory {
	return []Factory{
		{Name: "run", Kind: EngineRun, New: newRunHarness},
		{Name: "idem-mem", Kind: EngineIdem, New: newIdemMemHarness},
		{Name: "idem-pebble", Kind: EngineIdem, New: newIdemPebbleHarness},
		{Name: "kv-mem", Kind: EngineKV, New: newKVMemHarness},
		{Name: "kv-pebble", Kind: EngineKV, New: newKVPebbleHarness},
		{Name: "queue-mem", Kind: EngineQueue, New: newQueueMemHarness},
		{Name: "queue-pebble", Kind: EngineQueue, New: newQueuePebbleHarness},
	}
}

// faultErrorForClass returns the error that an injector returns for a fault
// class.  each one is an exported sentinel of the engine under test, so that
// errors.Is and Classify(err) see the same value that the engine returns.
func faultErrorForClass(kind EngineKind, class FaultClass) error {
	switch class {
	case FaultFatalStorage:
		if kind == EngineQueue {
			return fmt.Errorf("injected fatal queue error: %w", queueengine.ErrCorruptOp)
		}
		return fmt.Errorf("injected fatal storage error: %w", syscall.EIO)
	case FaultTransient:
		switch kind {
		case EngineQueue:
			return stqueue.ErrOverlayFull
		case EngineKV:
			return kvstore.ErrOverlayFull
		case EngineIdem:
			return cluster.ErrIdemOverlayFull
		default:
			return engine.ErrOverlayFull
		}
	case FaultCallerValidation:
		switch kind {
		case EngineQueue:
			return stqueue.ErrInvalidArg
		case EngineKV:
			return kvstore.ErrInvalidKey
		case EngineIdem:
			return statestore.ErrInvalidArg
		default:
			return record.ErrInvalidArg
		}
	default:
		return syscall.EIO
	}
}

// faultCounter is a concurrency-safe error injector supporting one-shot,
// counted, and sticky permanent (count < 0) errors.
type faultCounter struct {
	mu    sync.Mutex
	err   error
	count int // < 0 = sticky permanent, 0 = disarmed, > 0 = remaining shots
	hits  int
}

func (f *faultCounter) arm(err error, count int) {
	f.mu.Lock()
	f.err = err
	if count == 0 {
		f.err = nil
	}
	f.count = count
	f.hits = 0
	f.mu.Unlock()
}

func (f *faultCounter) clear() {
	f.mu.Lock()
	f.err = nil
	f.count = 0
	f.mu.Unlock()
}

func (f *faultCounter) Hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

func (f *faultCounter) next() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil || f.count == 0 {
		return nil
	}
	f.hits++
	if f.count > 0 {
		f.count--
	}
	return f.err
}

func noopFaultHandle() FaultHandle {
	return FaultHandle{
		Clear: func() {},
		Hits:  func() int { return 0 },
	}
}

// faultFileStore wraps *sim.SimFS to inject counted write/read/sync faults with
// exact hit tracking so every fault-injection cell can assert faultFired > 0.
type faultFileStore struct {
	base       *sim.SimFS
	writeFault faultCounter
	readFault  faultCounter
	syncFault  faultCounter
}

func newFaultFileStore(base *sim.SimFS) *faultFileStore {
	return &faultFileStore{base: base}
}

func (s *faultFileStore) InjectWriteError(err error, count int) {
	s.writeFault.arm(err, count)
}

func (s *faultFileStore) InjectReadError(err error, count int) {
	s.readFault.arm(err, count)
}

func (s *faultFileStore) InjectSyncError(err error, count int) {
	s.syncFault.arm(err, count)
}

func (s *faultFileStore) ClearFaults() {
	s.writeFault.clear()
	s.readFault.clear()
	s.syncFault.clear()
	s.base.ClearFaults()
}

func (s *faultFileStore) Open(name string) (sys.File, error) {
	f, err := s.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &faultFile{File: f, store: s}, nil
}

func (s *faultFileStore) Lock(name string) (io.Closer, error) {
	return s.base.Lock(name)
}

func (s *faultFileStore) Remove(name string) error {
	return s.base.Remove(name)
}

func (s *faultFileStore) Rename(oldName, newName string) error {
	return s.base.Rename(oldName, newName)
}

func (s *faultFileStore) List() ([]string, error) {
	return s.base.List()
}

func (s *faultFileStore) SyncDir() error {
	if err := s.syncFault.next(); err != nil {
		return err
	}
	return s.base.SyncDir()
}

type faultFile struct {
	sys.File
	store *faultFileStore
}

func (f *faultFile) Pread(p []byte, off int64) (int, error) {
	if err := f.store.readFault.next(); err != nil {
		return 0, err
	}
	return f.File.Pread(p, off)
}

func (f *faultFile) Pwrite(p []byte, off int64) (int, error) {
	if err := f.store.writeFault.next(); err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

func (f *faultFile) Truncate(size int64) error {
	if err := f.store.writeFault.next(); err != nil {
		return err
	}
	return f.File.Truncate(size)
}

func (f *faultFile) Fdatasync() error {
	if err := f.store.syncFault.next(); err != nil {
		return err
	}
	return f.File.Fdatasync()
}

var (
	_ sys.FileStore = (*faultFileStore)(nil)
	_ sys.Locker    = (*faultFileStore)(nil)
)

// =============================================================================
// 1. Run Engine Factory (record/engine.Engine)
// =============================================================================

type runHarness struct {
	t      *testing.T
	opts   HarnessOptions
	walFS  *faultFileStore
	coldFS *faultFileStore
	w      *wal.WAL
	coord  *wal.NodeWALCoordinator
	eng    *engine.Engine
	rep    atomic.Pointer[cluster.Replicator]
	closed bool

	acctID uuid.UUID
	fnID   uuid.UUID

	mu              sync.Mutex
	liveRuns        map[string]ulid.ULID
	clearTransient  func()
	transientActive atomic.Bool
	transientHits   atomic.Int64

	midMu          sync.Mutex
	midErr         error
	midFailAfter   int
	midCount       int
	midSeen        int
	midHits        int
	midAppliedLSNs []uint64
}

func newRunHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = sim.NewSimClock(time.Unix(1_760_000_000, 0))
	}
	if opts.ShardID == 0 {
		opts.ShardID = 1
	}
	h := &runHarness{
		t:        t,
		opts:     opts,
		walFS:    newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*31 + 1))),
		coldFS:   newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*31 + 2))),
		acctID:   uuid.NewSHA1(uuid.NameSpaceOID, []byte("shardconform-acct")),
		fnID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("shardconform-fn")),
		liveRuns: make(map[string]ulid.ULID),
	}
	require.NoError(t, h.open())
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func (h *runHarness) open() error {
	w, err := wal.Open(h.walFS,
		wal.WithClock(h.opts.Clock),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8192),
	)
	if err != nil {
		return err
	}
	coord := wal.NewNodeWALCoordinator(w, h.opts.Clock)
	eng, err := engine.New(
		engine.WithClock(h.opts.Clock),
		engine.WithShardID(h.opts.ShardID),
		engine.WithArenaBytes(4<<20),
		engine.WithNumSprigs(1),
		engine.WithMaxRuns(32),
		engine.WithOverlayMaxBytes(8<<10),
		engine.WithTombstoneTTL(time.Second),
		engine.WithColdStore(h.coldFS, runcold.WithSyncIO(true)),
		engine.WithSharedWAL(coord),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		_ = coord.Close()
		return err
	}
	if h.opts.CommitTracking {
		eng.EnableCommitTracking(true)
	}
	if h.opts.StartFenced {
		if _, _, _, err := eng.Fence(); err != nil {
			_ = eng.Close()
			_ = coord.Close()
			return err
		}
	}
	h.w = w
	h.coord = coord
	h.eng = eng
	h.closed = false
	return nil
}

func (h *runHarness) FactoryName() string    { return "run" }
func (h *runHarness) EngineKind() EngineKind { return EngineRun }
func (h *runHarness) Store() ShardStore      { return h.eng }
func (h *runHarness) FileSnapshot() cluster.FileSnapshotStore {
	return cluster.NewRunEngineSnapshot(h.eng)
}
func (h *runHarness) WAL() *wal.WAL                     { return h.w }
func (h *runHarness) WALCoord() *wal.NodeWALCoordinator { return h.coord }
func (h *runHarness) Clock() *sim.SimClock              { return h.opts.Clock }

func (h *runHarness) AttachReplicator(rep *cluster.Replicator) {
	h.rep.Store(rep)
}

func (h *runHarness) Watermarks() Watermarks {
	_, dur, staged, _ := h.eng.WALState()
	c := h.eng.CommittedLSN()
	a := h.eng.AppliedLSN()
	p := h.w.PersistedCommittedLSN(h.opts.ShardID)
	r := h.w.Checkpoint(h.opts.ShardID)
	f, hasF := h.coord.EffectiveSafeLSN(h.opts.ShardID)
	var q uint64
	var hasQ bool
	if rep := h.rep.Load(); rep != nil {
		q = rep.CommittedLSN()
		hasQ = true
	}
	k := h.eng.Runtime().CheckpointLSN()
	return Watermarks{
		S:    staged,
		D:    dur,
		Q:    q,
		C:    c,
		A:    a,
		P:    p,
		K:    k,
		R:    r,
		F:    f,
		HasQ: hasQ,
		HasK: true,
		HasF: hasF,
	}
}

func deterministicULID(domain, key string) ulid.ULID {
	sum := sha256.Sum256([]byte(domain + ":" + key))
	var id ulid.ULID
	// Timestamp in top 6 bytes: fixed epoch + low bits from hash so it is valid & deterministic.
	ts := uint64(1_760_000_000_000) + (binary.BigEndian.Uint64(sum[:8]) & 0xFFFFF)
	id[0] = byte(ts >> 40)
	id[1] = byte(ts >> 32)
	id[2] = byte(ts >> 24)
	id[3] = byte(ts >> 16)
	id[4] = byte(ts >> 8)
	id[5] = byte(ts)
	copy(id[6:], sum[8:18])
	return id
}

func (h *runHarness) runKey128(key string) record.Key128 {
	sum := sha256.Sum256([]byte("run-local-key:" + key))
	var k record.Key128
	copy(k[:], sum[:16])
	k[0] &= 0xFC
	return k
}

func (h *runHarness) Put(ctx context.Context, key, val string) error {
	_, err := h.PutWithOutcome(ctx, key, val)
	return err
}

func (h *runHarness) PutWithOutcome(ctx context.Context, key, val string) (PutOutcome, error) {
	id := deterministicULID("run", key)
	h.mu.Lock()
	h.liveRuns[key] = id
	h.mu.Unlock()
	sec, err := h.eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:           id,
			Body:         []byte(val),
			AuxVersion:   1,
			StartedAtSet: true,
			StartedAtMS:  h.opts.Clock.NowMS(),
		},
		Events: [][]byte{[]byte(`{"k":"conform"}`)},
		Keys: record.RecordKeys{
			LocalKeys: []record.Key128{h.runKey128(key)},
		},
	})
	if err != nil {
		if h.transientActive.Load() && (errors.Is(err, engine.ErrIndexFull) || errors.Is(err, engine.ErrOverlayFull)) {
			h.transientHits.Add(1)
		}
		return PutOutcome{}, err
	}
	if sec.Meta.ID != id {
		return PutOutcome{}, fmt.Errorf("run CreateRecord outcome ID mismatch: got %s want %s", sec.Meta.ID, id)
	}
	if string(sec.Meta.Body) != val {
		return PutOutcome{}, fmt.Errorf("run CreateRecord outcome body mismatch: got %q want %q", string(sec.Meta.Body), val)
	}
	return PutOutcome{
		Applied:  true,
		ValueLen: len(sec.Meta.Body),
		Summary:  fmt.Sprintf("runID=%s bodyLen=%d", sec.Meta.ID, len(sec.Meta.Body)),
	}, nil
}

func (h *runHarness) PutInvalid(ctx context.Context) (string, error) {
	// Exceeding the uint32 EventSize limit fails caller validation
	// (engine.ErrChunkTooLarge, ClassCallerValidation) strictly before WAL stage.
	const invalidKey = "invalid-before-stage"
	id := deterministicULID("run", invalidKey)
	_, err := h.eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:   id,
			Body: []byte("oversize-event-size"),
		},
		Events:    [][]byte{[]byte(`{}`)},
		EventSize: int(uint64(math.MaxUint32) + 1),
		Keys: record.RecordKeys{
			LocalKeys: []record.Key128{h.runKey128(invalidKey)},
		},
	})
	return invalidKey, err
}

func (h *runHarness) Read(ctx context.Context, key string) (string, bool, error) {
	id := deterministicULID("run", key)
	sec, err := h.eng.LoadSections(ctx, id, record.SectionMeta)
	if errors.Is(err, statestore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(sec.Meta.Body), true, nil
}

func (h *runHarness) AdvanceAndApply(_ context.Context, targetLSN uint64) error {
	if targetLSN > 0 {
		h.eng.SetCommittedLSN(targetLSN)
		if err := h.w.PersistCommittedLSN(h.opts.ShardID, targetLSN); err != nil {
			return err
		}
		if err := h.eng.ApplyReplicatedWithCommit(nil, targetLSN); err != nil {
			return err
		}
		// ApplyReplicatedWithCommit returns nil on a transient apply error and
		// leaves the retry to the background applier.  FlushPendingReplicated
		// below returns that error to the caller.
	}
	return h.eng.FlushPendingReplicated()
}

func (h *runHarness) Checkpoint(ctx context.Context) (uint64, error) {
	h.mu.Lock()
	ids := make([]ulid.ULID, 0, len(h.liveRuns))
	for _, id := range h.liveRuns {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		if err := h.eng.FlushRun(id); err != nil && !errors.Is(err, statestore.ErrNotFound) {
			return h.eng.Runtime().CheckpointLSN(), err
		}
	}
	return h.eng.Runtime().Checkpoint(ctx, true)
}

func (h *runHarness) Reclaim(ctx context.Context) error {
	if _, err := h.Checkpoint(ctx); err != nil {
		return err
	}
	return h.eng.ReclaimWALContext(ctx)
}

func (h *runHarness) UnhealthyError() (error, bool) {
	if health, ok := any(h.eng).(HealthCheckStore); ok {
		return health.UnhealthyError(), true
	}
	return nil, false
}

func (h *runHarness) PrepareForReadFault(ctx context.Context, key, val string) error {
	if err := h.Put(ctx, key, val); err != nil {
		return err
	}
	_, dur, _, _ := h.eng.WALState()
	if err := h.AdvanceAndApply(ctx, dur); err != nil {
		return err
	}
	return h.eng.FlushRun(deterministicULID("run", key))
}

func (h *runHarness) PrepareForApplyFault(ctx context.Context) (func(context.Context) (uint64, error), error) {
	var seq atomic.Uint64
	return func(callCtx context.Context) (uint64, error) {
		n := seq.Add(1)
		k := fmt.Sprintf("apply-fault-run-%d", n)
		v := fmt.Sprintf("val-%d", n)
		if err := h.Put(callCtx, k, v); err != nil {
			return 0, err
		}
		_, dur, _, _ := h.eng.WALState()
		return dur, h.AdvanceAndApply(callCtx, dur)
	}, nil
}

func (h *runHarness) PrepareMidBatchApply(ctx context.Context) (MidBatchSpec, error) {
	term, baseLSN, _, prevHash := h.eng.WALState()
	if term == 0 {
		term = 1
	}

	// Capture 3 valid wal.RecRunOp payloads from an ephemeral source engine so
	// the follower batch exercises real Run WAL decoding and slab mutations.
	var payloads [][]byte
	srcEng, err := engine.New(
		engine.WithClock(h.opts.Clock),
		engine.WithShardID(h.opts.ShardID),
		engine.WithArenaBytes(4<<20),
		engine.WithNumSprigs(1),
		engine.WithMaxRuns(16),
		engine.WithWALStore(sim.NewSimFS(sim.NewRand(h.opts.Seed*97+7)), wal.WithPerShardLSN(true)),
		engine.WithMutationObserver(func(rec wal.Record, waitWAL func() error) error {
			if err := waitWAL(); err != nil {
				return err
			}
			cp := make([]byte, len(rec.Payload))
			copy(cp, rec.Payload)
			payloads = append(payloads, cp)
			return nil
		}),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		return MidBatchSpec{}, err
	}
	defer func() { _ = srcEng.Close() }()

	recs := make([]wal.Record, 0, 3)
	effects := make([]MidBatchEffect, 0, 3)
	hash := prevHash
	lsn := baseLSN
	for i := 1; i <= 3; i++ {
		k := fmt.Sprintf("midbatch-run-%d", i)
		v := fmt.Sprintf("midbatch-val-%d", i)
		id := deterministicULID("run", k)
		_, cErr := srcEng.CreateRecord(ctx, record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:           id,
				Body:         []byte(v),
				AuxVersion:   1,
				StartedAtSet: true,
				StartedAtMS:  h.opts.Clock.NowMS(),
			},
			Events: [][]byte{[]byte(`{"k":"midbatch"}`)},
			Keys: record.RecordKeys{
				LocalKeys: []record.Key128{h.runKey128(k)},
			},
		})
		if cErr != nil {
			return MidBatchSpec{}, cErr
		}
		payload := payloads[len(payloads)-1]
		lsn++
		hash = wal.NextPrefixHash(hash, term, lsn, wal.RecRunOp, payload)
		recs = append(recs, wal.Record{
			Type:       wal.RecRunOp,
			ShardID:    h.opts.ShardID,
			Term:       term,
			LSN:        lsn,
			PrefixHash: hash,
			Payload:    payload,
		})
		effects = append(effects, MidBatchEffect{LSN: lsn, Key: k, Val: v})
	}
	return MidBatchSpec{Records: recs, Effects: effects}, nil
}

func (h *runHarness) InjectFault(path FaultPath, class FaultClass, count int) (FaultHandle, bool) {
	err := faultErrorForClass(EngineRun, class)
	switch path {
	case PathApply:
		switch class {
		case FaultFatalStorage:
			// Inject fatal disk I/O error into WAL write path.
			h.walFS.InjectWriteError(err, count)
			return FaultHandle{
				Clear: func() { h.walFS.ClearFaults() },
				Hits:  func() int { return h.walFS.writeFault.Hits() },
			}, true
		case FaultTransient:
			// Hold the apply loop paused and fill runOverlay to its byte cap
			// so subsequent primary writes genuinely return ErrOverlayFull
			// without halting the WAL.
			h.eng.Runtime().PauseAndDrainApply()
			ctx := context.Background()
			fillOverlay := func(prefix string, body []byte) {
				for i := 0; i < 64; i++ {
					fk := fmt.Sprintf("run-transient-%s-%d", prefix, i)
					id := deterministicULID("run-fill", fk)
					_, cErr := h.eng.CreateRecord(ctx, record.CreateRecordReq{
						ID: id,
						Meta: record.RecordMeta{
							ID:           id,
							Body:         body,
							AuxVersion:   1,
							StartedAtSet: true,
							StartedAtMS:  h.opts.Clock.NowMS(),
						},
						Events: [][]byte{[]byte(`{}`)},
						Keys: record.RecordKeys{
							LocalKeys: []record.Key128{h.runKey128(fk)},
						},
					})
					if cErr != nil {
						break
					}
				}
			}
			fillOverlay("big", bytes.Repeat([]byte("f"), 512))
			fillOverlay("small", []byte("f"))
			h.transientHits.Store(0)
			h.transientActive.Store(true)
			var once sync.Once
			clearFn := func() {
				once.Do(func() {
					h.transientActive.Store(false)
					h.mu.Lock()
					h.clearTransient = nil
					h.mu.Unlock()
					if h.closed || h.eng == nil {
						return
					}
					h.eng.Runtime().ResumeApply()
					_, dur, _, _ := h.eng.WALState()
					_ = h.AdvanceAndApply(context.Background(), dur)
				})
			}
			h.mu.Lock()
			h.clearTransient = clearFn
			h.mu.Unlock()
			return FaultHandle{
				Clear: clearFn,
				Hits:  func() int { return int(h.transientHits.Load()) },
			}, true
		case FaultCallerValidation:
			// PutInvalid already triggers genuine ErrChunkTooLarge before WAL
			// stage; never inject CallerValidation into raw walFS (which halts WAL).
			return noopFaultHandle(), false
		}
	case PathRead:
		// ColdStore Pread never halts the store, so all three error classes can be
		// injected cleanly and cleared without poisoning ColdStore.
		h.coldFS.InjectReadError(err, -1)
		return FaultHandle{
			Clear: func() { h.coldFS.ClearFaults() },
			Hits:  func() int { return h.coldFS.readFault.Hits() },
		}, true
	case PathCheckpoint:
		if class != FaultFatalStorage {
			// ColdStore Pwrite/Fdatasync errors permanently halt ColdStore;
			// do not inject Transient or CallerValidation into raw coldFS writes.
			return noopFaultHandle(), false
		}
		h.coldFS.InjectWriteError(err, count)
		h.coldFS.InjectSyncError(err, count)
		return FaultHandle{
			Clear: func() { h.coldFS.ClearFaults() },
			Hits:  func() int { return h.coldFS.writeFault.Hits() + h.coldFS.syncFault.Hits() },
		}, true
	case PathReclaim:
		if class != FaultFatalStorage {
			// Avoid permanently halting WAL/ColdStore for non-fatal classes.
			return noopFaultHandle(), false
		}
		h.coldFS.InjectWriteError(err, count)
		h.coldFS.InjectSyncError(err, count)
		h.walFS.InjectWriteError(err, count)
		h.walFS.InjectSyncError(err, count)
		return FaultHandle{
			Clear: func() {
				h.coldFS.ClearFaults()
				h.walFS.ClearFaults()
			},
			Hits: func() int {
				return h.coldFS.writeFault.Hits() + h.coldFS.syncFault.Hits() +
					h.walFS.writeFault.Hits() + h.walFS.syncFault.Hits()
			},
		}, true
	}
	return noopFaultHandle(), false
}

func (h *runHarness) ClearAllFaults() {
	h.mu.Lock()
	ct := h.clearTransient
	h.clearTransient = nil
	h.mu.Unlock()
	if ct != nil {
		ct()
	}
	h.walFS.ClearFaults()
	h.coldFS.ClearFaults()
	if h.eng != nil {
		h.eng.SetApplyHookForTest(nil)
	}
}

func (h *runHarness) SupportsMidBatchApplyFault() bool { return true }

func (h *runHarness) InjectMidBatchApplyFault(class FaultClass, failAfterRecords int, count int) FaultHandle {
	err := faultErrorForClass(EngineRun, class)
	h.midMu.Lock()
	h.midErr = err
	h.midFailAfter = failAfterRecords
	h.midCount = count
	h.midSeen = 0
	h.midHits = 0
	h.midMu.Unlock()

	h.eng.SetApplyHookForTest(func(rec wal.Record) error {
		h.midMu.Lock()
		defer h.midMu.Unlock()
		if h.midErr != nil && h.midSeen >= h.midFailAfter {
			if h.midCount < 0 || h.midHits < h.midCount {
				h.midHits++
				return h.midErr
			}
		}
		h.midSeen++
		h.midAppliedLSNs = append(h.midAppliedLSNs, rec.LSN)
		return nil
	})
	return FaultHandle{
		Clear: func() {
			h.midMu.Lock()
			h.midErr = nil
			h.midMu.Unlock()
		},
		Hits: func() int {
			h.midMu.Lock()
			defer h.midMu.Unlock()
			return h.midHits
		},
	}
}

func (h *runHarness) ResetMidBatchTracking() {
	h.midMu.Lock()
	h.midAppliedLSNs = nil
	h.midSeen = 0
	h.midMu.Unlock()
}

func (h *runHarness) MidBatchAppliedLSNs() []uint64 {
	h.midMu.Lock()
	defer h.midMu.Unlock()
	out := make([]uint64, len(h.midAppliedLSNs))
	copy(out, h.midAppliedLSNs)
	return out
}

func (h *runHarness) MidBatchOverlayEmpty() bool {
	return h.eng.StagedBytes() == 0
}

func (h *runHarness) Close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.eng != nil {
		if err := h.eng.Close(); err != nil {
			firstErr = err
		}
	}
	if h.coord != nil {
		if err := h.coord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (h *runHarness) Reopen(_ context.Context) error {
	if err := h.Close(); err != nil {
		return err
	}
	return h.open()
}

// =============================================================================
// 2 & 3. Idempotency Engine Factories (idem-mem and idem-pebble)
// =============================================================================

// faultVFS wraps a Pebble vfs.FS to inject SST read/write/sync errors for idem-pebble.
// Scoping fault injection to .sst files, arming persistent read faults until clearAll,
// and gating SST write faults on inForegroundFlush prevents background Pebble
// manifest/options/log/compaction goroutines from stealing faults and prevents
// internal Pebble retries from swallowing read faults.
type faultVFS struct {
	vfs.FS
	inForegroundFlush atomic.Bool
	writeFault        faultCounter
	readFault         faultCounter
	syncFault         faultCounter
}

func isPebbleSSTPath(name string) bool {
	return strings.HasSuffix(name, ".sst")
}

func newFaultVFS(base vfs.FS) *faultVFS {
	return &faultVFS{FS: base}
}

func (f *faultVFS) clearAll() {
	f.writeFault.clear()
	f.readFault.clear()
	f.syncFault.clear()
}

func (f *faultVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	isSST := isPebbleSSTPath(name)
	if isSST && f.inForegroundFlush.Load() {
		if err := f.writeFault.next(); err != nil {
			return nil, err
		}
	}
	file, err := f.FS.Create(name, category)
	if err != nil {
		return nil, err
	}
	return &faultVFSFile{File: file, parent: f, isSST: isSST}, nil
}

func (f *faultVFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	isSST := isPebbleSSTPath(name)
	if isSST {
		if err := f.readFault.next(); err != nil {
			return nil, err
		}
	}
	file, err := f.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	return &faultVFSFile{File: file, parent: f, isSST: isSST}, nil
}

func (f *faultVFS) OpenReadWrite(name string, category vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	isSST := isPebbleSSTPath(name)
	if isSST && f.inForegroundFlush.Load() {
		if err := f.writeFault.next(); err != nil {
			return nil, err
		}
	}
	file, err := f.FS.OpenReadWrite(name, category, opts...)
	if err != nil {
		return nil, err
	}
	return &faultVFSFile{File: file, parent: f, isSST: isSST}, nil
}

func (f *faultVFS) OpenDir(name string) (vfs.File, error) {
	file, err := f.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &faultVFSFile{File: file, parent: f, isSST: false}, nil
}

type faultVFSFile struct {
	vfs.File
	parent *faultVFS
	isSST  bool
}

func (f *faultVFSFile) Read(p []byte) (int, error) {
	if f.isSST {
		if err := f.parent.readFault.next(); err != nil {
			return 0, err
		}
	}
	return f.File.Read(p)
}

func (f *faultVFSFile) ReadAt(p []byte, off int64) (int, error) {
	if f.isSST {
		if err := f.parent.readFault.next(); err != nil {
			return 0, err
		}
	}
	return f.File.ReadAt(p, off)
}

func (f *faultVFSFile) Write(p []byte) (int, error) {
	if f.isSST && f.parent.inForegroundFlush.Load() {
		if err := f.parent.writeFault.next(); err != nil {
			return 0, err
		}
	}
	return f.File.Write(p)
}

func (f *faultVFSFile) WriteAt(p []byte, off int64) (int, error) {
	if f.isSST && f.parent.inForegroundFlush.Load() {
		if err := f.parent.writeFault.next(); err != nil {
			return 0, err
		}
	}
	return f.File.WriteAt(p, off)
}

func (f *faultVFSFile) Sync() error {
	if f.isSST && f.parent.inForegroundFlush.Load() {
		if err := f.parent.syncFault.next(); err != nil {
			return err
		}
	}
	return f.File.Sync()
}

func (f *faultVFSFile) SyncData() error {
	if f.isSST && f.parent.inForegroundFlush.Load() {
		if err := f.parent.syncFault.next(); err != nil {
			return err
		}
	}
	return f.File.SyncData()
}

type idemHarness struct {
	t         *testing.T
	name      string
	usePebble bool
	opts      HarnessOptions
	walFS     *faultFileStore
	snapFS    *faultFileStore
	pebbleFS  *faultVFS
	pebbleDir string
	w         *wal.WAL
	coord     *wal.NodeWALCoordinator
	store     *cluster.IdemStore
	rep       atomic.Pointer[cluster.Replicator]
	closed    bool

	mu              sync.Mutex
	clearTransient  func()
	transientActive atomic.Bool
	transientHits   atomic.Int64
}

func newIdemMemHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newIdemHarness(t, opts, false)
}

func newIdemPebbleHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newIdemHarness(t, opts, true)
}

func newIdemHarness(t *testing.T, opts HarnessOptions, usePebble bool) ShardHarness {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = sim.NewSimClock(time.Unix(1_760_000_000, 0))
	}
	if opts.ShardID == 0 {
		opts.ShardID = 2
	}
	name := "idem-mem"
	if usePebble {
		name = "idem-pebble"
	}
	h := &idemHarness{
		t:         t,
		name:      name,
		usePebble: usePebble,
		opts:      opts,
		walFS:     newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*37 + 1))),
		snapFS:    newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*37 + 2))),
	}
	if usePebble {
		h.pebbleFS = newFaultVFS(vfs.NewCrashableMem())
		h.pebbleDir = fmt.Sprintf("idem-pebble-%d-%d", opts.ShardID, opts.Seed)
	}
	require.NoError(t, h.open())
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func (h *idemHarness) open() error {
	w, err := wal.Open(h.walFS,
		wal.WithClock(h.opts.Clock),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8192),
	)
	if err != nil {
		return err
	}
	coord := wal.NewNodeWALCoordinator(w, h.opts.Clock)
	cfg := cluster.IdemStoreConfig{
		ShardID:        h.opts.ShardID,
		Clock:          h.opts.Clock,
		WALCoord:       coord,
		DefaultTTL:     24 * time.Hour,
		CommitTracking: h.opts.CommitTracking,
		StartFenced:    h.opts.StartFenced,
	}
	if h.usePebble {
		cfg.PebbleDir = h.pebbleDir
		cfg.PebbleFS = h.pebbleFS
		cfg.PebbleCacheBytes = 4 << 10 // tiny cache so SST reads hit faultVFS after flush+reopen
		cfg.PebbleMemTableBytes = 512 << 10
		cfg.PebbleOverlayMaxItems = 16
		cfg.PebbleHardOverlayMaxItems = 24
	} else {
		cfg.SnapFS = h.snapFS
	}
	store, err := cluster.NewIdemStore(cfg)
	if err != nil {
		_ = coord.Close()
		return err
	}
	h.w = w
	h.coord = coord
	h.store = store
	h.closed = false
	return nil
}

func (h *idemHarness) FactoryName() string                     { return h.name }
func (h *idemHarness) EngineKind() EngineKind                  { return EngineIdem }
func (h *idemHarness) Store() ShardStore                       { return h.store }
func (h *idemHarness) FileSnapshot() cluster.FileSnapshotStore { return h.store.FileSnapshotStore() }
func (h *idemHarness) WAL() *wal.WAL                           { return h.w }
func (h *idemHarness) WALCoord() *wal.NodeWALCoordinator       { return h.coord }
func (h *idemHarness) Clock() *sim.SimClock                    { return h.opts.Clock }

func (h *idemHarness) AttachReplicator(rep *cluster.Replicator) {
	h.rep.Store(rep)
}

func (h *idemHarness) Watermarks() Watermarks {
	_, dur, staged, _ := h.store.WALState()
	c := h.store.CommittedLSN()
	a := h.store.AppliedLSN()
	p := h.w.PersistedCommittedLSN(h.opts.ShardID)
	r := h.w.Checkpoint(h.opts.ShardID)
	f, hasF := h.coord.EffectiveSafeLSN(h.opts.ShardID)
	var q uint64
	var hasQ bool
	if rep := h.rep.Load(); rep != nil {
		q = rep.CommittedLSN()
		hasQ = true
	}
	return Watermarks{
		S:    staged,
		D:    dur,
		Q:    q,
		C:    c,
		A:    a,
		P:    p,
		R:    r,
		F:    f,
		HasQ: hasQ,
		HasK: false,
		HasF: hasF,
	}
}

var idemValRegistry sync.Map // map[ulid.ULID]string shared across replicas for deterministic value decoding

func (h *idemHarness) idForVal(val string) ulid.ULID {
	id := deterministicULID("idem-val", val)
	idemValRegistry.Store(id, val)
	return id
}

func (h *idemHarness) Put(ctx context.Context, key, val string) error {
	_, err := h.PutWithOutcome(ctx, key, val)
	return err
}

func (h *idemHarness) PutWithOutcome(ctx context.Context, key, val string) (PutOutcome, error) {
	runID := h.idForVal(val)
	gotID, st, err := h.store.Claim(ctx, "acct-conform", key, runID, 12*time.Hour)
	if err != nil {
		if h.transientActive.Load() && errors.Is(err, cluster.ErrIdemOverlayFull) {
			h.transientHits.Add(1)
		}
		return PutOutcome{}, err
	}
	if st != cluster.IdemClaimCreated {
		return PutOutcome{}, fmt.Errorf("idem Claim(%q) unexpected status %v (want Created)", key, st)
	}
	if gotID != runID {
		return PutOutcome{}, fmt.Errorf("idem Claim(%q) outcome runID mismatch: got %s want %s", key, gotID, runID)
	}
	return PutOutcome{
		Applied:  true,
		ValueLen: len(val),
		Summary:  fmt.Sprintf("status=%v runID=%s", st, gotID),
	}, nil
}

func (h *idemHarness) PutInvalid(ctx context.Context) (string, error) {
	const invalidKey = "invalid-before-stage"
	_, _, err := h.store.Claim(ctx, "acct-conform", invalidKey, ulid.ULID{}, time.Hour)
	return invalidKey, err
}

func (h *idemHarness) Read(ctx context.Context, key string) (string, bool, error) {
	id, st, err := h.store.LookupContext(ctx, "acct-conform", key)
	if err != nil {
		return "", false, err
	}
	if st != cluster.IdemClaimExists {
		return "", false, nil
	}
	if val, ok := idemValRegistry.Load(id); ok {
		return val.(string), true, nil
	}
	return id.String(), true, nil
}

func (h *idemHarness) AdvanceAndApply(_ context.Context, targetLSN uint64) error {
	if targetLSN > 0 {
		h.store.SetCommittedLSN(targetLSN)
		if err := h.w.PersistCommittedLSN(h.opts.ShardID, targetLSN); err != nil {
			return err
		}
	}
	return h.store.FlushPendingReplicated()
}

func (h *idemHarness) Checkpoint(ctx context.Context) (uint64, error) {
	if h.usePebble {
		h.pebbleFS.inForegroundFlush.Store(true)
		defer h.pebbleFS.inForegroundFlush.Store(false)
		if err := h.store.PersistCommitted(); err != nil {
			return 0, err
		}
		return h.store.CommittedLSN(), nil
	}
	if err := h.store.ReclaimWALContext(ctx); err != nil {
		return 0, err
	}
	return h.store.CommittedLSN(), nil
}

func (h *idemHarness) Reclaim(ctx context.Context) error {
	if h.usePebble {
		h.pebbleFS.inForegroundFlush.Store(true)
		defer h.pebbleFS.inForegroundFlush.Store(false)
	}
	return h.store.ReclaimWALContext(ctx)
}

func (h *idemHarness) UnhealthyError() (error, bool) {
	if health, ok := any(h.store).(HealthCheckStore); ok {
		return health.UnhealthyError(), true
	}
	return nil, false
}

func (h *idemHarness) PrepareForApplyFault(_ context.Context) (func(context.Context) (uint64, error), error) {
	var seq atomic.Uint64
	return func(callCtx context.Context) (uint64, error) {
		n := seq.Add(1)
		k := fmt.Sprintf("apply-fault-idem-%d", n)
		v := fmt.Sprintf("val-%d", n)
		if err := h.Put(callCtx, k, v); err != nil {
			return 0, err
		}
		_, dur, _, _ := h.store.WALState()
		return dur, h.AdvanceAndApply(callCtx, dur)
	}, nil
}

func (h *idemHarness) PrepareMidBatchApply(_ context.Context) (MidBatchSpec, error) {
	return MidBatchSpec{}, nil
}

func (h *idemHarness) PrepareForReadFault(ctx context.Context, key, val string) error {
	if err := h.Put(ctx, key, val); err != nil {
		return err
	}
	_, dur, _, _ := h.store.WALState()
	if err := h.AdvanceAndApply(ctx, dur); err != nil {
		return err
	}
	if h.usePebble {
		// Flush to an SST and reopen so Pebble block cache is cold and LookupContext
		// reads from pebbleFS.
		if err := h.store.ReclaimWALContext(ctx); err != nil {
			return err
		}
		if err := h.Reopen(ctx); err != nil {
			return err
		}
		h.store.Unfence(1)
	}
	return nil
}

func (h *idemHarness) InjectFault(path FaultPath, class FaultClass, count int) (FaultHandle, bool) {
	err := faultErrorForClass(EngineIdem, class)
	if h.usePebble {
		switch path {
		case PathApply:
			switch class {
			case FaultFatalStorage:
				h.walFS.InjectWriteError(err, count)
				return FaultHandle{
					Clear: func() { h.walFS.ClearFaults() },
					Hits:  func() int { return h.walFS.writeFault.Hits() },
				}, true
			case FaultTransient:
				// stall background Pebble overlay flushing by locking reclaimMu
				// (simulating a stalled Pebble flush) and fill the overlay to
				// PebbleHardOverlayMaxItems (24 > PebbleOverlayMaxItems=16) so
				// foreground Claims deterministically hit cluster.ErrIdemOverlayFull
				// without halting the WAL.
				if pErr := h.store.PersistCommitted(); pErr != nil {
					h.t.Fatalf("idem-pebble persist before transient fill: %v", pErr)
				}
				stallAcquired := make(chan struct{})
				releaseStall := make(chan struct{})
				stallDone := make(chan struct{})
				go func() {
					defer close(stallDone)
					_ = h.store.Runtime().WithReclaim(func() error {
						close(stallAcquired)
						<-releaseStall
						return nil
					})
				}()
				<-stallAcquired

				ctx := context.Background()
				for i := 0; i < 64; i++ {
					pErr := h.Put(ctx, fmt.Sprintf("idem-transient-fill-%d", i), "fill")
					if errors.Is(pErr, cluster.ErrIdemOverlayFull) || pErr != nil {
						break
					}
				}
				h.transientHits.Store(0)
				h.transientActive.Store(true)
				var once sync.Once
				clearFn := func() {
					once.Do(func() {
						h.transientActive.Store(false)
						close(releaseStall)
						<-stallDone
						h.mu.Lock()
						h.clearTransient = nil
						h.mu.Unlock()
						if h.closed || h.store == nil {
							return
						}
						_ = h.store.PersistCommitted()
					})
				}
				h.mu.Lock()
				h.clearTransient = clearFn
				h.mu.Unlock()
				return FaultHandle{
					Clear: clearFn,
					Hits:  func() int { return int(h.transientHits.Load()) },
				}, true
			case FaultCallerValidation:
				// PutInvalid already exercises genuine Claim(zero runID) -> ErrInvalidArg;
				// never inject CallerValidation into raw walFS.
				return noopFaultHandle(), false
			}
		case PathRead:
			// Arm a persistent SST read fault until clearFault() so background
			// Pebble goroutines cannot steal 1-shot faults and retries cannot swallow them.
			h.pebbleFS.readFault.arm(err, -1)
			return FaultHandle{
				Clear: func() { h.pebbleFS.clearAll() },
				Hits:  func() int { return h.pebbleFS.readFault.Hits() },
			}, true
		case PathCheckpoint:
			if class != FaultFatalStorage {
				// Avoid permanently halting WAL or poisoning Pebble DB for non-fatal classes.
				return noopFaultHandle(), false
			}
			// Inject on WAL commit persistence plus a foreground-flush-gated SST
			// write fault. Pebble's DB.Flush() retries flush1() indefinitely until
			// an attempt succeeds (reporting each failure via EventListener.BackgroundError
			// and FlushEnd), so gating the SST fault on inForegroundFlush prevents
			// background Pebble goroutines from stealing it while letting DB.Flush()
			// return once BackgroundError/FlushEnd has fired.
			h.walFS.InjectWriteError(err, count)
			h.walFS.InjectSyncError(err, count)
			h.pebbleFS.writeFault.arm(err, 1)
			return FaultHandle{
				Clear: func() {
					h.pebbleFS.clearAll()
					h.walFS.ClearFaults()
				},
				Hits: func() int {
					return h.pebbleFS.writeFault.Hits() + h.walFS.writeFault.Hits() + h.walFS.syncFault.Hits()
				},
			}, true
		case PathReclaim:
			if class != FaultFatalStorage {
				return noopFaultHandle(), false
			}
			h.walFS.InjectWriteError(err, count)
			h.walFS.InjectSyncError(err, count)
			h.pebbleFS.writeFault.arm(err, 1)
			return FaultHandle{
				Clear: func() {
					h.pebbleFS.clearAll()
					h.walFS.ClearFaults()
				},
				Hits: func() int {
					return h.pebbleFS.writeFault.Hits() + h.walFS.writeFault.Hits() + h.walFS.syncFault.Hits()
				},
			}, true
		}
	} else {
		switch path {
		case PathApply:
			if class != FaultFatalStorage {
				// idem-mem has no non-WAL apply storage layer; never inject
				// Transient or CallerValidation into raw walFS (which halts WAL).
				return noopFaultHandle(), false
			}
			h.walFS.InjectWriteError(err, count)
			return FaultHandle{
				Clear: func() { h.walFS.ClearFaults() },
				Hits:  func() int { return h.walFS.writeFault.Hits() },
			}, true
		case PathRead:
			// In-memory map read has no external storage layer; fault injection on
			// read only applies to validation/control paths.
			return noopFaultHandle(), false
		case PathCheckpoint:
			if class == FaultFatalStorage {
				h.snapFS.InjectWriteError(err, count)
				h.snapFS.InjectSyncError(err, count)
				return FaultHandle{
					Clear: func() { h.snapFS.ClearFaults() },
					Hits:  func() int { return h.snapFS.writeFault.Hits() + h.snapFS.syncFault.Hits() },
				}, true
			}
			// snapFS write errors fail stageDiskSnapshotLocked cleanly without
			// halting WAL or IdemStore, so recovery succeeds after ClearFaults.
			h.snapFS.InjectWriteError(err, -1)
			return FaultHandle{
				Clear: func() { h.snapFS.ClearFaults() },
				Hits:  func() int { return h.snapFS.writeFault.Hits() },
			}, true
		case PathReclaim:
			if class == FaultFatalStorage {
				h.snapFS.InjectWriteError(err, count)
				h.snapFS.InjectSyncError(err, count)
				h.walFS.InjectSyncError(err, count)
				return FaultHandle{
					Clear: func() {
						h.snapFS.ClearFaults()
						h.walFS.ClearFaults()
					},
					Hits: func() int {
						return h.snapFS.writeFault.Hits() + h.snapFS.syncFault.Hits() + h.walFS.syncFault.Hits()
					},
				}, true
			}
			// Only inject into non-halting snapFS (never walFS) for non-fatal classes.
			h.snapFS.InjectWriteError(err, -1)
			return FaultHandle{
				Clear: func() { h.snapFS.ClearFaults() },
				Hits:  func() int { return h.snapFS.writeFault.Hits() },
			}, true
		}
	}
	return noopFaultHandle(), false
}

func (h *idemHarness) ClearAllFaults() {
	h.mu.Lock()
	ct := h.clearTransient
	h.clearTransient = nil
	h.mu.Unlock()
	if ct != nil {
		ct()
	}
	h.walFS.ClearFaults()
	h.snapFS.ClearFaults()
	if h.pebbleFS != nil {
		h.pebbleFS.clearAll()
	}
}

func (h *idemHarness) SetApplyHook(fn func()) {
	if fn == nil {
		sim.SetPointHook(nil)
		return
	}
	sim.SetPointHook(func(point string) {
		if point == "shard.apply.before_step" {
			fn()
		}
	})
}

func (h *idemHarness) SupportsMidBatchApplyFault() bool { return false }
func (h *idemHarness) InjectMidBatchApplyFault(_ FaultClass, _ int, _ int) FaultHandle {
	return noopFaultHandle()
}
func (h *idemHarness) ResetMidBatchTracking()        {}
func (h *idemHarness) MidBatchAppliedLSNs() []uint64 { return nil }

// MidBatchOverlayEmpty reports whether every overlay claim of idem-pebble is
// in Pebble.  idem-mem keeps all claims in memory and has no overlay.
func (h *idemHarness) MidBatchOverlayEmpty() bool {
	if !h.usePebble {
		return true
	}
	return h.store.HealthStats().OverlayItems == 0
}

func (h *idemHarness) Close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.store != nil {
		if err := h.store.Close(); err != nil {
			firstErr = err
		}
	}
	if h.coord != nil {
		if err := h.coord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (h *idemHarness) Reopen(_ context.Context) error {
	if err := h.Close(); err != nil {
		return err
	}
	return h.open()
}

// =============================================================================
// 4 & 5. KV Engine Factories (kv-mem and kv-pebble)
// =============================================================================

type faultKVController struct {
	applyFault faultCounter
	readFault  faultCounter
	flushFault faultCounter

	// flushedK tracks the real durable checkpoint LSN returned by the backing
	// kvengine.Engine's Open / CommitInstall / Flush — never derived from or
	// clamped to AppliedLSN.
	flushedK atomic.Uint64

	mu              sync.Mutex
	midBatchErr     error
	midBatchAfter   int
	midBatchRem     int
	midBatchApplied int
	midBatchHits    int

	appliedMu   sync.Mutex
	appliedLSNs []uint64

	// applyHook runs after the engine applies a record and before KVShard
	// publishes the applied LSN.
	applyHook atomic.Pointer[func()]
}

func (c *faultKVController) clearAll() {
	c.applyFault.clear()
	c.readFault.clear()
	c.flushFault.clear()
	c.mu.Lock()
	c.midBatchErr = nil
	c.midBatchAfter = 0
	c.midBatchRem = 0
	c.midBatchApplied = 0
	c.mu.Unlock()
}

func (c *faultKVController) armMidBatch(err error, failAfter, count int) {
	c.mu.Lock()
	c.midBatchErr = err
	c.midBatchAfter = failAfter
	c.midBatchRem = count
	c.midBatchApplied = 0
	c.midBatchHits = 0
	c.mu.Unlock()
}

func (c *faultKVController) midHits() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.midBatchHits
}

func (c *faultKVController) resetAppliedTracking() {
	c.appliedMu.Lock()
	c.appliedLSNs = nil
	c.appliedMu.Unlock()
}

func (c *faultKVController) recordAppliedLSN(lsn uint64) {
	c.appliedMu.Lock()
	c.appliedLSNs = append(c.appliedLSNs, lsn)
	c.appliedMu.Unlock()
}

func (c *faultKVController) snapshotAppliedLSNs() []uint64 {
	c.appliedMu.Lock()
	defer c.appliedMu.Unlock()
	out := make([]uint64, len(c.appliedLSNs))
	copy(out, c.appliedLSNs)
	return out
}

type faultKVEngine struct {
	inner kvengine.Engine
	ctrl  *faultKVController
}

func (e *faultKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	// Mid-batch partial apply injection: fail after failAfter calls to Apply.
	e.ctrl.mu.Lock()
	if e.ctrl.midBatchErr != nil && e.ctrl.midBatchRem != 0 {
		if e.ctrl.midBatchApplied >= e.ctrl.midBatchAfter {
			err := e.ctrl.midBatchErr
			e.ctrl.midBatchHits++
			if e.ctrl.midBatchRem > 0 {
				e.ctrl.midBatchRem--
			}
			e.ctrl.mu.Unlock()
			return err
		}
		e.ctrl.midBatchApplied++
	}
	e.ctrl.mu.Unlock()

	if err := e.ctrl.applyFault.next(); err != nil {
		return err
	}
	if err := e.inner.Apply(muts, lsn); err != nil {
		return err
	}
	e.ctrl.recordAppliedLSN(lsn)
	if fn := e.ctrl.applyHook.Load(); fn != nil {
		(*fn)()
	}
	return nil
}

func (e *faultKVEngine) AppliedLSN() uint64 { return e.inner.AppliedLSN() }

func (e *faultKVEngine) Flush() (uint64, error) {
	if err := e.ctrl.flushFault.next(); err != nil {
		return 0, err
	}
	flushedLSN, err := e.inner.Flush()
	if err == nil {
		e.ctrl.flushedK.Store(flushedLSN)
	}
	return flushedLSN, err
}

func (e *faultKVEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	if err := e.ctrl.readFault.next(); err != nil {
		return kvstore.Meta{}, false, err
	}
	return e.inner.GetMeta(k)
}

func (e *faultKVEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	if err := e.ctrl.readFault.next(); err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	return e.inner.Get(k)
}

func (e *faultKVEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	if err := e.ctrl.readFault.next(); err != nil {
		return 0, 0, false, err
	}
	return e.inner.GetListItemSeq(k, itemID)
}

func (e *faultKVEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	if err := e.ctrl.readFault.next(); err != nil {
		return err
	}
	return e.inner.ScanListItems(k, minSeq, maxSeq, fn)
}

func (e *faultKVEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	if err := e.ctrl.readFault.next(); err != nil {
		return nil, err
	}
	return e.inner.ScanMeta(cursor, limit, fn)
}

func (e *faultKVEngine) Close() error { return e.inner.Close() }

type faultKVSnapshotEngine struct {
	inner cluster.KVSnapshotEngine
	ctrl  *faultKVController
}

func (b *faultKVSnapshotEngine) unwrap(eng kvengine.Engine) kvengine.Engine {
	if fe, ok := eng.(*faultKVEngine); ok {
		return fe.inner
	}
	return eng
}

func (b *faultKVSnapshotEngine) EngineTag() string { return b.inner.EngineTag() }
func (b *faultKVSnapshotEngine) Open() (kvengine.Engine, error) {
	eng, err := b.inner.Open()
	if err != nil {
		return nil, err
	}
	// On Open (before WAL replay), eng.AppliedLSN() is the real durable
	// checkpoint/flushed LSN persisted in the engine backend.
	b.ctrl.flushedK.Store(eng.AppliedLSN())
	return &faultKVEngine{inner: eng, ctrl: b.ctrl}, nil
}
func (b *faultKVSnapshotEngine) HasInstallMarker() (bool, error) { return b.inner.HasInstallMarker() }
func (b *faultKVSnapshotEngine) WriteInstallMarker() error       { return b.inner.WriteInstallMarker() }
func (b *faultKVSnapshotEngine) RemoveInstallMarker() error      { return b.inner.RemoveInstallMarker() }
func (b *faultKVSnapshotEngine) HasLocalData() (bool, error)     { return b.inner.HasLocalData() }
func (b *faultKVSnapshotEngine) WipeLocal() error                { return b.inner.WipeLocal() }
func (b *faultKVSnapshotEngine) Quarantine(lsn uint64, now time.Time, level slog.Level, attrs ...any) error {
	return b.inner.Quarantine(lsn, now, level, attrs...)
}
func (b *faultKVSnapshotEngine) PinSnapshotWithHandle(eng kvengine.Engine, minSnapLSN uint64) (uint64, uint64, []cluster.SnapshotFile, func(), error) {
	return b.inner.PinSnapshotWithHandle(b.unwrap(eng), minSnapLSN)
}
func (b *faultKVSnapshotEngine) ReadSnapshotChunkForPin(pinID uint64, family cluster.SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	return b.inner.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
}
func (b *faultKVSnapshotEngine) WipeForInstall() error { return b.inner.WipeForInstall() }
func (b *faultKVSnapshotEngine) WriteSnapshotChunk(family cluster.SnapshotFileFamily, name string, off int64, data []byte) error {
	return b.inner.WriteSnapshotChunk(family, name, off, data)
}
func (b *faultKVSnapshotEngine) FinalizeSnapshotFile(family cluster.SnapshotFileFamily, name string, expectedChecksum uint32) error {
	return b.inner.FinalizeSnapshotFile(family, name, expectedChecksum)
}
func (b *faultKVSnapshotEngine) CommitInstall(snapLSN uint64) (kvengine.Engine, error) {
	eng, err := b.inner.CommitInstall(snapLSN)
	if err != nil {
		return nil, err
	}
	b.ctrl.flushedK.Store(eng.AppliedLSN())
	return &faultKVEngine{inner: eng, ctrl: b.ctrl}, nil
}
func (b *faultKVSnapshotEngine) AbortInstall() { b.inner.AbortInstall() }
func (b *faultKVSnapshotEngine) Close() error  { return b.inner.Close() }

type kvHarness struct {
	t         *testing.T
	name      string
	usePebble bool
	opts      HarnessOptions
	walFS     *sim.SimFS
	snapFS    *sim.SimFS
	pebbleFS  vfs.FS
	pebbleDir string
	ctrl      *faultKVController
	w         *wal.WAL
	coord     *wal.NodeWALCoordinator
	sh        *cluster.KVShard
	rep       atomic.Pointer[cluster.Replicator]
	closed    bool
}

func newKVMemHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newKVHarness(t, opts, false)
}

func newKVPebbleHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newKVHarness(t, opts, true)
}

func newKVHarness(t *testing.T, opts HarnessOptions, usePebble bool) ShardHarness {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = sim.NewSimClock(time.Unix(1_760_000_000, 0))
	}
	if opts.ShardID == 0 {
		opts.ShardID = 3
	}
	name := "kv-mem"
	if usePebble {
		name = "kv-pebble"
	}
	h := &kvHarness{
		t:         t,
		name:      name,
		usePebble: usePebble,
		opts:      opts,
		walFS:     sim.NewSimFS(sim.NewRand(opts.Seed*41 + 1)),
		snapFS:    sim.NewSimFS(sim.NewRand(opts.Seed*41 + 2)),
		ctrl:      &faultKVController{},
	}
	if usePebble {
		h.pebbleFS = vfs.NewCrashableMem()
		h.pebbleDir = fmt.Sprintf("kv-pebble-%d-%d", opts.ShardID, opts.Seed)
	}
	require.NoError(t, h.open())
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func (h *kvHarness) open() error {
	w, err := wal.Open(h.walFS,
		wal.WithClock(h.opts.Clock),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8192),
	)
	if err != nil {
		return err
	}
	coord := wal.NewNodeWALCoordinator(w, h.opts.Clock)

	var inner cluster.KVSnapshotEngine
	if h.usePebble {
		p, err := cluster.NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           h.pebbleDir,
			FS:            h.pebbleFS,
			MemTableBytes: 256 << 10,
		})
		if err != nil {
			_ = coord.Close()
			return err
		}
		inner = p
	} else {
		inner = cluster.NewMemKVSnapshotterWithFS(nil, h.snapFS)
	}

	sh, err := cluster.OpenKVShard(cluster.KVShardConfig{
		ShardID:          h.opts.ShardID,
		Clock:            h.opts.Clock,
		WALCoord:         coord,
		Backend:          &faultKVSnapshotEngine{inner: inner, ctrl: h.ctrl},
		StartFenced:      h.opts.StartFenced,
		CommitTracking:   h.opts.CommitTracking,
		DeferEngineApply: true,
		ApplyBatchBytes:  1, // Forces per-LSN Apply calls so mid-batch fault injection is exact.
	})
	if err != nil {
		_ = coord.Close()
		return err
	}
	h.w = w
	h.coord = coord
	h.sh = sh
	h.closed = false
	return nil
}

func (h *kvHarness) FactoryName() string                     { return h.name }
func (h *kvHarness) EngineKind() EngineKind                  { return EngineKV }
func (h *kvHarness) Store() ShardStore                       { return h.sh }
func (h *kvHarness) FileSnapshot() cluster.FileSnapshotStore { return h.sh }
func (h *kvHarness) WAL() *wal.WAL                           { return h.w }
func (h *kvHarness) WALCoord() *wal.NodeWALCoordinator       { return h.coord }
func (h *kvHarness) Clock() *sim.SimClock                    { return h.opts.Clock }
func (h *kvHarness) AttachReplicator(rep *cluster.Replicator) {
	h.rep.Store(rep)
}

func (h *kvHarness) Watermarks() Watermarks {
	_, dur, staged, _ := h.sh.WALState()
	c := h.sh.CommittedLSN()
	a := h.sh.EngineAppliedLSN()
	p := h.w.PersistedCommittedLSN(h.opts.ShardID)
	r := h.w.Checkpoint(h.opts.ShardID)
	f, hasF := h.coord.EffectiveSafeLSN(h.opts.ShardID)
	// Real K from backing kvengine.Engine Open/CommitInstall/Flush — never clamped to A.
	k := h.ctrl.flushedK.Load()
	var q uint64
	var hasQ bool
	if rep := h.rep.Load(); rep != nil {
		q = rep.CommittedLSN()
		hasQ = true
	}
	return Watermarks{
		S:    staged,
		D:    dur,
		Q:    q,
		C:    c,
		A:    a,
		P:    p,
		K:    k,
		R:    r,
		F:    f,
		HasQ: hasQ,
		HasK: true,
		HasF: hasF,
	}
}

func (h *kvHarness) kvKey(name string) kvstore.Key {
	var tenant [32]byte
	tenant[0] = 1
	k, err := kvstore.NewKey(tenant, kvstore.KindValue, "conform", name)
	if err != nil {
		panic(err)
	}
	return k
}

func (h *kvHarness) Put(ctx context.Context, key, val string) error {
	_, err := h.PutWithOutcome(ctx, key, val)
	return err
}

func (h *kvHarness) PutWithOutcome(ctx context.Context, key, val string) (PutOutcome, error) {
	meta, err := h.sh.Table().Set(ctx, kvstore.SetReq{
		Key:   h.kvKey(key),
		Value: []byte(val),
		TTL:   time.Hour,
	})
	if err != nil {
		return PutOutcome{}, err
	}
	if meta.Version == 0 {
		return PutOutcome{}, fmt.Errorf("kv Set(%q) returned zero Version in outcome meta", key)
	}
	if int(meta.ValueLen) != len(val) {
		return PutOutcome{}, fmt.Errorf("kv Set(%q) outcome ValueLen=%d want %d", key, meta.ValueLen, len(val))
	}
	return PutOutcome{
		Applied:  true,
		LSN:      meta.Version,
		ValueLen: int(meta.ValueLen),
		Summary:  fmt.Sprintf("version=%d valLen=%d", meta.Version, meta.ValueLen),
	}, nil
}

func (h *kvHarness) PutInvalid(ctx context.Context) (string, error) {
	_, err := h.sh.Table().Set(ctx, kvstore.SetReq{
		Key:   kvstore.Key{},
		Value: []byte("bad"),
		TTL:   time.Hour,
	})
	return "", err
}

func (h *kvHarness) Read(ctx context.Context, key string) (string, bool, error) {
	_, val, err := h.sh.Table().Get(ctx, h.kvKey(key), nil)
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(val), true, nil
}

func (h *kvHarness) ReadInvalid(ctx context.Context) error {
	_, _, err := h.sh.Table().Get(ctx, kvstore.Key{}, nil)
	return err
}

func (h *kvHarness) AdvanceAndApply(_ context.Context, targetLSN uint64) error {
	if targetLSN > 0 {
		h.sh.SetCommittedLSN(targetLSN)
	}
	return h.sh.PersistAndApplyCommitted()
}

func (h *kvHarness) Checkpoint(ctx context.Context) (uint64, error) {
	if err := h.sh.PersistAndApplyCommitted(); err != nil {
		return h.ctrl.flushedK.Load(), err
	}
	if err := h.sh.ReclaimWALContext(ctx); err != nil {
		return h.ctrl.flushedK.Load(), err
	}
	return h.ctrl.flushedK.Load(), nil
}

func (h *kvHarness) Reclaim(ctx context.Context) error {
	return h.sh.ReclaimWALContext(ctx)
}

func (h *kvHarness) UnhealthyError() (error, bool) {
	return h.sh.UnhealthyError(), true
}

func (h *kvHarness) PrepareForApplyFault(_ context.Context) (func(context.Context) (uint64, error), error) {
	var seq atomic.Uint64
	return func(callCtx context.Context) (uint64, error) {
		n := seq.Add(1)
		k := fmt.Sprintf("apply-fault-kv-%d", n)
		v := fmt.Sprintf("val-%d", n)
		if err := h.Put(callCtx, k, v); err != nil {
			return 0, err
		}
		_, dur, _, _ := h.sh.WALState()
		return dur, h.AdvanceAndApply(callCtx, dur)
	}, nil
}

func (h *kvHarness) PrepareMidBatchApply(_ context.Context) (MidBatchSpec, error) {
	term, baseLSN, _, prevHash := h.sh.WALState()
	if term == 0 {
		term = 1
	}
	nowMS := h.opts.Clock.NowMS()
	expMS := nowMS + time.Hour.Milliseconds()
	recs := make([]wal.Record, 0, 3)
	effects := make([]MidBatchEffect, 0, 3)
	hash := prevHash
	lsn := baseLSN
	for i := 1; i <= 3; i++ {
		k := fmt.Sprintf("midbatch-kv-%d", i)
		v := fmt.Sprintf("midbatch-val-%d", i)
		lsn++
		payload := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:  kvengine.OpPut,
			Key: h.kvKey(k),
			Meta: kvstore.Meta{
				Version:     lsn,
				ExpiresAtMS: expMS,
				ValueLen:    uint32(len(v)),
			},
			Value: []byte(v),
		})
		hash = wal.NextPrefixHash(hash, term, lsn, wal.RecKVOp, payload)
		recs = append(recs, wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    h.opts.ShardID,
			Term:       term,
			LSN:        lsn,
			PrefixHash: hash,
			Payload:    payload,
		})
		effects = append(effects, MidBatchEffect{LSN: lsn, Key: k, Val: v})
	}
	return MidBatchSpec{Records: recs, Effects: effects}, nil
}

func (h *kvHarness) PrepareForReadFault(ctx context.Context, key, val string) error {
	if err := h.Put(ctx, key, val); err != nil {
		return err
	}
	_, dur, _, _ := h.sh.WALState()
	// Apply into the backing kvengine.Engine so the key leaves the overlay and
	// reads hit faultKVEngine.Get.
	return h.AdvanceAndApply(ctx, dur)
}

func (h *kvHarness) InjectFault(path FaultPath, class FaultClass, count int) (FaultHandle, bool) {
	err := faultErrorForClass(EngineKV, class)
	switch path {
	case PathApply:
		h.ctrl.applyFault.arm(err, count)
		return FaultHandle{
			Clear: func() { h.ctrl.applyFault.clear() },
			Hits:  func() int { return h.ctrl.applyFault.Hits() },
		}, true
	case PathRead:
		h.ctrl.readFault.arm(err, count)
		return FaultHandle{
			Clear: func() { h.ctrl.readFault.clear() },
			Hits:  func() int { return h.ctrl.readFault.Hits() },
		}, true
	case PathCheckpoint:
		h.ctrl.flushFault.arm(err, count)
		return FaultHandle{
			Clear: func() { h.ctrl.flushFault.clear() },
			Hits:  func() int { return h.ctrl.flushFault.Hits() },
		}, true
	case PathReclaim:
		h.ctrl.flushFault.arm(err, count)
		return FaultHandle{
			Clear: func() { h.ctrl.flushFault.clear() },
			Hits:  func() int { return h.ctrl.flushFault.Hits() },
		}, true
	default:
		return noopFaultHandle(), false
	}
}

func (h *kvHarness) ClearAllFaults() {
	h.ctrl.clearAll()
	h.walFS.ClearFaults()
	h.snapFS.ClearFaults()
}

// SetApplyHook makes every engine apply call fn after the engine applied the
// record.  nil removes the hook.
func (h *kvHarness) SetApplyHook(fn func()) {
	if fn == nil {
		h.ctrl.applyHook.Store(nil)
		return
	}
	h.ctrl.applyHook.Store(&fn)
}

func (h *kvHarness) SupportsMidBatchApplyFault() bool { return true }

func (h *kvHarness) InjectMidBatchApplyFault(class FaultClass, failAfterRecords int, count int) FaultHandle {
	h.ctrl.armMidBatch(faultErrorForClass(EngineKV, class), failAfterRecords, count)
	return FaultHandle{
		Clear: func() { h.ctrl.clearAll() },
		Hits:  func() int { return h.ctrl.midHits() },
	}
}

func (h *kvHarness) ResetMidBatchTracking() {
	h.ctrl.resetAppliedTracking()
}

func (h *kvHarness) MidBatchAppliedLSNs() []uint64 {
	return h.ctrl.snapshotAppliedLSNs()
}

func (h *kvHarness) MidBatchOverlayEmpty() bool {
	return h.sh.Table().OverlayBytes() == 0
}

func (h *kvHarness) Close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.sh != nil {
		if err := h.sh.Close(); err != nil {
			firstErr = err
		}
	}
	if h.coord != nil {
		if err := h.coord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (h *kvHarness) Reopen(_ context.Context) error {
	if err := h.Close(); err != nil {
		return err
	}
	return h.open()
}

// =============================================================================
// 6 & 7. Queue Engine Factories (queue-mem and queue-pebble via QueueGroup)
// =============================================================================

const (
	queueConformPartID partition.PartitionID    = 1
	queueConformEpoch  partition.OwnershipEpoch = 1
)

type queueHarness struct {
	t         *testing.T
	name      string
	usePebble bool
	opts      HarnessOptions
	walFS     *faultFileStore
	metaFS    *faultFileStore
	coldFS    *faultFileStore
	pebbleFS  *faultVFS
	pebbleDir string
	w         *wal.WAL
	coord     *wal.NodeWALCoordinator
	pool      *pebblepool.Pool
	memPool   *pebblepool.MemPool
	qg        *cluster.QueueGroup
	rep       atomic.Pointer[cluster.Replicator]
	closed    bool

	ptr stqueue.PointerKey
	gid [16]byte
}

func newQueueMemHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newQueueHarness(t, opts, false)
}

func newQueuePebbleHarness(t *testing.T, opts HarnessOptions) ShardHarness {
	return newQueueHarness(t, opts, true)
}

func newQueueHarness(t *testing.T, opts HarnessOptions, usePebble bool) ShardHarness {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = sim.NewSimClock(time.Unix(1_760_000_000, 0))
	}
	if opts.ShardID == 0 {
		opts.ShardID = 4
	}
	name := "queue-mem"
	if usePebble {
		name = "queue-pebble"
	}
	var scope stqueue.ScopePath
	binary.LittleEndian.PutUint64(scope.L1[:8], 1)
	binary.LittleEndian.PutUint64(scope.L4[:8], 10)
	var gid [16]byte
	binary.LittleEndian.PutUint64(gid[:8], 1)
	gid[15] = 0x55

	h := &queueHarness{
		t:         t,
		name:      name,
		usePebble: usePebble,
		opts:      opts,
		walFS:     newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*43 + 1))),
		metaFS:    newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*43 + 2))),
		coldFS:    newFaultFileStore(sim.NewSimFS(sim.NewRand(opts.Seed*43 + 3))),
		ptr: stqueue.PointerKey{
			Scope:     scope,
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   100,
		},
		gid: gid,
	}
	if usePebble {
		h.pebbleFS = newFaultVFS(vfs.NewCrashableMem())
		h.pebbleDir = fmt.Sprintf("/queue-pool-%d-%d", opts.ShardID, opts.Seed)
	}
	require.NoError(t, h.open())
	t.Cleanup(func() {
		_ = h.Close()
		if h.memPool != nil {
			_ = h.memPool.Close()
			h.memPool = nil
		}
	})
	return h
}

func (h *queueHarness) open() error {
	w, err := wal.Open(h.walFS,
		wal.WithClock(h.opts.Clock),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(8192),
	)
	if err != nil {
		return err
	}
	coord := wal.NewNodeWALCoordinator(w, h.opts.Clock)

	var (
		pool     *pebblepool.Pool
		pebbleDB *pebblepool.DB
		memDB    *pebblepool.MemDB
	)
	if h.usePebble {
		pool, err = pebblepool.Open(pebblepool.PoolConfig{
			Dir:           h.pebbleDir,
			Class:         pebblepool.ClassQueue,
			NumDBs:        1,
			FS:            h.pebbleFS,
			MemTableBytes: 256 << 10,
			Clock:         h.opts.Clock,
		})
		if err != nil {
			_ = coord.Close()
			return err
		}
		pebbleDB = pool.DBForGroup(h.opts.ShardID)
	} else {
		if h.memPool == nil {
			mp, mpErr := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, h.opts.Clock)
			if mpErr != nil {
				_ = coord.Close()
				return mpErr
			}
			h.memPool = mp
		}
		memDB = h.memPool.DBForGroup(h.opts.ShardID)
	}

	initRole := queueengine.RolePrimary
	if h.opts.StartFenced {
		initRole = queueengine.RoleFollower
	}

	qg, err := cluster.OpenQueueGroup(cluster.QueueGroupConfig{
		GroupID:                 h.opts.ShardID,
		NodeID:                  "shardconform-node",
		Clock:                   h.opts.Clock,
		WALCoord:                coord,
		PebbleDB:                pebbleDB,
		MemDB:                   memDB,
		MetaFS:                  h.metaFS,
		ColdLogFSFactory:        func(_ partition.PartitionID) (sys.FileStore, error) { return h.coldFS, nil },
		StartFenced:             h.opts.StartFenced,
		InitialRole:             initRole,
		CommitTracking:          h.opts.CommitTracking,
		DeferEngineApply:        true,
		OverlayBytes:            2 << 20,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
		DirectColdLeadMS:        60_000,
		ColdLogFlushBytes:       1,
	})
	if err != nil {
		if pool != nil {
			_ = pool.Close()
		}
		_ = coord.Close()
		return err
	}
	if err := h.syncTable(qg); err != nil {
		_ = qg.Close()
		if pool != nil {
			_ = pool.Close()
		}
		_ = coord.Close()
		return err
	}
	if !h.opts.StartFenced {
		qg.OnBecamePrimary()
	}
	h.w = w
	h.coord = coord
	h.pool = pool
	h.qg = qg
	h.closed = false
	return nil
}

func (h *queueHarness) syncTable(qg *cluster.QueueGroup) error {
	return qg.SyncPartitionsFromTable(&cluster.Table{
		Version: 1,
		Shards: map[uint32]cluster.ShardRow{
			h.opts.ShardID: {
				ShardID: h.opts.ShardID,
				Kind:    cluster.ShardKindQueue,
			},
		},
		QueueShardIDs: []uint32{h.opts.ShardID},
		Partitions: map[partition.PartitionID]cluster.PartitionRow{
			queueConformPartID: {
				PartitionID:    queueConformPartID,
				Kind:           cluster.ShardKindQueue,
				OwnerGroupID:   h.opts.ShardID,
				OwnershipEpoch: queueConformEpoch,
				OwnerActivated: true,
			},
		},
	})
}

func (h *queueHarness) FactoryName() string                     { return h.name }
func (h *queueHarness) EngineKind() EngineKind                  { return EngineQueue }
func (h *queueHarness) Store() ShardStore                       { return h.qg }
func (h *queueHarness) FileSnapshot() cluster.FileSnapshotStore { return h.qg }
func (h *queueHarness) WAL() *wal.WAL                           { return h.w }
func (h *queueHarness) WALCoord() *wal.NodeWALCoordinator       { return h.coord }
func (h *queueHarness) Clock() *sim.SimClock                    { return h.opts.Clock }

func (h *queueHarness) AttachReplicator(rep *cluster.Replicator) {
	h.rep.Store(rep)
}

func (h *queueHarness) Watermarks() Watermarks {
	_, dur, staged, _ := h.qg.WALState()
	c := h.qg.CommittedLSN()
	a := h.qg.AppliedLSN()
	p := h.w.PersistedCommittedLSN(h.opts.ShardID)
	k := h.qg.LastCheckpointLSN()
	r := h.w.Checkpoint(h.opts.ShardID)
	f, hasF := h.coord.EffectiveSafeLSN(h.opts.ShardID)
	var q uint64
	var hasQ bool
	if rep := h.rep.Load(); rep != nil {
		q = rep.CommittedLSN()
		hasQ = true
	}
	return Watermarks{
		S:    staged,
		D:    dur,
		Q:    q,
		C:    c,
		A:    a,
		P:    p,
		K:    k,
		R:    r,
		F:    f,
		HasQ: hasQ,
		HasK: true,
		HasF: hasF,
	}
}

func (h *queueHarness) ensureActivePrimary(_ context.Context) error {
	if !h.qg.IsFenced() && h.qg.Role() != queueengine.RolePrimary {
		h.qg.SetRole(queueengine.RolePrimary)
		h.qg.OnBecamePrimary()
	}
	if _, ok := h.qg.PartitionEpoch(queueConformPartID); !ok {
		return h.syncTable(h.qg)
	}
	return nil
}

func (h *queueHarness) Put(ctx context.Context, key, val string) error {
	_, err := h.PutWithOutcome(ctx, key, val)
	return err
}

func (h *queueHarness) PutWithOutcome(ctx context.Context, key, val string) (PutOutcome, error) {
	if err := h.ensureActivePrimary(ctx); err != nil {
		return PutOutcome{}, err
	}
	resp, err := h.qg.Enqueue(ctx, queueConformPartID, queueConformEpoch, stqueue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  []byte(key),
		GroupID: h.gid,
		AtMS:    h.opts.Clock.NowMS(),
		Payload: []byte(val),
	})
	if err != nil {
		return PutOutcome{}, err
	}
	wantHash := stqueue.HashItemID([]byte(key))
	if resp.Seq == 0 {
		return PutOutcome{}, fmt.Errorf("queue Enqueue(%q) returned zero Seq in EnqueueResp", key)
	}
	if resp.ItemKey != wantHash {
		return PutOutcome{}, fmt.Errorf("queue Enqueue(%q) outcome ItemKey mismatch", key)
	}
	return PutOutcome{
		Applied:  true,
		LSN:      0, // QueueGroup returns PartitionSeq, not GroupLSN.
		ValueLen: len(val),
		Summary:  fmt.Sprintf("seq=%d hash=%x", resp.Seq, resp.ItemKey[:4]),
	}, nil
}

func (h *queueHarness) PutInvalid(ctx context.Context) (string, error) {
	if err := h.ensureActivePrimary(ctx); err != nil {
		return "", err
	}
	_, err := h.qg.Enqueue(ctx, queueConformPartID, queueConformEpoch, stqueue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  nil, // empty item ID -> ErrInvalidArg
		GroupID: h.gid,
		AtMS:    h.opts.Clock.NowMS(),
	})
	return "", err
}

func (h *queueHarness) Read(ctx context.Context, key string) (string, bool, error) {
	keyHash := stqueue.HashItemID([]byte(key))
	if h.qg.Role() == queueengine.RoleFollower && !h.qg.IsFenced() {
		term := h.qg.Term()
		h.qg.Unfence(term)
		defer h.qg.UnfenceFollower(term)
	}
	if !h.qg.IsFenced() {
		if ep, ok := h.qg.PartitionEpoch(queueConformPartID); !ok || ep < queueConformEpoch {
			_ = h.syncTable(h.qg)
		}
	}
	item, err := h.qg.GetItem(ctx, queueConformPartID, queueConformEpoch, keyHash)
	if errors.Is(err, cluster.ErrPartFutureEpoch) {
		_ = h.syncTable(h.qg)
		item, err = h.qg.GetItem(ctx, queueConformPartID, queueConformEpoch, keyHash)
	}
	if errors.Is(err, stqueue.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(item.Payload), true, nil
}

func (h *queueHarness) ReadInvalid(ctx context.Context) error {
	if err := h.ensureActivePrimary(ctx); err != nil {
		return err
	}
	_, err := h.qg.PeekPointer(ctx, queueConformPartID, queueConformEpoch, stqueue.PeekPointerReq{
		Pointer:  h.ptr,
		MaxItems: -1,
	})
	return err
}

func (h *queueHarness) AdvanceAndApply(ctx context.Context, targetLSN uint64) error {
	if targetLSN > 0 {
		h.qg.SetCommittedLSN(targetLSN)
		if err := h.w.PersistCommittedLSN(h.opts.ShardID, targetLSN); err != nil {
			return err
		}
		h.qg.NotifyPersistedCommit()
	}
	return h.qg.FlushPendingReplicatedContext(ctx)
}

func (h *queueHarness) Checkpoint(ctx context.Context) (uint64, error) {
	_, dur, _, _ := h.qg.WALState()
	c := min(dur, h.qg.CommittedLSN())
	if c > 0 {
		if err := h.w.PersistCommittedLSN(h.opts.ShardID, c); err != nil {
			return h.qg.LastCheckpointLSN(), err
		}
	}
	return h.qg.Checkpoint(ctx)
}

func (h *queueHarness) Reclaim(ctx context.Context) error {
	return h.qg.ReclaimWALContext(ctx)
}

func (h *queueHarness) UnhealthyError() (error, bool) {
	return h.qg.UnhealthyError(), true
}

func (h *queueHarness) ApplyStalled() bool {
	return h.qg.Runtime().ApplyStalled()
}

func (h *queueHarness) enqueueAt(ctx context.Context, key, val string, atMS int64) error {
	if err := h.ensureActivePrimary(ctx); err != nil {
		return err
	}
	_, err := h.qg.Enqueue(ctx, queueConformPartID, queueConformEpoch, stqueue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  []byte(key),
		GroupID: h.gid,
		AtMS:    atMS,
		Payload: []byte(val),
	})
	return err
}

func (h *queueHarness) PrepareForReadFault(ctx context.Context, key, val string) error {
	// Enqueue a far-future item (beyond DirectColdLeadMS=60s) and checkpoint so
	// it resides in coldlog and GetItem reads it from coldFS.
	farFuture := h.opts.Clock.NowMS() + (10 * time.Minute).Milliseconds()
	if err := h.enqueueAt(ctx, key, val, farFuture); err != nil {
		return err
	}
	_, dur, _, _ := h.qg.WALState()
	if err := h.AdvanceAndApply(ctx, dur); err != nil {
		return err
	}
	_, err := h.Checkpoint(ctx)
	return err
}

func (h *queueHarness) PrepareForApplyFault(ctx context.Context) (func(context.Context) (uint64, error), error) {
	var seq atomic.Uint64
	bigPayload := strings.Repeat("x", 700<<10) // exceeds coldstore spill buffer so Apply flushes coldFS immediately
	return func(callCtx context.Context) (uint64, error) {
		n := seq.Add(1)
		farFuture := h.opts.Clock.NowMS() + (10 * time.Minute).Milliseconds()
		key := fmt.Sprintf("apply-cold-%d", n)
		// Enqueue a far-future direct-to-cold item so apply writes to coldFS.
		err := h.enqueueAt(callCtx, key, bigPayload, farFuture)
		_, dur, _, _ := h.qg.WALState()
		if err != nil {
			return dur, err
		}
		flushCtx, cancel := context.WithTimeout(callCtx, 5*time.Second)
		defer cancel()
		return dur, h.AdvanceAndApply(flushCtx, dur)
	}, nil
}

func (h *queueHarness) PrepareMidBatchApply(_ context.Context) (MidBatchSpec, error) {
	return MidBatchSpec{}, errors.New("queue group mid-batch fault injection not supported")
}

func (h *queueHarness) InjectFault(path FaultPath, class FaultClass, count int) (FaultHandle, bool) {
	err := faultErrorForClass(EngineQueue, class)
	switch path {
	case PathRead:
		if class != FaultFatalStorage {
			return noopFaultHandle(), false
		}
		h.coldFS.InjectReadError(err, count)
		return FaultHandle{
			Clear: func() { h.coldFS.ClearFaults() },
			Hits:  func() int { return h.coldFS.readFault.Hits() },
		}, true
	case PathApply:
		if class != FaultFatalStorage {
			return noopFaultHandle(), false
		}
		h.coldFS.InjectWriteError(err, count)
		return FaultHandle{
			Clear: func() { h.coldFS.ClearFaults() },
			Hits:  func() int { return h.coldFS.writeFault.Hits() },
		}, true
	case PathCheckpoint:
		if class != FaultFatalStorage {
			return noopFaultHandle(), false
		}
		h.metaFS.InjectWriteError(err, count)
		h.metaFS.InjectSyncError(err, count)
		h.coldFS.InjectWriteError(err, count)
		h.coldFS.InjectSyncError(err, count)
		return FaultHandle{
			Clear: func() {
				h.metaFS.ClearFaults()
				h.coldFS.ClearFaults()
			},
			Hits: func() int {
				return h.metaFS.writeFault.Hits() + h.metaFS.syncFault.Hits() +
					h.coldFS.writeFault.Hits() + h.coldFS.syncFault.Hits()
			},
		}, true
	case PathReclaim:
		if class != FaultFatalStorage {
			return noopFaultHandle(), false
		}
		h.metaFS.InjectWriteError(err, count)
		h.metaFS.InjectSyncError(err, count)
		h.coldFS.InjectWriteError(err, count)
		h.coldFS.InjectSyncError(err, count)
		return FaultHandle{
			Clear: func() {
				h.metaFS.ClearFaults()
				h.coldFS.ClearFaults()
			},
			Hits: func() int {
				return h.metaFS.writeFault.Hits() + h.metaFS.syncFault.Hits() +
					h.coldFS.writeFault.Hits() + h.coldFS.syncFault.Hits()
			},
		}, true
	default:
		return noopFaultHandle(), false
	}
}

func (h *queueHarness) ClearAllFaults() {
	h.coldFS.ClearFaults()
	h.metaFS.ClearFaults()
	h.walFS.ClearFaults()
	if h.pebbleFS != nil {
		h.pebbleFS.clearAll()
	}
}

func (h *queueHarness) SetApplyHook(fn func()) {
	h.qg.Runtime().SetBackgroundApplyProbes(fn, nil)
}

func (h *queueHarness) SupportsMidBatchApplyFault() bool { return false }

func (h *queueHarness) InjectMidBatchApplyFault(_ FaultClass, _ int, _ int) FaultHandle {
	return noopFaultHandle()
}

func (h *queueHarness) ResetMidBatchTracking() {}

func (h *queueHarness) MidBatchAppliedLSNs() []uint64 { return nil }

func (h *queueHarness) MidBatchOverlayEmpty() bool {
	return h.qg.AppliedLSN() >= h.qg.CommittedLSN()
}

func (h *queueHarness) Close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.qg != nil {
		if err := h.qg.Close(); err != nil {
			firstErr = err
		}
	}
	if h.coord != nil {
		if err := h.coord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if h.pool != nil {
		if err := h.pool.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		h.pool = nil
	}
	return firstErr
}

func (h *queueHarness) Reopen(_ context.Context) error {
	if err := h.Close(); err != nil {
		return err
	}
	return h.open()
}

// =============================================================================
// Shared helpers for snapshot transfer check
// =============================================================================

func verifyFileSnapshotReadRoundTrip(t *testing.T, h ShardHarness) {
	t.Helper()
	fss := h.FileSnapshot()
	if fss == nil {
		// idem-mem uses byte Snapshot/Restore.
		return
	}
	require.NotEmpty(t, fss.SnapshotEngineTag())
	require.False(t, fss.NeedsCatchup())

	c := h.Store().CommittedLSN()
	if c == 0 {
		return
	}
	ctx := context.Background()
	require.NoError(t, fss.FlushForSnapshot(ctx, c, 0))
	pinID, snapLSN, files, unpin, err := fss.PinSnapshotWithHandle(c)
	require.NoError(t, err)
	defer unpin()
	require.GreaterOrEqual(t, snapLSN, c)

	buf := make([]byte, 4096)
	for _, f := range files {
		if f.Size == 0 {
			continue
		}
		n, rErr := fss.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf)
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			t.Fatalf("ReadSnapshotChunkForPin(%d, %d, %q): %v", pinID, f.Family, f.Name, rErr)
		}
		require.Greater(t, n, 0, "expected bytes from non-empty snapshot file %q", f.Name)
		break
	}
}

// verifyFileSnapshotInstallRoundTrip pins a snapshot on src and installs every
// file of it on a new fenced replica, in the order cluster.Replica uses for a
// catchup install.  every acked key must then read back on the new replica.  a
// snapshot that leaves out a file the follower needs fails here, because
// ResetFromSnapshot rejects it or the keys are missing.
func verifyFileSnapshotInstallRoundTrip(
	t *testing.T,
	ctx context.Context,
	factory Factory,
	src ShardHarness,
	opts HarnessOptions,
	model *threeSetRefModel,
) {
	t.Helper()
	srcFSS := src.FileSnapshot()
	if srcFSS == nil {
		return
	}
	c := src.Store().CommittedLSN()
	require.NotZero(t, c)
	require.NoError(t, srcFSS.FlushForSnapshot(ctx, c, 0))
	term, durable, _, prefixHash := src.Store().WALState()
	require.Equal(t, c, durable, "the source must have no uncommitted WAL records")
	pinID, snapLSN, files, unpin, err := srcFSS.PinSnapshotWithHandle(c)
	require.NoError(t, err)
	defer unpin()
	require.Equal(t, c, snapLSN)

	dst := factory.New(t, opts)
	defer func() { _ = dst.Close() }()
	dstFSS := dst.FileSnapshot()
	require.NotNil(t, dstFSS)
	require.Equal(t, srcFSS.SnapshotEngineTag(), dstFSS.SnapshotEngineTag())

	_, _, _, _ = dst.Store().Fence()
	require.NoError(t, dstFSS.WipeForInstall())
	buf := make([]byte, 32<<10)
	for _, f := range files {
		for off := int64(0); off < f.Size; {
			n, rErr := srcFSS.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr, "read snapshot file %q", f.Name)
			}
			if n > 0 {
				require.NoError(t, dstFSS.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) || n == 0 {
				break
			}
		}
		require.NoError(t, dstFSS.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum), "finalize snapshot file %q", f.Name)
	}
	require.NoError(t, dstFSS.ResetFromSnapshot(term, snapLSN, prefixHash), "install snapshot of %s on a new replica", factory.Name)
	require.False(t, dstFSS.NeedsCatchup())
	dst.Store().UnfenceFollower(term)
	dst.Store().SetCommittedLSN(snapLSN)
	require.NoError(t, dst.AdvanceAndApply(ctx, snapLSN))

	for _, op := range model.acked {
		got, ok, rErr := dst.Read(ctx, op.key)
		require.NoError(t, rErr, "read acked key %q on the installed replica", op.key)
		require.True(t, ok, "acked key %q (lsn=%d) missing on the installed replica (%s)", op.key, op.id.lsn, dst.Watermarks())
		require.Equal(t, op.val, got, "acked key %q value on the installed replica", op.key)
	}
}
