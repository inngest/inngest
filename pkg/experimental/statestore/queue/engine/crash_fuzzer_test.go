package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Multi-pointer, full-feature randomized crash fuzzer with a strict per-step
// raw-storage invariant checker closing the Unmodeled Mechanisms Ledger for
// the Single-Cut Queue crash-recovery design:
//   - Multi-pointer (4 normal pointers across 2 L4 scopes + 2 finalize pointers)
//     sharing 3 base GroupIDs plus FinalizeOnEmpty runs (ItemFlagFinalize).
//   - All production apply paths: single-op, batch_ops (EnqueueBatch,
//     AckLeaseBatch, UnclaimAndPark batch), lifecycle (FinalizeOnEmpty),
//     TryReclaimBytes, HotHeadMaxItems tail spills, low-memory restarts and
//     double low-memory crashes, coldlog.Seal + RunMaintenanceGC with
//     RelocateLiveRatio=0.99 both before and after Checkpoint, mid-checkpoint
//     crashes via beforeCommitCutHook, PowerLossDropAll & PowerLossReorderSubset,
//     repeated ItemIDs at same and different AtMS, and pointer delete/recreate
//     verifying qidSeq monotonicity past MaxKnownQueueID/BulkCancel.

const (
	fuzzPartID     partition.PartitionID    = 97
	fuzzEpoch      partition.OwnershipEpoch = 1
	fuzzDirectLead int64                    = 60_000
	fuzzLeaseMS    int64                    = 4_000
	fuzzProvMS     int64                    = 1_500
)

var (
	errFuzzBeforeCommitCut  = errors.New("fuzz: injected crash before CommitCheckpointCut")
	errFuzzBeforeCkptRename = errors.New("fuzz: injected crash before checkpoint.bin rename")
)

type fuzzFileStore struct {
	sys.FileStore
	failNextCkptRename *bool
}

func (f *fuzzFileStore) Rename(oldName, newName string) error {
	if f.failNextCkptRename != nil && *f.failNextCkptRename && newName == DefaultCheckpointFile {
		*f.failNextCkptRename = false
		return errFuzzBeforeCkptRename
	}
	return f.FileStore.Rename(oldName, newName)
}

type fuzzCheckPhase uint8

const (
	fuzzPhasePostReopenBeforeReplay fuzzCheckPhase = iota + 1
	fuzzPhaseSteady
	fuzzPhasePostCheckpoint
)

type fuzzOracleItem struct {
	ptr        queue.PointerKey
	itemID     []byte
	itemKey    queue.ItemKey
	groupID    [16]byte
	atMS       int64
	payload    []byte
	flags      uint16
	enqSeq     uint64
	leased     bool
	prov       bool
	token      queue.LogicalLeaseToken
	expiresMS  int64
	isFinalize bool
}

type fuzzOracleRun struct {
	groupID            [16]byte
	scope              queue.ScopePath
	armed              bool
	finalizing         bool
	sawEnqueueWhileFin bool
	items              map[queue.ItemKey]queue.PointerHash
}

type fuzzDeadRecord struct {
	itemID  []byte
	itemKey queue.ItemKey
	ptr     queue.PointerKey
	groupID [16]byte
	atMS    int64
	cause   string
}

type singleCutFuzzHarness struct {
	t        *testing.T
	ctx      context.Context
	seed     int64
	mode     sim.PowerLossMode
	rng      *rand.Rand
	clk      *sim.SimClock
	fs       *sim.SimFS
	ioPool   *sys.IOPool
	readPool *coldlog.ReadBufferPool
	memPool  *pebblepool.MemPool
	memPart  *pebblepool.MemPartitionHandle
	clog     *coldlog.Store
	cstore   *coldstore.Store
	part     *Partition

	ptrs               []queue.PointerKey // 4 normal pointers across 2 L4 scopes
	finPtrs            []queue.PointerKey // 2 dedicated finalize pointers (1 per L4 scope)
	groupsByL4         map[[16]byte][][16]byte
	allGroups          [][16]byte
	wal                []partition.MutationEnvelope
	walFloor           partition.PartitionSeq
	oracle             map[queue.ItemKey]*fuzzOracleItem
	runs               map[[16]byte]*fuzzOracleRun
	runItems           map[queue.ItemKey][16]byte
	deadHistory        []fuzzDeadRecord
	ptrCancelSeq       map[queue.PointerKey]uint64
	nextItemSeq        uint64
	nextGroupSeq       uint64
	stepNum            int
	stats              map[string]int
	traceEnabled       bool
	failNextCkptRename bool
	hasWindowedBulk    bool
}

func (h *singleCutFuzzHarness) tracef(format string, args ...any) {
	if h.traceEnabled {
		h.t.Logf("[seed=%d step=%d] "+format, append([]any{h.seed, h.stepNum}, args...)...)
	}
}

func newSingleCutFuzzHarness(t *testing.T, seed int64, mode sim.PowerLossMode) *singleCutFuzzHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)*7919 + 17))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("seed %d: NewReadBufferPool: %v", seed, err)
	}
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("seed %d: NewMemPool: %v", seed, err)
	}
	mh, err := mp.CreatePartition(ctx, 1, fuzzPartID, uint64(fuzzEpoch))
	if err != nil {
		t.Fatalf("seed %d: CreatePartition: %v", seed, err)
	}
	if err := mh.Close(); err != nil {
		t.Fatalf("seed %d: initial handle close: %v", seed, err)
	}
	if err := mp.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("seed %d: initial FlushContext: %v", seed, err)
	}

	p0 := makePtr(1, 10, 1)
	p1 := makePtr(1, 10, 2)
	p2 := makePtr(1, 20, 3)
	p3 := makePtr(1, 20, 4)

	now := clk.NowMS()
	g0 := makeGroupID(now-5_000, 1) // shared across p0 & p1 (L4=10), FOE-capable
	g1 := makeGroupID(now-2_000, 2) // shared across p0 & p1 (L4=10), distinct ULID ts for windowed BulkCancel
	g2 := makeGroupID(now, 3)       // shared across p2 & p3 (L4=20), FOE-capable

	h := &singleCutFuzzHarness{
		t:        t,
		ctx:      ctx,
		seed:     seed,
		mode:     mode,
		rng:      rand.New(rand.NewSource(seed*1315423911 + 37)),
		clk:      clk,
		fs:       fs,
		ioPool:   ioPool,
		readPool: rp,
		memPool:  mp,
		ptrs:     []queue.PointerKey{p0, p1, p2, p3},
		finPtrs: []queue.PointerKey{
			queue.FinalizePointer(p0.Scope),
			queue.FinalizePointer(p2.Scope),
		},
		groupsByL4: map[[16]byte][][16]byte{
			p0.Scope.L4: {g0, g1},
			p2.Scope.L4: {g2},
		},
		allGroups:    [][16]byte{g0, g1, g2},
		walFloor:     1,
		oracle:       make(map[queue.ItemKey]*fuzzOracleItem),
		runs:         make(map[[16]byte]*fuzzOracleRun),
		runItems:     make(map[queue.ItemKey][16]byte),
		ptrCancelSeq: make(map[queue.PointerKey]uint64),
		nextGroupSeq: 10,
		stats:        make(map[string]int),
		traceEnabled: os.Getenv("QUEUE_FUZZ_TRACE") != "" || os.Getenv("QUEUE_V2_FUZZ_TRACE") != "",
	}

	if err := h.open(24 << 10); err != nil {
		t.Fatalf("seed %d: initial open: %v", seed, err)
	}
	t.Cleanup(func() {
		h.closeAll()
	})
	return h
}

func (h *singleCutFuzzHarness) open(arenaMaxBytes int64) error {
	return h.openWithAfterPurgeHook(arenaMaxBytes, true, nil)
}

func (h *singleCutFuzzHarness) openWithAfterPurgeHook(arenaMaxBytes int64, singleCutCfg bool, afterPurgeErr error) error {
	var err error
	wrappedFS := &fuzzFileStore{
		FileStore:          h.fs,
		failNextCkptRename: &h.failNextCkptRename,
	}
	if h.clog, err = coldlog.Open(coldlog.Config{
		FS:                 wrappedFS,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.readPool,
		PartitionID:        uint32(fuzzPartID),
		Epoch:              uint64(fuzzEpoch),
		SegmentTargetBytes: 32 << 10,
		FlushThreshold:     8 << 10,
		RecoveryWorkers:    1,
	}); err != nil {
		return fmt.Errorf("coldlog.Open: %w", err)
	}
	if h.memPart, err = h.memPool.OpenPartition(1, fuzzPartID); err != nil {
		_ = h.clog.Close()
		h.clog = nil
		return fmt.Errorf("memPool.OpenPartition: %w", err)
	}
	idx := coldstore.NewMemBackend(h.memPart)
	if h.cstore, err = coldstore.Open(coldstore.Config{
		ColdLog:          h.clog,
		Index:            idx,
		Clock:            h.clk,
		DirectColdLeadMS: fuzzDirectLead,
		SingleCut:        singleCutCfg,
	}); err != nil {
		_ = h.clog.Close()
		_ = h.memPart.Close()
		h.clog = nil
		h.memPart = nil
		return fmt.Errorf("coldstore.Open: %w", err)
	}
	if afterPurgeErr != nil {
		setAfterRestorePurgeHookForTest(h.cstore, func() error { return afterPurgeErr })
	}
	onEnv := func(env partition.MutationEnvelope) error {
		env.Payload = bytes.Clone(env.Payload)
		h.wal = append(h.wal, env)
		return nil
	}
	h.part, err = Open(h.ctx, Config{
		PartitionID:             fuzzPartID,
		OwnershipEpoch:          fuzzEpoch,
		Role:                    RolePrimary,
		ColdStore:               h.cstore,
		Index:                   idx,
		FS:                      wrappedFS,
		Clock:                   h.clk,
		ReadySink:               &recordingSink{},
		ArenaMaxBytes:           arenaMaxBytes,
		HotHeadMaxItems:         4,
		DirectColdLeadMS:        fuzzDirectLead,
		DefaultLeaseTTLMS:       fuzzLeaseMS,
		DefaultProvisionalTTLMS: fuzzProvMS,
		OnEnvelope:              onEnv,
	})
	setAfterRestorePurgeHookForTest(h.cstore, nil)
	if err != nil {
		_ = h.cstore.Close()
		_ = h.clog.Close()
		_ = h.memPart.Close()
		h.cstore = nil
		h.clog = nil
		h.memPart = nil
		return fmt.Errorf("Partition.Open: %w", err)
	}
	return nil
}

func (h *singleCutFuzzHarness) shut() {
	if h.part != nil {
		_ = h.part.Close()
		h.part = nil
	}
	if h.cstore != nil {
		_ = h.cstore.Close()
		h.cstore = nil
	}
	if h.clog != nil {
		_ = h.clog.Close()
		h.clog = nil
	}
	if h.memPart != nil {
		_ = h.memPart.Close()
		h.memPart = nil
	}
}

func (h *singleCutFuzzHarness) closeAll() {
	h.shut()
	if h.memPool != nil {
		_ = h.memPool.Close()
		h.memPool = nil
	}
	if h.ioPool != nil {
		h.ioPool.Close()
		h.ioPool = nil
	}
	if h.readPool != nil {
		h.readPool.Close()
		h.readPool = nil
	}
}

func (h *singleCutFuzzHarness) advanceWALFloor() {
	if h.part == nil {
		return
	}
	floor := partition.PartitionSeq(h.part.WALReclaimFloor())
	if floor == 0 {
		floor = h.part.AppliedSeq() + 1
	}
	if ckptBound := h.part.CheckpointSeq() + 1; floor > ckptBound {
		floor = ckptBound
	}
	if floor > h.walFloor {
		h.walFloor = floor
	}
}

// crashAndReopen simulates sudden power loss (PowerLossDropAll or
// PowerLossReorderSubset), reopens the partition (optionally with tiny
// ArenaMaxBytes=1 to force low-memory restore spills), verifies all pre-replay
// invariants, replays the WAL, and verifies all post-replay invariants.
func (h *singleCutFuzzHarness) crashAndReopen(lowMem bool, tag string) {
	h.t.Helper()
	h.clearOracleProvisionals()
	h.advanceWALFloor()
	h.shut()

	h.fs.Crash(h.mode)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("seed %d step %d (%s): MemDB.Crash: %v", h.seed, h.stepNum, tag, err)
	}

	arenaMax := int64(24 << 10)
	if lowMem {
		arenaMax = 1
	}
	if err := h.open(arenaMax); err != nil {
		h.t.Fatalf("seed %d step %d (%s): reopen(lowMem=%v): %v", h.seed, h.stepNum, tag, lowMem, err)
	}
	h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, tag+"/post-reopen")
	h.replayWAL(tag)
	h.assertFullStorageInvariants(fuzzPhaseSteady, tag+"/post-replay")
}

// crashDoubleLowMem exercises Crash #1 (lowMem=true) -> optional Pebble flush
// without a new checkpoint -> Crash #2 (lowMem=secondLowMem) -> reopen ->
// replay, directly covering both double low-memory restore spills AND
// DedupHotColdOverlap for hot inProg leases.
func (h *singleCutFuzzHarness) crashDoubleLowMem(secondLowMem bool, flushBetween bool, tag string) {
	h.t.Helper()
	h.clearOracleProvisionals()
	h.advanceWALFloor()
	h.shut()

	h.fs.Crash(h.mode)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("seed %d step %d (%s): MemDB.Crash #1: %v", h.seed, h.stepNum, tag, err)
	}
	if err := h.open(1); err != nil {
		h.t.Fatalf("seed %d step %d (%s): reopen #1 (lowMem=true): %v", h.seed, h.stepNum, tag, err)
	}
	h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, tag+"/crash1-post-reopen")

	if flushBetween {
		if err := h.cstore.FlushAndSync(h.ctx); err != nil {
			h.t.Fatalf("seed %d step %d (%s): FlushAndSync between crashes: %v", h.seed, h.stepNum, tag, err)
		}
		if _, err := h.cstore.FlushPendingSST(h.ctx); err != nil {
			h.t.Fatalf("seed %d step %d (%s): FlushPendingSST between crashes: %v", h.seed, h.stepNum, tag, err)
		}
		if err := h.cstore.FlushIndex(h.ctx); err != nil {
			h.t.Fatalf("seed %d step %d (%s): FlushIndex between crashes: %v", h.seed, h.stepNum, tag, err)
		}
	}

	// Second crash BEFORE next checkpoint!
	h.shut()
	h.fs.Crash(h.mode)
	if err := h.memPool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("seed %d step %d (%s): MemDB.Crash #2: %v", h.seed, h.stepNum, tag, err)
	}
	arenaMax := int64(24 << 10)
	if secondLowMem {
		arenaMax = 1
	}
	if err := h.open(arenaMax); err != nil {
		h.t.Fatalf("seed %d step %d (%s): reopen #2 (lowMem=%v): %v", h.seed, h.stepNum, tag, secondLowMem, err)
	}
	h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, tag+"/crash2-post-reopen")
	h.replayWAL(tag)
	h.assertFullStorageInvariants(fuzzPhaseSteady, tag+"/crash2-post-replay")
}

// checkpointAndCrashBeforeCommitCut injects a crash strictly AFTER
// writeCheckpointFileAtomic and BEFORE p.cold.CommitCheckpointCut via
// p.beforeCommitCutHook, then crashes, reopens (exercising RestoreFromCheckpoint's
// pendingCut application), optionally crashes a second time to test idempotence
// of AppliedCutSeq fencing, and replays WAL.
func (h *singleCutFuzzHarness) checkpointAndCrashBeforeCommitCut(lowMem bool, secondCrash bool, tag string) {
	h.t.Helper()
	hookFired := false
	h.part.beforeCommitCutHook = func() error {
		hookFired = true
		return errFuzzBeforeCommitCut
	}
	_, err := h.part.Checkpoint(h.ctx)
	h.part.beforeCommitCutHook = nil

	if !hookFired {
		// Clean no-op checkpoint (nothing dirty since last checkpoint).
		if err != nil {
			h.t.Fatalf("seed %d step %d (%s): unexpected Checkpoint error when hook did not fire: %v", h.seed, h.stepNum, tag, err)
		}
		h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, tag+"/noop-ckpt")
		return
	}
	if !errors.Is(err, errFuzzBeforeCommitCut) {
		h.t.Fatalf("seed %d step %d (%s): expected errFuzzBeforeCommitCut, got %v", h.seed, h.stepNum, tag, err)
	}

	h.clearOracleProvisionals()
	h.shut()
	h.fs.Crash(h.mode)
	if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
		h.t.Fatalf("seed %d step %d (%s): MemDB.Crash after beforeCommitCutHook: %v", h.seed, h.stepNum, tag, cerr)
	}

	arenaMax := int64(24 << 10)
	if lowMem {
		arenaMax = 1
	}
	if oerr := h.open(arenaMax); oerr != nil {
		h.t.Fatalf("seed %d step %d (%s): reopen after beforeCommitCutHook: %v", h.seed, h.stepNum, tag, oerr)
	}
	h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, tag+"/midcut-post-reopen")

	if secondCrash {
		if h.rng.Intn(2) == 0 {
			// Exercise SC-P0-2 boundary: crash #2 strictly AFTER PurgeAboveSeq
			// and BEFORE CommitCheckpointCut inside RestoreFromCheckpoint!
			h.shut()
			h.fs.Crash(h.mode)
			if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
				h.t.Fatalf("seed %d step %d (%s): MemDB.Crash #2a before purge-hook reopen: %v", h.seed, h.stepNum, tag, cerr)
			}
			afterPurgeErr := errors.New("fuzz: injected crash between PurgeAboveSeq and CommitCheckpointCut")
			oerr := h.openWithAfterPurgeHook(24<<10, false, afterPurgeErr)
			if oerr != nil && !errors.Is(oerr, afterPurgeErr) {
				h.t.Fatalf("seed %d step %d (%s): unexpected error on purge-hook reopen: %v", h.seed, h.stepNum, tag, oerr)
			}
			if oerr == nil {
				// No checkpoint.bin existed yet (or clean open); close before Crash #2.
				h.shut()
			}
			h.fs.Crash(h.mode)
			if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
				h.t.Fatalf("seed %d step %d (%s): MemDB.Crash #2b after PurgeAboveSeq: %v", h.seed, h.stepNum, tag, cerr)
			}
		} else {
			// Optionally flush Pebble so AppliedCutSeq is durable before Crash #2,
			// verifying the AppliedCutSeq >= cutSeq fence prevents re-applying the cut.
			if h.rng.Intn(2) == 0 {
				if ferr := h.cstore.FlushIndex(h.ctx); ferr != nil {
					h.t.Fatalf("seed %d step %d (%s): FlushIndex before 2nd crash: %v", h.seed, h.stepNum, tag, ferr)
				}
			}
			h.shut()
			h.fs.Crash(h.mode)
			if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
				h.t.Fatalf("seed %d step %d (%s): MemDB.Crash #2 after midcut: %v", h.seed, h.stepNum, tag, cerr)
			}
		}
		if oerr := h.open(24 << 10); oerr != nil {
			h.t.Fatalf("seed %d step %d (%s): reopen #2 after midcut: %v", h.seed, h.stepNum, tag, oerr)
		}
		h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, tag+"/midcut-crash2-post-reopen")
	}

	h.replayWAL(tag)
	h.assertFullStorageInvariants(fuzzPhaseSteady, tag+"/midcut-post-replay")
}

func (h *singleCutFuzzHarness) replayWAL(tag string) {
	h.t.Helper()
	// Half the time replay starting from walFloor (which may be <= AppliedSeq)
	// to verify idempotent replay skipping; otherwise start at AppliedSeq+1.
	startSeq := h.part.AppliedSeq() + 1
	if h.rng.Intn(2) == 0 || startSeq < h.walFloor {
		startSeq = h.walFloor
	}
	for _, env := range h.wal {
		if env.FirstSeq < startSeq {
			continue
		}
		if err := h.part.ApplyEnvelopeForRecovery(h.ctx, env); err != nil {
			h.t.Fatalf("seed %d step %d (%s): ApplyEnvelopeForRecovery seq=%d: %v", h.seed, h.stepNum, tag, env.FirstSeq, err)
		}
	}
}

func (h *singleCutFuzzHarness) clearOracleProvisionals() {
	for _, it := range h.oracle {
		if it.prov {
			it.leased = false
			it.prov = false
			it.token = queue.LogicalLeaseToken{}
			it.expiresMS = 0
		}
	}
}

// --- Ground-Truth Multi-Pointer + FinalizeOnEmpty Oracle Transitions ---

func (h *singleCutFuzzHarness) oracleOnEnqueue(req queue.EnqueueReq, seq uint64) {
	key := queue.HashItemID(req.ItemID)
	if _, exists := h.oracle[key]; exists {
		h.t.Fatalf("seed %d step %d: oracle already has live item %s", h.seed, h.stepNum, req.ItemID)
	}
	flags := req.Flags &^ queue.ItemFlagFinalize
	if req.FinalizeOnEmpty {
		flags |= queue.ItemFlagFinalizeOnEmpty
	}
	h.oracle[key] = &fuzzOracleItem{
		ptr:     req.Pointer,
		itemID:  bytes.Clone(req.ItemID),
		itemKey: key,
		groupID: req.GroupID,
		atMS:    req.AtMS,
		payload: bytes.Clone(req.Payload),
		flags:   flags,
		enqSeq:  seq,
	}
	// Mirror runLifecycleStore.OnEnqueue: if groupID is already tracked with
	// FinalizeOnEmpty on the same Scope.L4, add this normal item to run.items.
	if run, ok := h.runs[req.GroupID]; ok && run.armed && run.scope.L4 == req.Pointer.Scope.L4 {
		run.items[key] = req.Pointer.PointerHash()
		h.runItems[key] = req.GroupID
		if run.finalizing {
			run.sawEnqueueWhileFin = true
		}
	}
}

func (h *singleCutFuzzHarness) oracleOnConfirmFinalizeOnEmpty(it *fuzzOracleItem) {
	if it.isFinalize || it.flags&queue.ItemFlagFinalizeOnEmpty == 0 || it.groupID == ([16]byte{}) {
		return
	}
	if run, ok := h.runs[it.groupID]; ok {
		if run.scope.L4 != it.ptr.Scope.L4 {
			return
		}
		if run.armed {
			return
		}
		run.armed = true
		if _, exists := h.runItems[it.itemKey]; !exists {
			run.items[it.itemKey] = it.ptr.PointerHash()
			h.runItems[it.itemKey] = it.groupID
		}
		return
	}
	run := &fuzzOracleRun{
		groupID: it.groupID,
		scope:   it.ptr.Scope,
		armed:   true,
		items:   map[queue.ItemKey]queue.PointerHash{it.itemKey: it.ptr.PointerHash()},
	}
	h.runs[it.groupID] = run
	h.runItems[it.itemKey] = it.groupID
}

func (h *singleCutFuzzHarness) oracleEmitFinalize(run *fuzzOracleRun, nowMS int64) {
	finPtr := queue.FinalizePointer(run.scope)
	finKey := queue.FinalizeItemKey(run.groupID)
	finID := queue.FinalizeItemID(run.groupID)
	if cur, exists := h.oracle[finKey]; exists && cur != nil {
		return
	}
	h.oracle[finKey] = &fuzzOracleItem{
		ptr:        finPtr,
		itemID:     finID,
		itemKey:    finKey,
		groupID:    run.groupID,
		atMS:       nowMS,
		payload:    nil,
		flags:      queue.ItemFlagFinalize,
		isFinalize: true,
	}
}

func (h *singleCutFuzzHarness) oracleOnRunReachedZero(run *fuzzOracleRun, nowMS int64) {
	if run.armed {
		if !run.finalizing {
			run.finalizing = true
			run.sawEnqueueWhileFin = false
			h.oracleEmitFinalize(run, nowMS)
		}
		return
	}
	if !run.finalizing {
		delete(h.runs, run.groupID)
	}
}

func (h *singleCutFuzzHarness) oracleOnItemRemoved(it *fuzzOracleItem, nowMS int64, cause string) {
	delete(h.oracle, it.itemKey)
	if !it.isFinalize {
		h.recordDead(it, cause)
		if gid, ok := h.runItems[it.itemKey]; ok {
			delete(h.runItems, it.itemKey)
			if run, rok := h.runs[gid]; rok {
				delete(run.items, it.itemKey)
				if len(run.items) == 0 {
					h.oracleOnRunReachedZero(run, nowMS)
				}
			}
		}
		return
	}
	// Ack of a finalize item F mirrors runLifecycleStore.OnFinalizeAcked.
	run, ok := h.runs[it.groupID]
	if !ok || !run.finalizing {
		return
	}
	saw := run.sawEnqueueWhileFin
	run.sawEnqueueWhileFin = false
	if len(run.items) == 0 {
		if saw && run.armed {
			h.oracleEmitFinalize(run, nowMS)
			return
		}
		run.finalizing = false
		delete(h.runs, it.groupID)
		return
	}
	run.finalizing = false
}

func (h *singleCutFuzzHarness) oracleOnCancelGroup(gid [16]byte, nowMS int64) {
	for _, it := range h.sortedOracle(func(it *fuzzOracleItem) bool {
		return !it.isFinalize && it.groupID == gid
	}) {
		delete(h.oracle, it.itemKey)
		h.recordDead(it, "cancelgroup")
	}
	if run, ok := h.runs[gid]; ok {
		for k := range run.items {
			delete(h.runItems, k)
		}
		clear(run.items)
		h.oracleOnRunReachedZero(run, nowMS)
	}
}

func (h *singleCutFuzzHarness) oracleOnCancelPointer(ptr queue.PointerKey, nowMS int64) {
	if queue.IsFinalizePointer(ptr) {
		return
	}
	h.ptrCancelSeq[ptr] = uint64(h.part.AppliedSeq())
	ptrHash := ptr.PointerHash()
	for _, it := range h.sortedOracle(func(it *fuzzOracleItem) bool {
		return !it.isFinalize && it.ptr == ptr
	}) {
		delete(h.oracle, it.itemKey)
		h.recordDead(it, "cancelptr")
	}
	// Deterministically remove tracked run items on ptrHash and trigger FinalizeOnEmpty.
	var keys []queue.ItemKey
	for k, gid := range h.runItems {
		if run, ok := h.runs[gid]; ok {
			if ph, has := run.items[k]; has && ph == ptrHash {
				keys = append(keys, k)
			}
		}
	}
	slices.SortFunc(keys, func(a, b queue.ItemKey) int { return a.Compare(b) })
	for _, k := range keys {
		gid := h.runItems[k]
		delete(h.runItems, k)
		if run, ok := h.runs[gid]; ok {
			delete(run.items, k)
			if len(run.items) == 0 {
				h.oracleOnRunReachedZero(run, nowMS)
			}
		}
	}
}

func (h *singleCutFuzzHarness) oracleOnBulkCancel(scopeL4 [16]byte, startMS, endMS, nowMS int64) {
	fullRange := startMS <= 0 && endMS == math.MaxInt64
	if fullRange {
		seq := uint64(h.part.AppliedSeq())
		for _, ptr := range h.ptrs {
			if ptr.Scope.L4 == scopeL4 {
				h.ptrCancelSeq[ptr] = seq
			}
		}
	} else {
		h.hasWindowedBulk = true
	}
	for _, it := range h.sortedOracle(func(it *fuzzOracleItem) bool {
		if it.isFinalize || it.ptr.Scope.L4 != scopeL4 {
			return false
		}
		if !fullRange && it.groupID == ([16]byte{}) {
			return false
		}
		ts := groupTimestampMS(it.groupID)
		return ts >= startMS && ts <= endMS
	}) {
		delete(h.oracle, it.itemKey)
		h.recordDead(it, "bulkcancel")
	}
	var matchingGIDs [][16]byte
	for gid, run := range h.runs {
		if run.scope.L4 != scopeL4 {
			continue
		}
		ts := groupTimestampMS(gid)
		if ts >= startMS && ts <= endMS {
			matchingGIDs = append(matchingGIDs, gid)
		}
	}
	slices.SortFunc(matchingGIDs, func(a, b [16]byte) int { return bytes.Compare(a[:], b[:]) })
	for _, gid := range matchingGIDs {
		run := h.runs[gid]
		if run == nil {
			continue
		}
		for k := range run.items {
			delete(h.runItems, k)
		}
		clear(run.items)
		h.oracleOnRunReachedZero(run, nowMS)
	}
}

func (h *singleCutFuzzHarness) oracleOnCommitLease(it *fuzzOracleItem, nextReqs []queue.EnqueueReq, resps []EnqueueResp, nowMS int64) {
	keepsAlive := false
	if !it.isFinalize {
		if gid, ok := h.runItems[it.itemKey]; ok {
			if run, rok := h.runs[gid]; rok && run.armed {
				for _, s := range nextReqs {
					if s.GroupID == run.groupID && s.Pointer.Scope.L4 == run.scope.L4 {
						keepsAlive = true
						break
					}
				}
			}
		}
	}
	if !it.isFinalize && !keepsAlive {
		h.oracleOnItemRemoved(it, nowMS, "commitlease")
		for i, req := range nextReqs {
			h.oracleOnEnqueue(req, uint64(resps[i].Seq))
		}
		return
	}
	// Either finalize item ack OR successor keeps the FinalizeOnEmpty run alive:
	// enqueue successors BEFORE removing acked item from run.items so count never hits 0!
	delete(h.oracle, it.itemKey)
	if !it.isFinalize {
		h.recordDead(it, "commitlease")
	}
	for i, req := range nextReqs {
		h.oracleOnEnqueue(req, uint64(resps[i].Seq))
	}
	if it.isFinalize {
		run, ok := h.runs[it.groupID]
		if ok && run.finalizing {
			saw := run.sawEnqueueWhileFin
			run.sawEnqueueWhileFin = false
			if len(run.items) == 0 {
				if saw && run.armed {
					h.oracleEmitFinalize(run, nowMS)
				} else {
					run.finalizing = false
					delete(h.runs, it.groupID)
				}
			} else {
				run.finalizing = false
			}
		}
		return
	}
	if gid, ok := h.runItems[it.itemKey]; ok {
		delete(h.runItems, it.itemKey)
		if run, rok := h.runs[gid]; rok {
			delete(run.items, it.itemKey)
			if len(run.items) == 0 {
				h.oracleOnRunReachedZero(run, nowMS)
			}
		}
	}
}

func (h *singleCutFuzzHarness) recordDead(it *fuzzOracleItem, cause string) {
	if it.isFinalize {
		return
	}
	if len(h.deadHistory) >= 64 {
		h.deadHistory = h.deadHistory[1:]
	}
	h.deadHistory = append(h.deadHistory, fuzzDeadRecord{
		itemID:  bytes.Clone(it.itemID),
		itemKey: it.itemKey,
		ptr:     it.ptr,
		groupID: it.groupID,
		atMS:    it.atMS,
		cause:   cause,
	})
}

func (h *singleCutFuzzHarness) sortedOracle(keep func(*fuzzOracleItem) bool) []*fuzzOracleItem {
	var out []*fuzzOracleItem
	for _, it := range h.oracle {
		if keep == nil || keep(it) {
			out = append(out, it)
		}
	}
	slices.SortFunc(out, func(a, b *fuzzOracleItem) int {
		return bytes.Compare(a.itemID, b.itemID)
	})
	return out
}

func (h *singleCutFuzzHarness) pickOracle(keep func(*fuzzOracleItem) bool) *fuzzOracleItem {
	all := h.sortedOracle(keep)
	if len(all) == 0 {
		return nil
	}
	return all[h.rng.Intn(len(all))]
}

func (h *singleCutFuzzHarness) makePayload(tag string) []byte {
	// Realistic payload sizes (512 B - 3 KiB, occasional 9 KiB) so segments fill
	// and seal frequently and arena eviction/reclaim triggers naturally.
	size := 512 + h.rng.Intn(2048)
	if h.rng.Intn(12) == 0 {
		size = 8_192 + h.rng.Intn(1024)
	}
	buf := make([]byte, size)
	fill := byte('a' + h.rng.Intn(26))
	for i := range buf {
		buf[i] = fill ^ byte(i&0x1f)
	}
	copy(buf, []byte(tag))
	return buf
}

func (h *singleCutFuzzHarness) pickPointerAndGroup() (queue.PointerKey, [16]byte, bool) {
	ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
	gs := h.groupsByL4[ptr.Scope.L4]
	// 25% of the time on ptrs[0] (L4=10), create or reuse a FinalizeOnEmpty run
	// so ItemFlagFinalize items are continuously generated and exercised!
	if ptr == h.ptrs[0] && h.rng.Intn(4) == 0 {
		if h.rng.Intn(2) == 0 && len(gs) < 6 {
			h.nextGroupSeq++
			gid := makeGroupID(h.clk.NowMS(), h.nextGroupSeq)
			h.groupsByL4[ptr.Scope.L4] = append(h.groupsByL4[ptr.Scope.L4], gid)
			h.allGroups = append(h.allGroups, gid)
			return ptr, gid, true
		}
		gid := gs[0]
		return ptr, gid, true
	}
	gid := gs[h.rng.Intn(len(gs))]
	foe := (gid == gs[0] && h.rng.Intn(5) == 0)
	return ptr, gid, foe
}

func (h *singleCutFuzzHarness) makeAtMS(routeCold bool) int64 {
	now := h.clk.NowMS()
	if routeCold {
		return now + fuzzDirectLead + int64(1_000+h.rng.Intn(25_000))
	}
	return now + int64(h.rng.Intn(3_000))
}

func (h *singleCutFuzzHarness) buildNewEnqueueReq(forceCold bool) queue.EnqueueReq {
	h.nextItemSeq++
	ptr, gid, foe := h.pickPointerAndGroup()
	routeCold := forceCold || h.rng.Intn(2) == 0
	return queue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          fmt.Appendf(nil, "job-%06d", h.nextItemSeq),
		GroupID:         gid,
		AtMS:            h.makeAtMS(routeCold),
		Payload:         h.makePayload(fmt.Sprintf("v1:%d:", h.nextItemSeq)),
		FinalizeOnEmpty: foe,
	}
}

// --- Workload Operations ---

func (h *singleCutFuzzHarness) stepRandom() {
	h.t.Helper()
	h.stepNum++
	ctx, p, now := h.ctx, h.part, h.clk.NowMS()

	type weightedOp struct {
		name string
		w    int
	}
	ops := []weightedOp{
		{"enqueue", 16},
		{"enqueue_repeat_id", 10},
		{"enqueue_batch", 7},
		{"claim", 16},
		{"confirm", 4},
		{"extend_lease", 5},
		{"ack", 8},
		{"ack_batch", 6},
		{"commit_lease", 6},
		{"requeue", 10},
		{"unclaim_batch", 6},
		{"park_unpark", 6},
		{"cancel_item", 6},
		{"cancel_group", 5},
		{"cancel_pointer", 4},
		{"bulk_cancel", 5},
		{"mutate_by_id", 8},
		{"advance_scavenge", 7},
		{"try_reclaim", 5},
		{"gc_seal", 7},
		{"checkpoint", 6},
		{"ckpt_retry_and_cutgen", 5},
		{"crash_reopen", 6},
		{"crash_mid_ckpt", 5},
		{"crash_double_lowmem", 4},
	}
	total := 0
	for _, o := range ops {
		total += o.w
	}
	pick := h.rng.Intn(total)
	opName := ops[0].name
	for _, o := range ops {
		pick -= o.w
		if pick < 0 {
			opName = o.name
			break
		}
	}
	h.stats[opName]++
	h.tracef("op=%s now=%d ckptSeq=%d appliedCut=%d pendingCut=%d/%d",
		opName, now, p.CheckpointSeq(), h.cstore.AppliedCutSeq(), p.PendingCutSize(), h.cstore.PendingCutSize())

	firm := func(it *fuzzOracleItem) bool { return it.leased && !it.prov }
	leased := func(it *fuzzOracleItem) bool { return it.leased }
	unleased := func(it *fuzzOracleItem) bool { return !it.leased }

	switch opName {
	case "enqueue":
		req := h.buildNewEnqueueReq(false)
		resp, err := p.Enqueue(ctx, req)
		if err != nil {
			h.t.Fatalf("seed %d step %d Enqueue: %v", h.seed, h.stepNum, err)
		}
		h.oracleOnEnqueue(req, uint64(resp.Seq))

	case "enqueue_repeat_id":
		// Re-enqueue a previously acked/canceled ItemID on the SAME pointer at
		// BOTH exact same AtMS (50%) and different AtMS (50%)!
		var cands []fuzzDeadRecord
		for _, d := range h.deadHistory {
			if _, stillLive := h.oracle[d.itemKey]; !stillLive {
				cands = append(cands, d)
			}
		}
		if len(cands) == 0 {
			return
		}
		d := cands[h.rng.Intn(len(cands))]
		atMS := d.atMS
		if h.rng.Intn(2) == 0 {
			atMS = h.makeAtMS(h.rng.Intn(2) == 0)
		}
		req := queue.EnqueueReq{
			Pointer: d.ptr,
			ItemID:  bytes.Clone(d.itemID),
			GroupID: d.groupID,
			AtMS:    atMS,
			Payload: h.makePayload(fmt.Sprintf("re:%d:%s:", h.stepNum, d.cause)),
		}
		resp, err := p.Enqueue(ctx, req)
		if err != nil {
			h.t.Fatalf("seed %d step %d Enqueue(repeat %s after %s sameAt=%v): %v",
				h.seed, h.stepNum, d.itemID, d.cause, atMS == d.atMS, err)
		}
		h.oracleOnEnqueue(req, uint64(resp.Seq))

	case "enqueue_batch":
		n := 2 + h.rng.Intn(3)
		reqs := make([]queue.EnqueueReq, 0, n)
		batchKeys := make(map[queue.ItemKey]struct{}, n)
		for i := 0; i < n; i++ {
			// Mix fresh hot+cold items with occasional repeated dead IDs.
			var req queue.EnqueueReq
			if i == 0 && len(h.deadHistory) > 0 && h.rng.Intn(2) == 0 {
				d := h.deadHistory[h.rng.Intn(len(h.deadHistory))]
				if _, live := h.oracle[d.itemKey]; !live {
					atMS := d.atMS
					if h.rng.Intn(2) == 0 {
						atMS = h.makeAtMS(i%2 == 0)
					}
					req = queue.EnqueueReq{
						Pointer: d.ptr,
						ItemID:  bytes.Clone(d.itemID),
						GroupID: d.groupID,
						AtMS:    atMS,
						Payload: h.makePayload(fmt.Sprintf("bre:%d:", h.stepNum)),
					}
				}
			}
			if len(req.ItemID) == 0 {
				req = h.buildNewEnqueueReq(i%2 == 1)
			}
			k := queue.HashItemID(req.ItemID)
			if _, dup := batchKeys[k]; dup {
				continue
			}
			batchKeys[k] = struct{}{}
			reqs = append(reqs, req)
		}
		if len(reqs) == 0 {
			return
		}
		resps, err := p.EnqueueBatch(ctx, reqs)
		if err != nil {
			h.t.Fatalf("seed %d step %d EnqueueBatch: %v", h.seed, h.stepNum, err)
		}
		for i, req := range reqs {
			h.oracleOnEnqueue(req, uint64(resps[i].Seq))
		}

	case "claim":
		// Claim from either a normal pointer or a finalize pointer.
		allPtrs := make([]queue.PointerKey, 0, len(h.ptrs)+len(h.finPtrs))
		allPtrs = append(allPtrs, h.ptrs...)
		allPtrs = append(allPtrs, h.finPtrs...)
		ptr := allPtrs[h.rng.Intn(len(allPtrs))]
		// Prefer claiming pointers that actually have unleased items to keep churn high.
		if it := h.pickOracle(unleased); it != nil && h.rng.Intn(3) > 0 {
			ptr = it.ptr
		}
		provisional := !queue.IsFinalizePointer(ptr) && h.rng.Intn(5) == 0
		resp, err := p.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1 + h.rng.Intn(3),
			LookaheadMS: []int64{0, 5_000, 120_000}[h.rng.Intn(3)],
			LeaseTTLMS:  fuzzLeaseMS,
			Provisional: provisional,
			ClientID:    "w1",
		})
		if err != nil {
			h.t.Fatalf("seed %d step %d ClaimBatch(%v): %v", h.seed, h.stepNum, ptr.BucketID, err)
		}
		for _, got := range resp.Items {
			it := h.oracle[got.ItemKey]
			if it == nil {
				h.t.Fatalf("seed %d step %d ClaimBatch returned ghost item %s (fin=%v)", h.seed, h.stepNum, got.ItemID, got.Flags&queue.ItemFlagFinalize != 0)
			}
			if it.leased && !it.prov {
				h.t.Fatalf("seed %d step %d ClaimBatch double-leased item %s", h.seed, h.stepNum, got.ItemID)
			}
			if got.Pointer != it.ptr || got.AtMS != it.atMS || got.GroupID != it.groupID {
				h.t.Fatalf("seed %d step %d ClaimBatch metadata mismatch for %s: got ptr=%v at=%d gid=%x want ptr=%v at=%d gid=%x",
					h.seed, h.stepNum, got.ItemID, got.Pointer.BucketID, got.AtMS, got.GroupID[:4], it.ptr.BucketID, it.atMS, it.groupID[:4])
			}
			if !bytes.Equal(got.Payload, it.payload) {
				h.t.Fatalf("seed %d step %d ClaimBatch payload mismatch for %s: got len=%d want len=%d",
					h.seed, h.stepNum, got.ItemID, len(got.Payload), len(it.payload))
			}
			if (got.Flags & queue.ItemFlagFinalize) != (it.flags & queue.ItemFlagFinalize) {
				h.t.Fatalf("seed %d step %d ClaimBatch finalize flag mismatch for %s: got=%x want=%x",
					h.seed, h.stepNum, got.ItemID, got.Flags, it.flags)
			}
			it.leased = true
			it.prov = got.Provisional
			it.token = got.Token
			it.expiresMS = got.LeaseExpiresAtMS
			if !got.Provisional {
				h.oracleOnConfirmFinalizeOnEmpty(it)
			}
		}

	case "confirm":
		it := h.pickOracle(func(it *fuzzOracleItem) bool { return it.prov })
		if it == nil {
			return
		}
		resp, err := p.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemKey:    it.itemKey,
			Token:      it.token,
			LeaseTTLMS: fuzzLeaseMS,
			ClientID:   "w1",
		})
		if err != nil {
			if it.expiresMS <= now {
				return
			}
			h.t.Fatalf("seed %d step %d ConfirmLease(%s): %v", h.seed, h.stepNum, it.itemID, err)
		}
		it.prov = false
		it.token = resp.Token
		it.expiresMS = resp.LeaseExpiresAtMS
		h.oracleOnConfirmFinalizeOnEmpty(it)

	case "ack":
		it := h.pickOracle(firm)
		if it == nil {
			return
		}
		err := p.AckLease(ctx, AckLeaseReq{
			ItemKey:  it.itemKey,
			Token:    it.token,
			ClientID: "w1",
		})
		if err != nil {
			if it.expiresMS <= now {
				return
			}
			h.t.Fatalf("seed %d step %d AckLease(%s): %v", h.seed, h.stepNum, it.itemID, err)
		}
		h.oracleOnItemRemoved(it, now, "ack")

	case "ack_batch":
		its := h.sortedOracle(firm)
		if len(its) == 0 {
			return
		}
		k := min(len(its), 1+h.rng.Intn(4))
		// Shuffle selection slightly so we mix hot+cold, normal+finalize, pre-cut+post-cut.
		h.rng.Shuffle(len(its), func(i, j int) { its[i], its[j] = its[j], its[i] })
		its = its[:k]
		var req queue.AckLeaseBatchReq
		for _, it := range its {
			req.Items = append(req.Items, queue.AckLeaseReq{
				ItemIDHash:   it.itemKey,
				LeaseToken:   it.token.Token,
				LogicalToken: it.token,
				ClientID:     "w1",
			})
		}
		resp, err := p.AckLeaseBatch(ctx, req)
		if err != nil {
			h.t.Fatalf("seed %d step %d AckLeaseBatch: %v", h.seed, h.stepNum, err)
		}
		for i, it := range its {
			if rerr := resp.Results[i].Err; rerr != nil {
				if it.expiresMS <= now {
					continue
				}
				h.t.Fatalf("seed %d step %d AckLeaseBatch[%d](%s): %v", h.seed, h.stepNum, i, it.itemID, rerr)
			}
			h.oracleOnItemRemoved(it, now, "ackbatch")
		}

	case "requeue":
		it := h.pickOracle(firm)
		if it == nil {
			return
		}
		newAt := h.makeAtMS(h.rng.Intn(2) == 0)
		if h.rng.Intn(3) == 0 {
			newAt = it.atMS // same-AtMS in-place cold requeue path
		}
		req := RequeueReq{
			ItemKey:  it.itemKey,
			Token:    it.token,
			NewAtMS:  newAt,
			ClientID: "w1",
		}
		newPayload := it.payload
		if !it.isFinalize && h.rng.Intn(2) == 0 {
			newPayload = h.makePayload(fmt.Sprintf("rq:%d:", h.stepNum))
			req.ReplacePayload = true
			req.Payload = newPayload
		}
		if err := p.Requeue(ctx, req); err != nil {
			if it.expiresMS <= now {
				return
			}
			h.t.Fatalf("seed %d step %d Requeue(%s): %v", h.seed, h.stepNum, it.itemID, err)
		}
		it.leased = false
		it.atMS = newAt
		it.payload = newPayload

	case "unclaim_batch":
		// Group leased items by pointer so UnclaimAndPark exercises multi-item
		// batch unclaim (both keeping AtMS and rewriting AtMS to hot/cold!).
		byPtr := make(map[queue.PointerKey][]*fuzzOracleItem)
		for _, it := range h.sortedOracle(leased) {
			byPtr[it.ptr] = append(byPtr[it.ptr], it)
		}
		if len(byPtr) == 0 {
			return
		}
		var ptrs []queue.PointerKey
		for ptr := range byPtr {
			ptrs = append(ptrs, ptr)
		}
		ptr := ptrs[h.rng.Intn(len(ptrs))]
		its := byPtr[ptr]
		if len(its) > 4 {
			its = its[:4]
		}
		req := queue.UnclaimAndParkReq{
			Pointer:  ptr,
			ClientID: "w1",
		}
		for _, it := range its {
			req.Items = append(req.Items, queue.AckLeaseReq{
				ItemIDHash:   it.itemKey,
				LeaseToken:   it.token.Token,
				LogicalToken: it.token,
				ClientID:     "w1",
			})
		}
		if h.rng.Intn(2) == 0 {
			req.RequeueAtMS = h.makeAtMS(h.rng.Intn(2) == 0)
		}
		if h.rng.Intn(3) == 0 {
			req.ParkTTLMS = int64(200 + h.rng.Intn(2_500))
		}
		if err := p.UnclaimAndPark(ctx, req); err != nil {
			anyExpired := false
			for _, it := range its {
				if it.expiresMS <= now {
					anyExpired = true
					break
				}
			}
			if anyExpired {
				return
			}
			h.t.Fatalf("seed %d step %d UnclaimAndPark(n=%d): %v", h.seed, h.stepNum, len(its), err)
		}
		for _, it := range its {
			if req.RequeueAtMS > 0 && !it.prov {
				it.atMS = req.RequeueAtMS
			}
			it.leased = false
			it.prov = false
		}

	case "park_unpark":
		switch h.rng.Intn(3) {
		case 0:
			ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
			ttl := int64(200 + h.rng.Intn(3_000))
			if err := p.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: ttl}); err != nil {
				h.t.Fatalf("seed %d step %d ParkBucket: %v", h.seed, h.stepNum, err)
			}
		case 1:
			if _, _, err := p.UnparkExpiredLimit(ctx, now, 32); err != nil {
				h.t.Fatalf("seed %d step %d UnparkExpiredLimit: %v", h.seed, h.stepNum, err)
			}
		default:
			ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
			if err := p.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
				h.t.Fatalf("seed %d step %d WakeGroup: %v", h.seed, h.stepNum, err)
			}
		}

	case "cancel_item":
		it := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.isFinalize })
		if it == nil {
			return
		}
		if err := p.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    it.ptr,
			ItemIDHash: it.itemKey,
			GroupID:    it.groupID,
		}); err != nil {
			h.t.Fatalf("seed %d step %d CancelItem(%s): %v", h.seed, h.stepNum, it.itemID, err)
		}
		h.oracleOnItemRemoved(it, now, "cancelitem")

	case "cancel_group":
		// CancelGroup MUST cancel normal items of gid across all pointers,
		// MUST NOT cancel ItemFlagFinalize items, and triggers FinalizeOnEmpty
		// if gid is armed!
		if len(h.allGroups) == 0 {
			return
		}
		gid := h.allGroups[h.rng.Intn(len(h.allGroups))]
		// Prefer a group that currently has a finalize item or live items to maximize signal.
		if fin := h.pickOracle(func(it *fuzzOracleItem) bool { return it.isFinalize }); fin != nil && h.rng.Intn(2) == 0 {
			gid = fin.groupID
		}
		if err := p.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
			h.t.Fatalf("seed %d step %d CancelGroup: %v", h.seed, h.stepNum, err)
		}
		h.oracleOnCancelGroup(gid, now)

	case "cancel_pointer":
		ptr := h.ptrs[h.rng.Intn(len(h.ptrs))]
		if err := p.CancelPointer(ctx, ptr); err != nil {
			h.t.Fatalf("seed %d step %d CancelPointer: %v", h.seed, h.stepNum, err)
		}
		h.oracleOnCancelPointer(ptr, now)

	case "bulk_cancel":
		// Exercise BOTH full-range BulkCancel (0x7C|0x03 in coldstore) AND
		// windowed [StartMS, EndMS] BulkCancel, verifying ItemFlagFinalize
		// immunity and subsequent same-ID/same-AtMS re-enqueues!
		scopeL4 := h.ptrs[h.rng.Intn(len(h.ptrs))].Scope.L4
		req := queue.BulkCancelReq{
			GroupScope: scopeL4,
			StartMS:    0,
			EndMS:      math.MaxInt64,
		}
		if h.rng.Intn(2) == 0 {
			// Windowed BulkCancel targeting a specific group's ULID timestamp
			// (or a narrow historical window) so sibling groups in L4 survive.
			if cand := h.pickOracle(func(it *fuzzOracleItem) bool {
				return !it.isFinalize && it.ptr.Scope.L4 == scopeL4
			}); cand != nil {
				ts := groupTimestampMS(cand.groupID)
				req.StartMS = ts - 50
				req.EndMS = ts + 50
			} else {
				req.StartMS = now - 6_000
				req.EndMS = now - 500
			}
		}
		if err := p.BulkCancel(ctx, req); err != nil {
			h.t.Fatalf("seed %d step %d BulkCancel(start=%d end=%d): %v", h.seed, h.stepNum, req.StartMS, req.EndMS, err)
		}
		h.oracleOnBulkCancel(scopeL4, req.StartMS, req.EndMS, now)

	case "extend_lease":
		it := h.pickOracle(firm)
		if it == nil {
			return
		}
		ttlMS := int64(5_000 + h.rng.Intn(4_000))
		req := ExtendLeaseReq{
			ItemKey:       it.itemKey,
			Token:         it.token,
			NewLeaseTTLMS: ttlMS,
			ClientID:      "w1",
		}
		if h.rng.Intn(2) == 0 {
			expMS, err := p.ExtendLeaseWithExpiry(ctx, req)
			if err != nil {
				if it.expiresMS <= now {
					return
				}
				h.t.Fatalf("seed %d step %d ExtendLeaseWithExpiry(%s): %v", h.seed, h.stepNum, it.itemID, err)
			}
			it.expiresMS = expMS
		} else {
			if err := p.ExtendLease(ctx, req); err != nil {
				if it.expiresMS <= now {
					return
				}
				h.t.Fatalf("seed %d step %d ExtendLease(%s): %v", h.seed, h.stepNum, it.itemID, err)
			}
			it.expiresMS = now + ttlMS
		}

	case "commit_lease":
		// Atomic Ack + Enqueue (1-2 successors, mixed hot+cold, occasional
		// repeated dead ID != acked item, FinalizeOnEmpty=false).
		it := h.pickOracle(firm)
		if it == nil {
			return
		}
		nNext := 1 + h.rng.Intn(2)
		nextReqs := make([]queue.EnqueueReq, 0, nNext)
		batchKeys := map[queue.ItemKey]struct{}{it.itemKey: {}}
		for i := 0; i < nNext; i++ {
			var req queue.EnqueueReq
			if i == 0 && len(h.deadHistory) > 0 && h.rng.Intn(3) == 0 {
				d := h.deadHistory[h.rng.Intn(len(h.deadHistory))]
				if _, live := h.oracle[d.itemKey]; !live && d.itemKey != it.itemKey {
					atMS := d.atMS
					if h.rng.Intn(2) == 0 {
						atMS = h.makeAtMS(h.rng.Intn(2) == 0)
					}
					req = queue.EnqueueReq{
						Pointer: d.ptr,
						ItemID:  bytes.Clone(d.itemID),
						GroupID: d.groupID,
						AtMS:    atMS,
						Payload: h.makePayload(fmt.Sprintf("clre:%d:", h.stepNum)),
					}
				}
			}
			if len(req.ItemID) == 0 {
				req = h.buildNewEnqueueReq(i%2 == 1)
				req.FinalizeOnEmpty = false // CommitLease rejects FinalizeOnEmpty on successors.
				// Sometimes keep successor in same GroupID+Scope to exercise CommitLeaseKeepsRunAlive!
				if !it.isFinalize && h.rng.Intn(2) == 0 {
					req.Pointer = it.ptr
					req.GroupID = it.groupID
				}
			}
			k := queue.HashItemID(req.ItemID)
			if _, dup := batchKeys[k]; dup {
				continue
			}
			batchKeys[k] = struct{}{}
			nextReqs = append(nextReqs, req)
		}
		resps, err := p.CommitLease(ctx, CommitLeaseReq{
			Ack: AckLeaseReq{
				ItemKey:  it.itemKey,
				Token:    it.token,
				ClientID: "w1",
			},
			Next: nextReqs,
		})
		if err != nil {
			if it.expiresMS <= now {
				return
			}
			h.t.Fatalf("seed %d step %d CommitLease(%s): %v", h.seed, h.stepNum, it.itemID, err)
		}
		h.oracleOnCommitLease(it, nextReqs, resps, now)

	case "mutate_by_id":
		// Exercise MutateItemByID on BOTH normal items AND unleased ItemFlagFinalize
		// items (including cold finalize reschedules and rejected finalize deletes!).
		var it *fuzzOracleItem
		if fin := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.leased && it.isFinalize }); fin != nil && h.rng.Intn(2) == 0 {
			it = fin
		} else {
			it = h.pickOracle(func(it *fuzzOracleItem) bool { return !it.leased })
		}
		if it == nil {
			return
		}
		req := queue.MutateItemByIDReq{
			ItemIDHash:   it.itemKey,
			Pointer:      &it.ptr,
			UnleasedOnly: true,
		}
		if h.rng.Intn(4) == 0 {
			req.Delete = true
		} else {
			// For finalize items, bias toward direct-cold AtMS so cold finalize
			// rewrite + CancelGroup immunity is exercised directly.
			routeCold := h.rng.Intn(2) == 0 || it.isFinalize
			newAt := h.makeAtMS(routeCold)
			if newAt == it.atMS {
				newAt += 500
			}
			req.HasAtMS = true
			req.NewAtMS = newAt
		}
		err := p.MutateItemByID(ctx, req)
		if it.isFinalize && req.Delete {
			if !errors.Is(err, queue.ErrNotFound) {
				h.t.Fatalf("seed %d step %d MutateItemByID(Delete finalize %s): expected ErrNotFound, got %v", h.seed, h.stepNum, it.itemID, err)
			}
			return
		}
		if err != nil {
			h.t.Fatalf("seed %d step %d MutateItemByID(%s fin=%v): %v", h.seed, h.stepNum, it.itemID, it.isFinalize, err)
		}
		if req.Delete {
			h.oracleOnItemRemoved(it, now, "mutate_delete")
		} else {
			it.atMS = req.NewAtMS
		}

	case "advance_scavenge":
		h.clk.Advance(time.Duration(1_000+h.rng.Intn(4_500)) * time.Millisecond)
		now = h.clk.NowMS()
		if _, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
			h.t.Fatalf("seed %d step %d Scavenge: %v", h.seed, h.stepNum, err)
		}
		if _, _, err := p.UnparkExpiredLimit(ctx, now, 100_000); err != nil {
			h.t.Fatalf("seed %d step %d UnparkExpiredLimit: %v", h.seed, h.stepNum, err)
		}
		for _, it := range h.sortedOracle(leased) {
			if it.expiresMS > now {
				continue
			}
			if !it.prov {
				it.atMS = now
			}
			it.leased = false
			it.prov = false
		}

	case "try_reclaim":
		p.TryReclaimBytes(int64(1+h.rng.Intn(4)) << 12)

	case "gc_seal":
		// Exercise Seal + RunMaintenanceGC(RelocateLiveRatio=0.99) BOTH when
		// PendingCutSize() > 0 (before checkpoint) and after checkpoint!
		h.runGCAndSeal(fmt.Sprintf("step%d-gc", h.stepNum))

	case "checkpoint":
		if _, err := p.Checkpoint(ctx); err != nil {
			h.t.Fatalf("seed %d step %d Checkpoint: %v", h.seed, h.stepNum, err)
		}
		h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, fmt.Sprintf("step%d-ckpt", h.stepNum))

	case "ckpt_retry_and_cutgen":
		if h.rng.Intn(2) == 0 {
			// Mode A (SC-P0-1): Live Phase 2c failure (beforeCommitCutHook returns
			// context.DeadlineExceeded once) -> interleave live mutation while
			// inFlightCut is pinned (verifying BeginCheckpointCut refuses overwrite)
			// -> live retry Checkpoint() WITHOUT crashing!
			hookFired := false
			p.beforeCommitCutHook = func() error {
				hookFired = true
				return context.DeadlineExceeded
			}
			_, err := p.Checkpoint(ctx)
			p.beforeCommitCutHook = nil
			if hookFired {
				if !errors.Is(err, context.DeadlineExceeded) {
					h.t.Fatalf("seed %d step %d live Phase 2c failure: expected DeadlineExceeded, got %v", h.seed, h.stepNum, err)
				}
				if !h.cstore.HasInFlightCut() {
					h.t.Fatalf("seed %d step %d expected HasInFlightCut()==true after Phase 2c failure", h.seed, h.stepNum)
				}
				if _, berr := h.cstore.BeginCheckpointCut(uint64(p.AppliedSeq())); !errors.Is(berr, coldstore.ErrCheckpointCutInFlight) {
					h.t.Fatalf("seed %d step %d BeginCheckpointCut with active inFlightCut: got %v, want ErrCheckpointCutInFlight", h.seed, h.stepNum, berr)
				}
				// Interleave a live cold enqueue while inFlightCut is pinned!
				req := h.buildNewEnqueueReq(true)
				resp, eerr := p.Enqueue(ctx, req)
				if eerr != nil {
					h.t.Fatalf("seed %d step %d interleaved Enqueue while inFlightCut pinned: %v", h.seed, h.stepNum, eerr)
				}
				h.oracleOnEnqueue(req, uint64(resp.Seq))
				h.assertFullStorageInvariants(fuzzPhaseSteady, fmt.Sprintf("step%d-phase2c-failed-interleaved", h.stepNum))
			} else if err != nil {
				h.t.Fatalf("seed %d step %d live Phase 2c noop Checkpoint err: %v", h.seed, h.stepNum, err)
			}
			// Retry Checkpoint() live (must drain inFlightCut first, then commit cleanly!).
			if _, err := p.Checkpoint(ctx); err != nil {
				h.t.Fatalf("seed %d step %d live retry Checkpoint after Phase 2c failure: %v", h.seed, h.stepNum, err)
			}
			h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, fmt.Sprintf("step%d-phase2c-retried", h.stepNum))
		} else {
			// Mode B: Repeated Checkpoint() at unchanged appliedSeq after
			// TryReclaimBytes, exercising monotonic AppliedCutGen!
			if _, err := p.Checkpoint(ctx); err != nil {
				h.t.Fatalf("seed %d step %d cutgen Checkpoint #1: %v", h.seed, h.stepNum, err)
			}
			seqBefore := p.AppliedSeq()
			genBefore := h.cstore.AppliedCutGen()
			p.TryReclaimBytes(64 << 10)
			if p.AppliedSeq() != seqBefore {
				h.t.Fatalf("seed %d step %d expected unchanged AppliedSeq across TryReclaimBytes", h.seed, h.stepNum)
			}
			if _, err := p.Checkpoint(ctx); err != nil {
				h.t.Fatalf("seed %d step %d cutgen Checkpoint #2 (unchanged appliedSeq=%d): %v", h.seed, h.stepNum, seqBefore, err)
			}
			if gotGen := h.cstore.AppliedCutGen(); gotGen < genBefore {
				h.t.Fatalf("seed %d step %d AppliedCutGen regressed: %d < %d", h.seed, h.stepNum, gotGen, genBefore)
			}
			h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, fmt.Sprintf("step%d-cutgen-ckpt2", h.stepNum))
		}

	case "crash_reopen":
		lowMem := h.rng.Intn(3) == 0
		h.crashAndReopen(lowMem, fmt.Sprintf("step%d-crash(lm=%v)", h.stepNum, lowMem))

	case "crash_mid_ckpt":
		lowMem := h.rng.Intn(2) == 0
		secondCrash := h.rng.Intn(2) == 0
		h.checkpointAndCrashBeforeCommitCut(lowMem, secondCrash, fmt.Sprintf("step%d-midcut", h.stepNum))

	case "crash_double_lowmem":
		secondLowMem := h.rng.Intn(2) == 0
		flushBetween := h.rng.Intn(2) == 0
		h.crashDoubleLowMem(secondLowMem, flushBetween, fmt.Sprintf("step%d-double-lm", h.stepNum))
	}

	// Verify invariants after mutating/maintenance steps!
	if opName != "checkpoint" && opName != "ckpt_retry_and_cutgen" && opName != "gc_seal" &&
		opName != "crash_reopen" && opName != "crash_mid_ckpt" && opName != "crash_double_lowmem" {
		h.assertFullStorageInvariants(fuzzPhaseSteady, fmt.Sprintf("step%d-%s", h.stepNum, opName))
	}
}

func (h *singleCutFuzzHarness) runGCAndSeal(tag string) {
	h.t.Helper()
	// Seal active segments so RunMaintenanceGC immediately considers them for
	// RelocateSegment and recycling — even while pendingCut is uncommitted!
	if h.rng.Intn(2) == 0 {
		if err := h.cstore.FlushAndSeal(h.ctx); err != nil {
			h.t.Fatalf("seed %d step %d (%s): FlushAndSeal: %v", h.seed, h.stepNum, tag, err)
		}
	} else {
		for _, seg := range h.clog.ListSegments() {
			if !seg.Sealed {
				if _, _, err := h.clog.Seal(seg.StreamKind); err != nil {
					h.t.Fatalf("seed %d step %d (%s): coldlog.Seal(%d): %v", h.seed, h.stepNum, tag, seg.StreamKind, err)
				}
			}
		}
	}
	h.clk.Advance(2 * time.Second)
	if _, err := h.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio:   0.99,
		MaxRelocateSegments: 8,
		SealIdleAge:         time.Second,
	}); err != nil {
		h.t.Fatalf("seed %d step %d (%s): RunMaintenanceGC: %v", h.seed, h.stepNum, tag, err)
	}
	h.assertFullStorageInvariants(fuzzPhaseSteady, tag+"/post-gc")
}

// --- Strict Per-Step Raw-Storage Invariant Checker ---

func (h *singleCutFuzzHarness) assertFullStorageInvariants(phase fuzzCheckPhase, where string) {
	h.t.Helper()
	p := h.part
	ctx := h.ctx
	fail := func(format string, args ...any) {
		h.t.Helper()
		h.t.Fatalf("INVARIANT VIOLATION [seed=%d step=%d phase=%d where=%s]: "+format,
			append([]any{h.seed, h.stepNum, phase, where}, args...)...)
	}

	// =========================================================================
	// 1. Raw Pebble 0x79 <-> 0x7B <-> 0x7A exact bijection + 0x7C meta audit
	// =========================================================================
	type orderCoord struct {
		qid  uint64
		atMS int64
		key  queue.ItemKey
	}
	type exactCoord struct {
		qid    uint64
		key    queue.ItemKey
		enqSeq uint64
	}
	type eligCoord struct {
		atMS int64
		qid  uint64
	}
	orderRows := make(map[orderCoord]coldstore.OrderValue)
	exactRows := make(map[exactCoord]coldstore.ExactItemValue)
	eligRows := make(map[eligCoord]uint32)
	orderBucketCnt := make(map[eligCoord]uint32)
	type groupCoord struct {
		groupID [16]byte
		qid     uint64
		key     queue.ItemKey
		enqSeq  uint64
	}
	groupRows := make(map[groupCoord]struct{})
	pebbleBulkCancels := make(map[uint64]uint64) // qid -> maxCancelSeq
	pebbleWinBulkCancels := make(map[uint64][]coldstore.WindowedBulkCancel)
	var rawAppliedCutSeq uint64
	var rawAppliedCutGen uint64
	hasRawAppliedCutSeq := false

	it, err := h.memPart.NewIter([]byte{coldstore.FamilyGroup}, []byte{coldstore.FamilyMeta + 1})
	if err != nil {
		fail("NewIter raw Pebble: %v", err)
	}
	for ok := it.First(); ok; ok = it.Next() {
		k := it.LogicalKey()
		if len(k) == 0 {
			_ = it.Close()
			fail("empty logical key in Pebble")
		}
		switch k[0] {
		case coldstore.FamilyGroup:
			gid, qid, ik, enqSeq, derr := coldstore.DecodeGroupItemKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeGroupItemKey: %v", derr)
			}
			groupRows[groupCoord{groupID: gid, qid: qid, key: ik, enqSeq: enqSeq}] = struct{}{}

		case coldstore.FamilyOrder:
			qid, atMS, ik, derr := coldstore.DecodeOrderKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeOrderKey: %v", derr)
			}
			ov, verr := coldstore.DecodeOrderVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeOrderVal: %v", verr)
			}
			orderRows[orderCoord{qid: qid, atMS: atMS, key: ik}] = ov
			orderBucketCnt[eligCoord{atMS: atMS, qid: qid}]++

		case coldstore.FamilyEligibility:
			atMS, qid, derr := coldstore.DecodeEligibilityKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeEligibilityKey: %v", derr)
			}
			cnt, _, _, verr := coldstore.DecodeEligibilityVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeEligibilityVal: %v", verr)
			}
			eligRows[eligCoord{atMS: atMS, qid: qid}] = cnt

		case coldstore.FamilyExactItem:
			ik, enqSeq, derr := coldstore.DecodeExactItemKey(k)
			if derr != nil {
				_ = it.Close()
				fail("DecodeExactItemKey: %v", derr)
			}
			ev, verr := coldstore.DecodeExactItemVal(it.Value())
			if verr != nil {
				_ = it.Close()
				fail("DecodeExactItemVal: %v", verr)
			}
			exactRows[exactCoord{qid: ev.QueueID, key: ik, enqSeq: enqSeq}] = ev

		case coldstore.FamilyMeta:
			if len(k) < 2 {
				continue
			}
			switch k[1] {
			case 0x02:
				_ = it.Close()
				fail("unexpected removed 0x7C|0x02 group cancel tombstone in Pebble")
			case coldstore.MetaSubtypeBulkCancel:
				qid, derr := coldstore.DecodeBulkCancelKey(k)
				if derr != nil {
					_ = it.Close()
					fail("DecodeBulkCancelKey: %v", derr)
				}
				seq, verr := coldstore.DecodeCancelVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeCancelVal(bulk): %v", verr)
				}
				pebbleBulkCancels[qid] = seq
			case coldstore.MetaSubtypeWindowedBulkCancel:
				qid, cSeq, derr := coldstore.DecodeWindowedBulkCancelKey(k)
				if derr != nil {
					_ = it.Close()
					fail("DecodeWindowedBulkCancelKey: %v", derr)
				}
				startMS, endMS, verr := coldstore.DecodeWindowedBulkCancelVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeWindowedBulkCancelVal: %v", verr)
				}
				pebbleWinBulkCancels[qid] = append(pebbleWinBulkCancels[qid], coldstore.WindowedBulkCancel{
					QueueID:   qid,
					CancelSeq: cSeq,
					StartMS:   startMS,
					EndMS:     endMS,
				})
			case coldstore.MetaSubtypeAppliedCutSeq:
				cutSeq, cutGen, verr := coldstore.DecodeAppliedCutMetaVal(it.Value())
				if verr != nil {
					_ = it.Close()
					fail("DecodeAppliedCutMetaVal(0x7C|0x08): %v", verr)
				}
				rawAppliedCutSeq = cutSeq
				rawAppliedCutGen = cutGen
				hasRawAppliedCutSeq = true
			}
		}
	}
	if ierr := it.Error(); ierr != nil {
		_ = it.Close()
		fail("raw Pebble iter error: %v", ierr)
	}
	_ = it.Close()

	// 1a. Every 0x79 row MUST have an exact matching 0x7B row (with matching QueueID & 16B GroupID).
	for oc, ov := range orderRows {
		ec := exactCoord{qid: oc.qid, key: oc.key, enqSeq: ov.EnqueueSeq}
		ev, ok := exactRows[ec]
		if !ok {
			fail("orphan 0x79 order row without 0x7B exact row: qid=%d atMS=%d key=%x enqSeq=%d",
				oc.qid, oc.atMS, oc.key[:4], ov.EnqueueSeq)
		}
		if ev.AtMS != oc.atMS || ev.Ref != ov.Ref || ev.Flags != ov.Flags || ev.GroupID != ov.GroupID {
			fail("0x79 <-> 0x7B value mismatch for qid=%d key=%x enqSeq=%d: order=(at=%d ref=%+v flags=%x g=%x) exact=(at=%d ref=%+v flags=%x g=%x)",
				oc.qid, oc.key[:4], ov.EnqueueSeq,
				oc.atMS, ov.Ref, ov.Flags, ov.GroupID[:4],
				ev.AtMS, ev.Ref, ev.Flags, ev.GroupID[:4])
		}
	}

	// 1a-group. Strict 0x78 <-> 0x7B bijection: every 0x7B row with non-zero
	// GroupID MUST have an exact matching 0x78 row, and every 0x78 row MUST
	// have an exact matching 0x7B row with matching GroupID & QueueID.
	for ec, ev := range exactRows {
		if ev.GroupID == ([16]byte{}) {
			continue
		}
		gc := groupCoord{groupID: ev.GroupID, qid: ec.qid, key: ec.key, enqSeq: ec.enqSeq}
		if _, ok := groupRows[gc]; !ok {
			fail("missing 0x78 group row for 0x7B exact row: gid=%x qid=%d key=%x enqSeq=%d",
				ev.GroupID[:4], ec.qid, ec.key[:4], ec.enqSeq)
		}
	}
	for gc := range groupRows {
		ec := exactCoord{qid: gc.qid, key: gc.key, enqSeq: gc.enqSeq}
		ev, ok := exactRows[ec]
		if !ok || ev.GroupID != gc.groupID {
			fail("orphan 0x78 group row without matching 0x7B exact row: gid=%x qid=%d key=%x enqSeq=%d (ok=%v evGid=%x)",
				gc.groupID[:4], gc.qid, gc.key[:4], gc.enqSeq, ok, ev.GroupID[:4])
		}
	}

	// 1b. Every live (non-scope-canceled) 0x7B row MUST have an exact matching
	// 0x79 row. A scope-canceled 0x7B row (covered by durable Pebble 0x7C|0x03
	// or 0x7C|0x05 bulk cancel, or a tracker windowed BulkCancel) is swept
	// lazily and may be shadowed or have its shared 0x79 key deleted after a
	// newer generation at the same (qid, atMS, key) overwrites and later deletes
	// that 0x79 key (matching QueueSingleCut.tla ExactIndexSymmetry).
	isWindowedBulkCanceledRow := func(ec exactCoord, ev coldstore.ExactItemValue) bool {
		if ev.Flags&queue.ItemFlagFinalize != 0 {
			return false
		}
		for _, wbc := range pebbleWinBulkCancels[ec.qid] {
			if wbc.Matches(ev.GroupID, ec.enqSeq, ev.Flags) {
				return true
			}
		}
		if !p.tracker.hasAnyGroupOrBulkAtomic.Load() {
			return false
		}
		for _, ptr := range h.ptrs {
			if p.tracker.isCanceled(ec.key, ev.GroupID, ptr.Scope.L4, ec.enqSeq) {
				return true
			}
		}
		return false
	}
	for ec, ev := range exactRows {
		coveredByCancel := ev.Flags&queue.ItemFlagFinalize == 0 &&
			pebbleBulkCancels[ec.qid] >= ec.enqSeq
		oc := orderCoord{qid: ec.qid, atMS: ev.AtMS, key: ec.key}
		ov, ok := orderRows[oc]
		if !ok {
			if coveredByCancel || isWindowedBulkCanceledRow(ec, ev) {
				continue
			}
			fail("orphan 0x7B exact row without 0x79 order row: qid=%d key=%x enqSeq=%d atMS=%d coveredByCancel=%v",
				ec.qid, ec.key[:4], ec.enqSeq, ev.AtMS, coveredByCancel)
		}
		if ov.EnqueueSeq != ec.enqSeq {
			if !(ov.EnqueueSeq > ec.enqSeq && (coveredByCancel || isWindowedBulkCanceledRow(ec, ev))) {
				fail("0x7B exact row seq mismatch against 0x79: qid=%d key=%x exactSeq=%d orderSeq=%d atMS=%d coveredByCancel=%v",
					ec.qid, ec.key[:4], ec.enqSeq, ov.EnqueueSeq, ev.AtMS, coveredByCancel)
			}
		}
	}

	// 1c. Exact 0x7A <-> 0x79 bucket count bijection (zero 0x7A drift).
	for bucket, wantCnt := range orderBucketCnt {
		gotCnt, ok := eligRows[bucket]
		if !ok || gotCnt != wantCnt {
			fail("0x7A eligibility mismatch for (atMS=%d, qid=%d): got=%d (ok=%v) want=%d",
				bucket.atMS, bucket.qid, gotCnt, ok, wantCnt)
		}
	}
	for bucket, gotCnt := range eligRows {
		if wantCnt := orderBucketCnt[bucket]; wantCnt == 0 || gotCnt != wantCnt {
			fail("orphan/drifted 0x7A eligibility bucket (atMS=%d, qid=%d): got=%d want=%d",
				bucket.atMS, bucket.qid, gotCnt, wantCnt)
		}
	}

	// =========================================================================
	// 2. Allocator & watermark monotonicity
	// =========================================================================
	maxKnownQIDSeq := desc.QueueIDSeqNum(p.cold.MaxKnownQueueID())
	if gotHW := p.qidSeq.HighWater(); gotHW < maxKnownQIDSeq {
		fail("qidSeq high-water regression: qidSeq.HighWater()=%d < MaxKnownQueueID seq=%d", gotHW, maxKnownQIDSeq)
	}

	ckptSeq := uint64(p.CheckpointSeq())
	appliedCutSeq := p.cold.AppliedCutSeq()
	appliedCutGen := p.cold.AppliedCutGen()
	if appliedCutSeq > ckptSeq {
		fail("AppliedCutSeq (%d) advanced ahead of checkpointSeq (%d)", appliedCutSeq, ckptSeq)
	}
	if hasRawAppliedCutSeq && (rawAppliedCutSeq != appliedCutSeq || rawAppliedCutGen != appliedCutGen) {
		fail("raw Pebble 0x7C|0x08 (seq=%d gen=%d) != coldstore (seq=%d gen=%d)",
			rawAppliedCutSeq, rawAppliedCutGen, appliedCutSeq, appliedCutGen)
	}

	// Durable Pebble 0x7C bulk cancels must NEVER exceed checkpointSeq.
	for qid, cseq := range pebbleBulkCancels {
		if cseq > ckptSeq {
			fail("Pebble 0x7C|0x03 bulkCancel qid=%d has seq=%d > checkpointSeq=%d", qid, cseq, ckptSeq)
		}
	}

	switch phase {
	case fuzzPhasePostReopenBeforeReplay:
		if p.hasCheckpointed {
			if appliedCutSeq != ckptSeq {
				fail("post-reopen AppliedCutSeq=%d != checkpointSeq=%d", appliedCutSeq, ckptSeq)
			}
		} else if appliedCutSeq != 0 {
			fail("post-reopen without checkpoint expected AppliedCutSeq=0, got %d", appliedCutSeq)
		}
	case fuzzPhasePostCheckpoint:
		if p.PendingCutSize() != 0 || p.cold.PendingCutSize() != 0 {
			fail("post-checkpoint PendingCutSize non-zero: part=%d cold=%d", p.PendingCutSize(), p.cold.PendingCutSize())
		}
		if p.hasCheckpointed && appliedCutSeq != ckptSeq {
			fail("post-checkpoint AppliedCutSeq=%d != checkpointSeq=%d", appliedCutSeq, ckptSeq)
		}
		if p.tracker.hasDirtyColdCancelQIDs() {
			fail("post-checkpoint dirtyColdCancelQIDs not empty")
		}
	}

	// Verify exact parkedIndex heap/atomic/descriptor bijection after every step!
	p.commitMu.Lock()
	var descParkedCount int64
	var descMinWake int64 = math.MaxInt64
	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			dh, d, ok := st.store.LookupByID(qid)
			if !ok || !d.HasFlag(desc.FlagParked) {
				continue
			}
			ptr, hasPtr := st.store.PointerKeyFor(d)
			if !hasPtr {
				st.mu.Unlock()
				p.commitMu.Unlock()
				fail("parked descriptor qid=%d missing PointerKey", qid)
			}
			ps, hasPark := st.store.GetParkSide(dh)
			if !hasPark {
				st.mu.Unlock()
				p.commitMu.Unlock()
				fail("parked descriptor qid=%d missing ParkSide", qid)
			}
			heapWake, inHeap := p.parked.Lookup(ptr)
			if !inHeap || heapWake != ps.WakeAtMS {
				st.mu.Unlock()
				p.commitMu.Unlock()
				fail("parkedIndex mismatch for ptr=%v: inHeap=%v heapWake=%d descWake=%d", ptr.BucketID, inHeap, heapWake, ps.WakeAtMS)
			}
			descParkedCount++
			if ps.WakeAtMS < descMinWake {
				descMinWake = ps.WakeAtMS
			}
		}
		st.mu.Unlock()
	}
	heapLen := p.parked.Len()
	heapMin := p.parked.EarliestWakeMS()
	p.commitMu.Unlock()
	if heapLen != descParkedCount || p.liveParkedPtrs.Load() != descParkedCount {
		fail("parked count mismatch: heap=%d atomic=%d descs=%d", heapLen, p.liveParkedPtrs.Load(), descParkedCount)
	}
	if heapMin != descMinWake || p.earliestParkWakeMS.Load() != descMinWake {
		fail("earliestParkWakeMS mismatch: heap=%d atomic=%d descs=%d", heapMin, p.earliestParkWakeMS.Load(), descMinWake)
	}

	// =========================================================================
	// 3. In-memory descriptor & counter parity + Cold payload readability/CRC
	// =========================================================================
	leases := p.inProg.SnapshotAll()
	leasesByPtr := make(map[queue.PointerKey]int)
	leaseByKey := make(map[queue.ItemKey]InProgEntry, len(leases))
	for _, e := range leases {
		leasesByPtr[e.Pointer]++
		leaseByKey[e.ItemKey] = e
	}

	dirtyCancelQIDs := make(map[uint64]bool)
	for _, packed := range p.tracker.peekDirtyColdCancelBatch(1 << 20) {
		_, qid := unpackQID(packed)
		dirtyCancelQIDs[qid] = true
	}

	type liveDescSnap struct {
		ptr       queue.PointerKey
		qid       uint64
		hotLen    uint32
		coldCount uint32
		inProgCnt uint32
		hotItems  []desc.HotItem
	}
	liveDescs := make(map[uint64]liveDescSnap)
	livePtrToQID := make(map[queue.PointerKey]uint64)

	for i := range p.stripes {
		st := &p.stripes[i]
		st.mu.Lock()
		for qid := range st.liveQIDs {
			dh, d, ok := st.store.LookupByID(qid)
			if !ok {
				st.mu.Unlock()
				fail("stripe %d liveQIDs contains qid=%d missing from desc.Store", i, qid)
			}
			ptr, ptrOK := st.store.PointerKey(dh)
			if !ptrOK {
				st.mu.Unlock()
				fail("stripe %d qid=%d missing PointerKey", i, qid)
			}
			var hotItems []desc.HotItem
			_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
				hotItems = append(hotItems, hi)
				return true
			})
			if uint32(len(hotItems)) != d.HotLen() {
				st.mu.Unlock()
				fail("pointer %v HotLen=%d != actual ForEachHot count=%d", ptr.BucketID, d.HotLen(), len(hotItems))
			}
			liveDescs[qid] = liveDescSnap{
				ptr:       ptr,
				qid:       qid,
				hotLen:    d.HotLen(),
				coldCount: d.ColdCount(),
				inProgCnt: d.InProgCount(),
				hotItems:  hotItems,
			}
			livePtrToQID[ptr] = qid
		}
		st.mu.Unlock()
	}

	// Verify every inProg lease belongs to a live descriptor and counts match.
	for ptr, wantIP := range leasesByPtr {
		qid, ok := livePtrToQID[ptr]
		if !ok {
			fail("inProg has %d leases on pointer %v with no live descriptor", wantIP, ptr.BucketID)
		}
		if gotIP := int(liveDescs[qid].inProgCnt); gotIP != wantIP {
			fail("pointer %v InProgCount=%d != actual inProg entries=%d", ptr.BucketID, gotIP, wantIP)
		}
	}
	for _, ds := range liveDescs {
		if wantIP := leasesByPtr[ds.ptr]; int(ds.inProgCnt) != wantIP {
			fail("pointer %v InProgCount=%d != actual inProg entries=%d", ds.ptr.BucketID, ds.inProgCnt, wantIP)
		}
	}

	// Verify groupPtrs index only references live descriptors.
	p.tracker.mu.Lock()
	for gid, ent := range p.tracker.groupPtrs {
		if ent.firstCount > 0 {
			if _, ok := liveDescs[ent.firstQID]; !ok {
				p.tracker.mu.Unlock()
				fail("groupPtrs[%x] references dead qid=%d (count=%d)", gid[:4], ent.firstQID, ent.firstCount)
			}
		}
		for qid, cnt := range ent.overflow {
			if cnt > 0 {
				if _, ok := liveDescs[qid]; !ok {
					p.tracker.mu.Unlock()
					fail("groupPtrs[%x] overflow references dead qid=%d (count=%d)", gid[:4], qid, cnt)
				}
			}
		}
	}
	p.tracker.mu.Unlock()

	// Collect all visible cold items per live descriptor, verify ColdCount, and
	// verify EVERY cold item payload is readable & CRC-valid via ReadPayloadBatch!
	type observedItem struct {
		ptr        queue.PointerKey
		qid        uint64
		itemKey    queue.ItemKey
		groupID    [16]byte
		atMS       int64
		payload    []byte
		flags      uint16
		leased     bool
		token      queue.LogicalLeaseToken
		tierSource string
	}
	observed := make(map[queue.ItemKey]observedItem)

	recordObserved := func(obs observedItem) {
		if prev, dup := observed[obs.itemKey]; dup {
			fail("duplicate live item %x found in both %s (at=%d) and %s (at=%d)",
				obs.itemKey[:4], prev.tierSource, prev.atMS, obs.tierSource, obs.atMS)
		}
		observed[obs.itemKey] = obs
	}

	for qid, ds := range liveDescs {
		// 3a. Hot items
		for _, hi := range ds.hotItems {
			raw, ok := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef))
			if !ok {
				fail("hot item %x on pointer %v missing Arena bytes", hi.ItemKey[:4], ds.ptr.BucketID)
			}
			body, berr := decodeItemBody(raw)
			if berr != nil {
				fail("hot item %x decodeItemBody: %v", hi.ItemKey[:4], berr)
			}
			if body.GroupID != ([16]byte{}) && p.tracker.groupPtrCountFor(body.GroupID, qid) == 0 {
				fail("hot item %x group=%x missing from groupPtrs for qid=%d", hi.ItemKey[:4], body.GroupID[:4], qid)
			}
			recordObserved(observedItem{
				ptr:        ds.ptr,
				qid:        qid,
				itemKey:    hi.ItemKey,
				groupID:    body.GroupID,
				atMS:       hi.AtMS,
				payload:    body.Payload,
				flags:      body.Flags,
				tierSource: "hot",
			})
		}

		// 3b. Visible cold items via ScanDueOrder + ReadPayloadBatch CRC check
		coldItems, serr := p.cold.ScanDueOrder(ctx, qid, math.MaxInt64, 1<<20)
		if serr != nil {
			fail("ScanDueOrder(qid=%d): %v", qid, serr)
		}
		leasedInVisible := 0
		windowCanceledInVisible := 0
		refs := make([]coldlog.PayloadRef, 0, len(coldItems))
		for _, ci := range coldItems {
			refs = append(refs, ci.Ref)
			if ip, isIP := leaseByKey[ci.ItemKey]; isIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
				leasedInVisible++
			}
		}

		if len(refs) > 0 {
			lease, rerr := p.cold.ReadPayloadBatch(ctx, tenantIDFromL1(ds.ptr.Scope.L1), refs)
			if rerr != nil {
				fail("ReadPayloadBatch(ptr=%v qid=%d n=%d) FAILED (GC premature unlink or CRC error?): %v",
					ds.ptr.BucketID, qid, len(refs), rerr)
			}
			for i, ci := range coldItems {
				body, berr := decodeItemBody(lease.Payload(i))
				if berr != nil {
					lease.Release()
					fail("cold item %x (seq=%d ref=%+v) decodeItemBody: %v", ci.ItemKey[:4], ci.EnqueueSeq, ci.Ref, berr)
				}
				if ip, isIP := leaseByKey[ci.ItemKey]; isIP && ip.IsCold && ip.QueueID == qid && ip.EnqueueSeq == ci.EnqueueSeq {
					continue // Will be verified in the inProg loop below.
				}
				// Windowed BulkCancel does not install a per-QID 0x7C|0x03 marker
				// in coldstore; its cold rows are filtered by tracker.isCanceled
				// (and excluded from ColdCount on reconcileDirtyColdCancelQIDsLocked).
				if !isFinalizeItem(body.Flags, ds.ptr, body.GroupID, ci.ItemKey) &&
					p.tracker.isCanceled(ci.ItemKey, body.GroupID, ds.ptr.Scope.L4, ci.EnqueueSeq) {
					windowCanceledInVisible++
					continue
				}
				if body.GroupID != ([16]byte{}) && p.tracker.groupPtrCountFor(body.GroupID, qid) == 0 {
					lease.Release()
					fail("cold item %x group=%x missing from groupPtrs for qid=%d", ci.ItemKey[:4], body.GroupID[:4], qid)
				}
				recordObserved(observedItem{
					ptr:        ds.ptr,
					qid:        qid,
					itemKey:    ci.ItemKey,
					groupID:    body.GroupID,
					atMS:       ci.AtMS,
					payload:    bytes.Clone(body.Payload),
					flags:      body.Flags,
					tierSource: "cold",
				})
			}
			lease.Release()
		}

		visibleUnleased := len(coldItems) - leasedInVisible - windowCanceledInVisible
		if dirtyCancelQIDs[qid] {
			if int(ds.coldCount) < visibleUnleased {
				fail("dirty pointer %v qid=%d ColdCount=%d UNDER-counted vs visibleUnleased=%d",
					ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased)
			}
		} else if windowCanceledInVisible > 0 && phase == fuzzPhasePostReopenBeforeReplay {
			// Immediately after reopen before reconcileDirtyColdCancelQIDsLocked,
			// ColdCount may include windowed-canceled rows awaiting reconcile.
			if int(ds.coldCount) < visibleUnleased {
				fail("post-reopen pointer %v qid=%d ColdCount=%d UNDER-counted vs visibleUnleased=%d",
					ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased)
			}
		} else {
			if int(ds.coldCount) != visibleUnleased {
				fail("pointer %v qid=%d ColdCount=%d != visibleUnleased=%d (scan=%d leased=%d winCanceled=%d)",
					ds.ptr.BucketID, qid, ds.coldCount, visibleUnleased, len(coldItems), leasedInVisible, windowCanceledInVisible)
			}
		}
	}

	// 3c. Active leased (inProg) items + payload readability/CRC check
	for _, ip := range leases {
		if ip.IsCold {
			ref, ok, rerr := p.cold.ResolveExactItem(ctx, ip.QueueID, ip.ItemKey, ip.EnqueueSeq)
			if rerr != nil {
				fail("ResolveExactItem for leased cold item %x (qid=%d seq=%d): %v", ip.ItemKey[:4], ip.QueueID, ip.EnqueueSeq, rerr)
			}
			if !ok {
				fail("leased cold item %x (qid=%d seq=%d) missing from coldstore", ip.ItemKey[:4], ip.QueueID, ip.EnqueueSeq)
			}
			lease, berr := p.cold.ReadPayloadBatch(ctx, tenantIDFromL1(ip.Pointer.Scope.L1), []coldlog.PayloadRef{ref})
			if berr != nil {
				fail("ReadPayloadBatch for leased cold item %x (ref=%+v): %v", ip.ItemKey[:4], ref, berr)
			}
			body, derr := decodeItemBody(lease.Payload(0))
			lease.Release()
			if derr != nil {
				fail("decodeItemBody for leased cold item %x: %v", ip.ItemKey[:4], derr)
			}
			recordObserved(observedItem{
				ptr:        ip.Pointer,
				qid:        ip.QueueID,
				itemKey:    ip.ItemKey,
				groupID:    ip.GroupID,
				atMS:       ip.AtMS,
				payload:    bytes.Clone(body.Payload),
				flags:      ip.Flags,
				leased:     true,
				token:      ip.Token,
				tierSource: "inProg-cold",
			})
		} else {
			payload, rerr := p.ReadLeasedPayload(ctx, ip.ItemKey)
			if rerr != nil {
				fail("ReadLeasedPayload for leased hot item %x: %v", ip.ItemKey[:4], rerr)
			}
			recordObserved(observedItem{
				ptr:        ip.Pointer,
				qid:        ip.QueueID,
				itemKey:    ip.ItemKey,
				groupID:    ip.GroupID,
				atMS:       ip.AtMS,
				payload:    bytes.Clone(payload),
				flags:      ip.Flags,
				leased:     true,
				token:      ip.Token,
				tierSource: "inProg-hot",
			})
		}
	}

	// =========================================================================
	// 4. Exact logical equivalence vs ground-truth multi-pointer oracle
	//    (checked in steady & post-checkpoint phases, after WAL replay!)
	// =========================================================================
	if phase == fuzzPhasePostReopenBeforeReplay {
		return
	}

	for key, obs := range observed {
		want, ok := h.oracle[key]
		if !ok {
			fail("ghost item %x present in %s (ptr=%v at=%d gid=%x fin=%v) but absent from oracle",
				key[:4], obs.tierSource, obs.ptr.BucketID, obs.atMS, obs.groupID[:4], obs.flags&queue.ItemFlagFinalize != 0)
		}
		if obs.ptr != want.ptr {
			fail("item %s pointer mismatch: got %v want %v (tier=%s)", want.itemID, obs.ptr.BucketID, want.ptr.BucketID, obs.tierSource)
		}
		if obs.atMS != want.atMS {
			fail("item %s AtMS mismatch: got %d want %d (tier=%s)", want.itemID, obs.atMS, want.atMS, obs.tierSource)
		}
		if obs.groupID != want.groupID {
			fail("item %s GroupID mismatch: got %x want %x (tier=%s)", want.itemID, obs.groupID[:4], want.groupID[:4], obs.tierSource)
		}
		if (obs.flags & queue.ItemFlagFinalize) != (want.flags & queue.ItemFlagFinalize) {
			fail("item %s ItemFlagFinalize mismatch: got %x want %x (tier=%s)", want.itemID, obs.flags, want.flags, obs.tierSource)
		}
		if !bytes.Equal(obs.payload, want.payload) {
			fail("item %s payload mismatch (tier=%s): got len=%d want len=%d", want.itemID, obs.tierSource, len(obs.payload), len(want.payload))
		}
		wantFirm := want.leased && !want.prov
		if obs.leased != wantFirm {
			fail("item %s lease state mismatch: got leased=%v want firm=%v (prov=%v)", want.itemID, obs.leased, wantFirm, want.prov)
		}
		if wantFirm && obs.token != want.token {
			fail("item %s lease token mismatch: got %+v want %+v", want.itemID, obs.token, want.token)
		}
	}

	for key, want := range h.oracle {
		if _, ok := observed[key]; !ok {
			fail("LOST item %s (key=%x ptr=%v at=%d gid=%x leased=%v prov=%v fin=%v) missing from partition",
				want.itemID, key[:4], want.ptr.BucketID, want.atMS, want.groupID[:4], want.leased, want.prov, want.isFinalize)
		}
	}
}

// drainAndVerifyResourceReturn drains ALL remaining queued, leased, and
// triggered FinalizeOnEmpty items until completely empty, runs Checkpoint +
// Seal + RunMaintenanceGC ticks, and enforces Global Rule #2 (Post-Drain
// Resource Return).
func (h *singleCutFuzzHarness) drainAndVerifyResourceReturn() {
	h.t.Helper()
	ctx := h.ctx
	p := h.part

	// Advance clock far into the future so all direct-cold items are due and
	// all leases expire cleanly.
	h.clk.Advance(20 * time.Minute)
	now := h.clk.NowMS()
	if _, err := p.Scavenge(ctx, queue.ScavengeReq{MaxItems: 100_000}); err != nil {
		h.t.Fatalf("seed %d drain Scavenge: %v", h.seed, err)
	}
	for _, it := range h.oracle {
		if it.leased {
			if !it.prov {
				it.atMS = now
			}
			it.leased = false
			it.prov = false
		}
	}
	if _, _, err := p.UnparkExpiredLimit(ctx, now, 100_000); err != nil {
		h.t.Fatalf("seed %d drain UnparkExpiredLimit: %v", h.seed, err)
	}
	if got := p.ParkedPointerCount(); got != 0 {
		h.t.Fatalf("seed %d drain left %d parked pointers after UnparkExpiredLimit", h.seed, got)
	}
	h.assertFullStorageInvariants(fuzzPhaseSteady, "drain/post-scavenge")

	allPtrs := make([]queue.PointerKey, 0, len(h.ptrs)+len(h.finPtrs))
	allPtrs = append(allPtrs, h.ptrs...)
	allPtrs = append(allPtrs, h.finPtrs...)

	for round := 0; round < 32; round++ {
		claimedAny := false
		for _, ptr := range allPtrs {
			for {
				resp, err := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   32,
					LeaseTTLMS: 60_000,
					ClientID:   "drain",
				})
				if err != nil {
					h.t.Fatalf("seed %d drain ClaimBatch(%v): %v", h.seed, ptr.BucketID, err)
				}
				if len(resp.Items) == 0 {
					break
				}
				claimedAny = true
				ackNow := h.clk.NowMS()
				var batchReq queue.AckLeaseBatchReq
				var batchItems []*fuzzOracleItem
				for _, got := range resp.Items {
					it := h.oracle[got.ItemKey]
					if it == nil {
						h.t.Fatalf("seed %d drain delivered ghost item %s", h.seed, got.ItemID)
					}
					if !bytes.Equal(got.Payload, it.payload) || got.Pointer != it.ptr || got.GroupID != it.groupID ||
						(got.Flags&queue.ItemFlagFinalize) != (it.flags&queue.ItemFlagFinalize) {
						h.t.Fatalf("seed %d drain item %s content mismatch", h.seed, got.ItemID)
					}
					it.leased = true
					it.prov = false
					it.token = got.Token
					h.oracleOnConfirmFinalizeOnEmpty(it)

					if len(resp.Items) > 1 {
						batchReq.Items = append(batchReq.Items, queue.AckLeaseReq{
							ItemIDHash:   got.ItemKey,
							LeaseToken:   got.Token.Token,
							LogicalToken: got.Token,
							ClientID:     "drain",
						})
						batchItems = append(batchItems, it)
					} else {
						if err := p.AckLease(ctx, AckLeaseReq{
							ItemKey:  got.ItemKey,
							Token:    got.Token,
							ClientID: "drain",
						}); err != nil {
							h.t.Fatalf("seed %d drain AckLease(%s): %v", h.seed, got.ItemID, err)
						}
						h.oracleOnItemRemoved(it, ackNow, "drain-ack")
					}
				}
				if len(batchReq.Items) > 0 {
					bresp, err := p.AckLeaseBatch(ctx, batchReq)
					if err != nil {
						h.t.Fatalf("seed %d drain AckLeaseBatch: %v", h.seed, err)
					}
					for i, it := range batchItems {
						if rerr := bresp.Results[i].Err; rerr != nil {
							h.t.Fatalf("seed %d drain AckLeaseBatch[%d]: %v", h.seed, i, rerr)
						}
						h.oracleOnItemRemoved(it, ackNow, "drain-ackbatch")
					}
				}
			}
		}
		if !claimedAny {
			break
		}
	}

	if len(h.oracle) != 0 {
		h.t.Fatalf("seed %d drain finished with %d undelivered oracle items", h.seed, len(h.oracle))
	}

	// Normal production maintenance ticks: Checkpoint -> Seal + RunMaintenanceGC -> Checkpoint.
	h.clk.Advance(2 * time.Minute)
	if _, err := p.Checkpoint(ctx); err != nil {
		h.t.Fatalf("seed %d post-drain Checkpoint #1: %v", h.seed, err)
	}
	if err := h.cstore.FlushAndSeal(ctx); err != nil {
		h.t.Fatalf("seed %d post-drain FlushAndSeal: %v", h.seed, err)
	}
	for tick := 0; tick < 16; tick++ {
		h.clk.Advance(10 * time.Second)
		if _, err := h.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
			RelocateLiveRatio:   0.99,
			MaxRelocateSegments: 16,
			SealIdleAge:         time.Second,
		}); err != nil {
			h.t.Fatalf("seed %d post-drain RunMaintenanceGC tick %d: %v", h.seed, tick, err)
		}
		ds := h.cstore.DiskStats()
		if ds.SealedSegments == 0 && ds.ActiveSegments == 0 && ds.GarbageBytes == 0 {
			break
		}
	}
	h.clk.Advance(35 * time.Minute)
	if err := p.WakeGroup(ctx, queue.WakeGroupReq{}); err != nil {
		h.t.Fatalf("seed %d post-drain replicated clock advance: %v", h.seed, err)
	}
	p.seen.Prune(msToSec(h.clk.NowMS()))
	if _, err := p.Checkpoint(ctx); err != nil {
		h.t.Fatalf("seed %d post-drain Checkpoint #2: %v", h.seed, err)
	}
	if _, err := h.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio:   0.99,
		MaxRelocateSegments: 16,
		SealIdleAge:         time.Second,
	}); err != nil {
		h.t.Fatalf("seed %d post-drain final RunMaintenanceGC: %v", h.seed, err)
	}
	if _, err := p.Checkpoint(ctx); err != nil {
		h.t.Fatalf("seed %d post-drain final Checkpoint: %v", h.seed, err)
	}

	// Full invariant check after final drain.
	h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, "drain/final")

	// Assert PendingCutSize == 0 on both Partition and coldstore.
	if p.PendingCutSize() != 0 || h.cstore.PendingCutSize() != 0 {
		h.t.Fatalf("seed %d post-drain PendingCutSize non-zero: part=%d cold=%d",
			h.seed, p.PendingCutSize(), h.cstore.PendingCutSize())
	}

	// Assert raw Pebble 0x78, 0x79, 0x7A, 0x7B are ALL completely empty (0 keys!).
	it, err := h.memPart.NewIter([]byte{coldstore.FamilyGroup}, []byte{coldstore.FamilyExactItem + 1})
	if err != nil {
		h.t.Fatalf("seed %d post-drain Pebble scan: %v", h.seed, err)
	}
	var groupN, orderN, eligN, exactN int
	for ok := it.First(); ok; ok = it.Next() {
		switch it.LogicalKey()[0] {
		case coldstore.FamilyGroup:
			groupN++
		case coldstore.FamilyOrder:
			orderN++
		case coldstore.FamilyEligibility:
			eligN++
		case coldstore.FamilyExactItem:
			exactN++
		}
	}
	if ierr := it.Error(); ierr != nil {
		_ = it.Close()
		h.t.Fatalf("seed %d post-drain Pebble iter err: %v", h.seed, ierr)
	}
	_ = it.Close()
	if groupN != 0 || orderN != 0 || eligN != 0 || exactN != 0 {
		h.t.Fatalf("seed %d post-drain raw Pebble not empty: 0x78=%d 0x79=%d 0x7A=%d 0x7B=%d",
			h.seed, groupN, orderN, eligN, exactN)
	}

	// Assert all descriptors and in-memory maps drained to 0.
	st := p.Stats()
	if st.HotItems != 0 || st.ColdItems != 0 || st.InProgItems != 0 || st.ProvisionalItems != 0 || st.LivePointers != 0 {
		h.t.Fatalf("seed %d post-drain Stats not empty: %+v", h.seed, st)
	}
	p.tracker.mu.Lock()
	gPtrs := len(p.tracker.groupPtrs)
	pGroups := len(p.tracker.ptrGroups)
	sPtrs := len(p.tracker.scopePtrs)
	dCold := len(p.tracker.dirtyColdCancelQIDs)
	remItems := len(p.tracker.removedItems)
	fifoPtrs := len(p.tracker.fifoPointers)
	p.tracker.mu.Unlock()
	if gPtrs != 0 || pGroups != 0 || sPtrs != 0 || dCold != 0 || remItems != 0 || fifoPtrs != 0 || p.itemPtrHint.Len() != 0 || p.inProg.Len() != 0 || p.runs.PendingFinalizeCount() != 0 || p.ParkedPointerCount() != 0 {
		h.t.Fatalf("seed %d post-drain in-memory maps leaked: groupPtrs=%d ptrGroups=%d scopePtrs=%d dirtyCold=%d removedItems=%d fifoPtrs=%d itemPtrHint=%d inProg=%d pendingFin=%d parked=%d",
			h.seed, gPtrs, pGroups, sPtrs, dCold, remItems, fifoPtrs, p.itemPtrHint.Len(), p.inProg.Len(), p.runs.PendingFinalizeCount(), p.ParkedPointerCount())
	}
	p.commitMu.Lock()
	parkedLeaked := p.parked.Len() != 0 || p.parked.byPtr != nil || p.parked.heap != nil || p.earliestParkWakeMS.Load() != math.MaxInt64
	p.commitMu.Unlock()
	if parkedLeaked {
		h.t.Fatalf("seed %d post-drain parkedIndex did not release backing memory", h.seed)
	}

	// Assert coldlog segment count & disk usage returned to baseline.
	ds := h.cstore.DiskStats()
	segs := h.clog.ListSegments()
	if ds.SealedSegments != 0 || ds.ActiveSegments != 0 || ds.GarbageBytes != 0 || ds.TotalSegmentBytes != 0 || len(segs) != 0 {
		h.t.Fatalf("seed %d post-drain coldlog disk usage did not return to baseline: disk=%+v segs=%d",
			h.seed, ds, len(segs))
	}
}

func fuzzEnvInt(name string, def int) int {
	if raw := os.Getenv(name); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return def
}

func fuzzEnvIntAny(def int, names ...string) int {
	for _, name := range names {
		if raw := os.Getenv(name); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil && v > 0 {
				return v
			}
		}
	}
	return def
}

// TestQueueSingleCutCrashFuzzer runs a multi-pointer, full-feature randomized
// crash fuzzer with strict per-step raw-storage invariant verification across
// both PowerLossDropAll and PowerLossReorderSubset.
func TestQueueSingleCutCrashFuzzer(t *testing.T) {
	seeds := fuzzEnvIntAny(16, "QUEUE_FUZZ_SEEDS", "QUEUE_V2_FUZZ_SEEDS")
	steps := fuzzEnvIntAny(100, "QUEUE_FUZZ_STEPS", "QUEUE_V2_FUZZ_STEPS")
	if lockrank.Enabled {
		// Lockrank checks add significant per-op overhead; keep runtime bounded.
		steps = fuzzEnvIntAny(45, "QUEUE_FUZZ_STEPS", "QUEUE_V2_FUZZ_STEPS")
	}

	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
	}

	for s := 0; s < seeds; s++ {
		seed := int64(s + 1)
		m := modes[s%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_%s", seed, m.name), func(t *testing.T) {
			t.Parallel()
			h := newSingleCutFuzzHarness(t, seed, m.mode)
			for step := 0; step < steps; step++ {
				h.stepRandom()
			}
			h.drainAndVerifyResourceReturn()
		})
	}
}

// TestQueueSingleCutCrashFuzzer_FirstCheckpointSealedRewriteDoubleCrash is a
// targeted regression for Adversarial Review P0-1:
// On the VERY FIRST Checkpoint (appliedCutSeq == 0, appliedCutGen == 0), a
// colliding same-ID same-AtMS re-enqueue after CancelGroup routes into
// activeCut.rewrites and lands in a sealed coldlog segment whose rows exist
// ONLY in checkpoint.bin's pendingCut (not yet in Pebble). Crashing strictly
// between writeCheckpointFileAtomic and CommitCheckpointCut — including a
// double crash before CommitCheckpointCut or after flushing dirty manifests —
// must NOT orphan-delete the sealed rewrite segment during coldstore.Open, must
// preserve exact byte-for-byte payload CRCs on ReadPayloadBatch (zero
// ErrSegmentNotFound), and must return all resources to baseline on drain.
func TestQueueSingleCutCrashFuzzer_FirstCheckpointSealedRewriteDoubleCrash(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
	}

	variants := []struct {
		name            string
		phase2aTo2b     bool // crash strictly between Phase 2a FlushIndex and Phase 2b checkpoint.bin rename -> idle Checkpoint()
		crashBeforeP    bool // crash #2 right after coldstore.Open before Partition.Open runs CommitCheckpointCut
		crashAfterPurge bool // SC-P0-2: crash #2 strictly AFTER PurgeAboveSeq and BEFORE CommitCheckpointCut (with SingleCut:false on coldstore.Open)
		lowMemCrash2    bool // reopen crash #2 under tiny ArenaMaxBytes=1
		flushManifest   bool // flush Pebble + seal after first reopen before crash #2
	}{
		{"phase2a_to_2b_crash_then_idle_checkpoint", true, false, false, false, false},
		{"crash_after_coldstore_open_before_commitcut", false, true, false, false, false},
		{"crash_between_purge_and_commitcut", false, false, true, false, false},
		{"crash_after_commitcut_flush_normal_mem", false, false, false, false, true},
		{"crash_after_commitcut_flush_low_mem", false, false, false, true, true},
	}

	for mIdx, m := range modes {
		for vIdx, v := range variants {
			t.Run(fmt.Sprintf("%s/%s", m.name, v.name), func(t *testing.T) {
				t.Parallel()
				h := newSingleCutFuzzHarness(t, int64(9001+mIdx*10+vIdx), m.mode)
				ctx := h.ctx

				// Verify brand-new partition starts at appliedCutSeq == 0, appliedCutGen == 0.
				if h.cstore.AppliedCutSeq() != 0 || h.cstore.AppliedCutGen() != 0 {
					t.Fatalf("expected fresh AppliedCutSeq=0 AppliedCutGen=0, got seq=%d gen=%d",
						h.cstore.AppliedCutSeq(), h.cstore.AppliedCutGen())
				}

				ptr := h.ptrs[0]
				gid := h.groupsByL4[ptr.Scope.L4][0]
				itemID := []byte("p0-1-first-ckpt-sealed-rewrite")
				sameAtMS := h.clk.NowMS() + fuzzDirectLead + 15_000

				// 1. Enqueue cold item gen1, seal its segment, and flush Pebble SSTs.
				gen1Req := queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  itemID,
					GroupID: gid,
					AtMS:    sameAtMS,
					Payload: h.makePayload("gen1-before-cancel:"),
				}
				gen1Resp, err := h.part.Enqueue(ctx, gen1Req)
				if err != nil {
					t.Fatalf("Enqueue gen1: %v", err)
				}
				h.oracleOnEnqueue(gen1Req, uint64(gen1Resp.Seq))

				if err := h.cstore.FlushAndSync(ctx); err != nil {
					t.Fatalf("FlushAndSync(gen1): %v", err)
				}
				if _, err := h.cstore.FlushPendingSST(ctx); err != nil {
					t.Fatalf("FlushPendingSST(gen1): %v", err)
				}
				if err := h.cstore.FlushAndSeal(ctx); err != nil {
					t.Fatalf("FlushAndSeal(gen1): %v", err)
				}
				if err := h.cstore.FlushIndex(ctx); err != nil {
					t.Fatalf("FlushIndex(gen1): %v", err)
				}

				// 2. Run CancelGroup (deferred in activeCut.groupCancels) + re-enqueue
				//    SAME ItemID at EXACT SAME AtMS -> routes into activeCut.rewrites
				//    in a BRAND-NEW coldlog segment!
				if err := h.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
					t.Fatalf("CancelGroup: %v", err)
				}
				h.oracleOnCancelGroup(gid, h.clk.NowMS())

				gen2Payload := h.makePayload("gen2-sealed-rewrite-must-survive:")
				gen2Req := queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  itemID,
					GroupID: gid,
					AtMS:    sameAtMS,
					Payload: gen2Payload,
				}
				gen2Resp, err := h.part.Enqueue(ctx, gen2Req)
				if err != nil {
					t.Fatalf("Enqueue gen2 (colliding same-ID same-AtMS): %v", err)
				}
				h.oracleOnEnqueue(gen2Req, uint64(gen2Resp.Seq))

				if h.cstore.PendingCutSize() == 0 {
					t.Fatalf("expected non-empty PendingCutSize for CancelGroup + colliding rewrite")
				}

				// 3. Seal the rewrite segment BEFORE the very first Checkpoint!
				//    Do NOT commit the cut yet — Pebble has no rows for gen2's segment!
				if err := h.cstore.FlushAndSeal(ctx); err != nil {
					t.Fatalf("FlushAndSeal(gen2 rewrite): %v", err)
				}
				var sealedCount int
				for _, seg := range h.clog.ListSegments() {
					if seg.Sealed {
						sealedCount++
					}
				}
				if sealedCount < 2 {
					t.Fatalf("expected >= 2 sealed segments (gen1 + gen2 rewrite), got %d", sealedCount)
				}

				if v.phase2aTo2b {
					// 4a. Phase 2a->2b first-checkpoint crash: fail atomic Rename of
					//     checkpoint.bin strictly AFTER Phase 2a (FlushAndSync +
					//     FlushPendingSST + SetStoreMeta + FlushIndex) and BEFORE
					//     checkpoint.bin exists on disk (Reviewer 2 P1-1!).
					h.failNextCkptRename = true
					_, err = h.part.Checkpoint(ctx)
					h.failNextCkptRename = false
					if !errors.Is(err, errFuzzBeforeCkptRename) {
						t.Fatalf("expected errFuzzBeforeCkptRename on Phase 2a->2b boundary, got %v", err)
					}
					if h.cstore.AppliedCutSeq() != 0 || h.cstore.AppliedCutGen() != 0 {
						t.Fatalf("expected AppliedCutSeq=0 AppliedCutGen=0 after Phase 2a->2b abort, got seq=%d gen=%d",
							h.cstore.AppliedCutSeq(), h.cstore.AppliedCutGen())
					}

					// Crash #1!
					h.clearOracleProvisionals()
					h.shut()
					h.fs.Crash(h.mode)
					if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
						t.Fatalf("Crash #1 (Phase 2a->2b): %v", cerr)
					}

					// Reopen -> AppliedCutSeq==0, AppliedCutGen==0 -> run idle Checkpoint()
					// at appliedSeq==0, then replay WAL!
					if oerr := h.open(24 << 10); oerr != nil {
						t.Fatalf("reopen after Phase 2a->2b crash: %v", oerr)
					}
					h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, "first-ckpt/phase2a2b-reopen")
					if _, ierr := h.part.Checkpoint(ctx); ierr != nil {
						t.Fatalf("idle Checkpoint() after Phase 2a->2b reopen: %v", ierr)
					}
					h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, "first-ckpt/phase2a2b-idle-ckpt")
					h.replayWAL("first-ckpt/phase2a2b-replay")
					h.assertFullStorageInvariants(fuzzPhaseSteady, "first-ckpt/phase2a2b-post-replay")
				} else {
					// 4b. Run VERY FIRST Checkpoint with beforeCommitCutHook aborting
					//     strictly AFTER writeCheckpointFileAtomic and BEFORE
					//     CommitCheckpointCut (so appliedCutSeq == 0, appliedCutGen == 0!).
					hookFired := false
					h.part.beforeCommitCutHook = func() error {
						hookFired = true
						return errFuzzBeforeCommitCut
					}
					_, err = h.part.Checkpoint(ctx)
					h.part.beforeCommitCutHook = nil
					if !hookFired || !errors.Is(err, errFuzzBeforeCommitCut) {
						t.Fatalf("expected beforeCommitCutHook to fire, fired=%v err=%v", hookFired, err)
					}
					if h.cstore.AppliedCutSeq() != 0 || h.cstore.AppliedCutGen() != 0 {
						t.Fatalf("expected AppliedCutSeq=0 AppliedCutGen=0 before CommitCheckpointCut, got seq=%d gen=%d",
							h.cstore.AppliedCutSeq(), h.cstore.AppliedCutGen())
					}

					// 5. Crash #1!
					h.clearOracleProvisionals()
					h.shut()
					h.fs.Crash(h.mode)
					if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
						t.Fatalf("Crash #1: %v", cerr)
					}

					if v.crashAfterPurge {
						// SC-P0-2: Reopen with SingleCut=false on coldstore.Open, run
						// RestoreFromCheckpoint through PurgeAboveSeq(ckptSeq), then
						// crash strictly BEFORE CommitCheckpointCut!
						afterPurgeErr := errors.New("fuzz: injected first-ckpt crash after PurgeAboveSeq")
						oerr := h.openWithAfterPurgeHook(24<<10, false, afterPurgeErr)
						if !errors.Is(oerr, afterPurgeErr) {
							t.Fatalf("expected afterPurgeErr on reopen #1, got %v", oerr)
						}
						h.fs.Crash(h.mode)
						if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
							t.Fatalf("Crash #2 (after PurgeAboveSeq): %v", cerr)
						}
					} else if v.crashBeforeP {
						// Open ONLY coldlog + coldstore (with SingleCut: true) and crash #2
						// BEFORE Partition.Open / RestoreFromCheckpoint can commit pendingCut!
						clog1, oerr := coldlog.Open(coldlog.Config{
							FS:                 h.fs,
							Clock:              h.clk,
							IOPool:             h.ioPool,
							ReadPool:           h.readPool,
							PartitionID:        uint32(fuzzPartID),
							Epoch:              uint64(fuzzEpoch),
							SegmentTargetBytes: 32 << 10,
							FlushThreshold:     8 << 10,
							RecoveryWorkers:    1,
						})
						if oerr != nil {
							t.Fatalf("coldlog reopen #1: %v", oerr)
						}
						mp1, oerr := h.memPool.OpenPartition(1, fuzzPartID)
						if oerr != nil {
							_ = clog1.Close()
							t.Fatalf("memPool reopen #1: %v", oerr)
						}
						cs1, oerr := coldstore.Open(coldstore.Config{
							ColdLog:          clog1,
							Index:            coldstore.NewMemBackend(mp1),
							Clock:            h.clk,
							DirectColdLeadMS: fuzzDirectLead,
							SingleCut:        true,
						})
						if oerr != nil {
							_ = clog1.Close()
							_ = mp1.Close()
							t.Fatalf("coldstore reopen #1: %v", oerr)
						}
						// Close without opening Partition and inject Crash #2!
						_ = cs1.Close()
						_ = clog1.Close()
						_ = mp1.Close()
						h.fs.Crash(h.mode)
						if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
							t.Fatalf("Crash #2 (before CommitCheckpointCut): %v", cerr)
						}
					} else {
						// Full reopen #1 (commits pendingCut from checkpoint.bin!).
						if oerr := h.open(24 << 10); oerr != nil {
							t.Fatalf("reopen #1: %v", oerr)
						}
						h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, "first-ckpt/reopen1")

						if v.flushManifest {
							if ferr := h.cstore.FlushAndSeal(ctx); ferr != nil {
								t.Fatalf("FlushAndSeal before crash #2: %v", ferr)
							}
							if ferr := h.cstore.FlushIndex(ctx); ferr != nil {
								t.Fatalf("FlushIndex before crash #2: %v", ferr)
							}
						}

						// Crash #2!
						h.shut()
						h.fs.Crash(h.mode)
						if cerr := h.memPool.DBForGroup(1).Crash(); cerr != nil {
							t.Fatalf("Crash #2: %v", cerr)
						}
					}

					// 6. Final reopen -> verify pre-replay invariants (including ReadPayloadBatch CRC!)
					//    -> replay WAL -> verify steady invariants + exact gen2 payload!
					arenaMax := int64(24 << 10)
					if v.lowMemCrash2 {
						arenaMax = 1
					}
					if oerr := h.open(arenaMax); oerr != nil {
						t.Fatalf("final reopen: %v", oerr)
					}
					h.assertFullStorageInvariants(fuzzPhasePostReopenBeforeReplay, "first-ckpt/final-reopen")
					h.replayWAL("first-ckpt/final-replay")
					h.assertFullStorageInvariants(fuzzPhaseSteady, "first-ckpt/post-replay")
				}

				// Run Checkpoint + idle Checkpoint at unchanged appliedSeq.
				if _, cerr := h.part.Checkpoint(ctx); cerr != nil {
					t.Fatalf("post-recovery Checkpoint: %v", cerr)
				}
				if _, cerr := h.part.Checkpoint(ctx); cerr != nil {
					t.Fatalf("post-recovery idle Checkpoint: %v", cerr)
				}
				h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, "first-ckpt/post-idle-ckpt")

				// Explicit direct ReadPayloadBatch check on gen2's exact row!
				qid, ok := h.part.LookupQueueID(ptr)
				if !ok {
					t.Fatalf("expected live pointer descriptor after recovery")
				}
				ci, found, lerr := h.cstore.LookupExactItem(ctx, qid, queue.HashItemID(itemID), uint64(gen2Resp.Seq))
				if lerr != nil || !found {
					t.Fatalf("LookupExactItem(gen2): found=%v err=%v", found, lerr)
				}
				lease, rerr := h.cstore.ReadPayloadBatch(ctx, tenantIDFromL1(ptr.Scope.L1), []coldlog.PayloadRef{ci.Ref})
				if rerr != nil {
					t.Fatalf("ReadPayloadBatch(gen2) failed (sealed rewrite segment orphaned?): %v", rerr)
				}
				body, derr := decodeItemBody(lease.Payload(0))
				lease.Release()
				if derr != nil {
					t.Fatalf("decodeItemBody(gen2): %v", derr)
				}
				if !bytes.Equal(body.Payload, gen2Payload) {
					t.Fatalf("gen2 payload mismatch: got len=%d want len=%d", len(body.Payload), len(gen2Payload))
				}

				// 7. Full post-drain resource return!
				h.drainAndVerifyResourceReturn()
			})
		}
	}
}

// TestQueueSingleCutCrashFuzzer_GCBeforeAndAfterCheckpoint hammers
// RelocateSegment + coldlog.Seal + RunMaintenanceGC(RelocateLiveRatio=0.99)
// with uncommitted deferredDeletes, deferredRewrites, and deferredCancels
// BEFORE Checkpoint, across crashes before and after CommitCheckpointCut
// (via beforeCommitCutHook), and AFTER Checkpoint, asserting zero
// ErrSegmentNotFound and exact byte-for-byte payload CRCs at every step.
func TestQueueSingleCutCrashFuzzer_GCBeforeAndAfterCheckpoint(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"dropall", sim.PowerLossDropAll},
		{"reorder", sim.PowerLossReorderSubset},
	}

	for idx, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			h := newSingleCutFuzzHarness(t, int64(5001+idx), m.mode)
			ctx := h.ctx

			for round := 0; round < 3; round++ {
				// Phase A: Populate multiple pointers with direct-cold + hot
				// items (including FinalizeOnEmpty on ptrs[0]) and flush into
				// sealed segments + take a durable base Checkpoint.
				for i := 0; i < 8; i++ {
					ptr := h.ptrs[i%len(h.ptrs)]
					gs := h.groupsByL4[ptr.Scope.L4]
					gid := gs[i%len(gs)]
					h.nextItemSeq++
					req := queue.EnqueueReq{
						Pointer:         ptr,
						ItemID:          fmt.Appendf(nil, "gc-r%d-i%02d", round, i),
						GroupID:         gid,
						AtMS:            h.makeAtMS(i%4 != 0), // 75% direct-cold, 25% hot
						Payload:         h.makePayload(fmt.Sprintf("base:r%d:i%d:", round, i)),
						FinalizeOnEmpty: i == 0,
					}
					resp, err := h.part.Enqueue(ctx, req)
					if err != nil {
						t.Fatalf("round %d Enqueue %d: %v", round, i, err)
					}
					h.oracleOnEnqueue(req, uint64(resp.Seq))
				}

				// Spill hot items via TryReclaimBytes and seal segments before Checkpoint.
				h.part.TryReclaimBytes(64 << 10)
				if err := h.cstore.FlushAndSeal(ctx); err != nil {
					t.Fatalf("round %d FlushAndSeal(base): %v", round, err)
				}
				if _, err := h.part.Checkpoint(ctx); err != nil {
					t.Fatalf("round %d base Checkpoint: %v", round, err)
				}
				h.assertFullStorageInvariants(fuzzPhasePostCheckpoint, fmt.Sprintf("r%d/base-ckpt", round))

				// Phase B: Create uncommitted deferredDeletes, deferredRewrites,
				// AND deferredCancels against the pre-cut rows!
				// 1) Claim 3 pre-cut items: ack 1 (deferredDelete), requeue 1 to
				//    a new cold AtMS with replaced payload (deferredDelete + deferredRewrite),
				//    and keep 1 leased (cold inProg).
				var claimed []*fuzzOracleItem
				for _, ptr := range h.ptrs {
					cl, err := h.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    2,
						LookaheadMS: 200_000,
						LeaseTTLMS:  fuzzLeaseMS * 10,
						ClientID:    "gc-w",
					})
					if err != nil {
						t.Fatalf("round %d ClaimBatch(%v): %v", round, ptr.BucketID, err)
					}
					for _, got := range cl.Items {
						it := h.oracle[got.ItemKey]
						if it == nil {
							t.Fatalf("round %d ClaimBatch returned ghost %s", round, got.ItemID)
						}
						it.leased = true
						it.prov = false
						it.token = got.Token
						it.expiresMS = got.LeaseExpiresAtMS
						h.oracleOnConfirmFinalizeOnEmpty(it)
						claimed = append(claimed, it)
					}
				}
				if len(claimed) >= 3 {
					// Deferred delete via AckLease
					ackIt := claimed[0]
					if err := h.part.AckLease(ctx, AckLeaseReq{
						ItemKey:  ackIt.itemKey,
						Token:    ackIt.token,
						ClientID: "gc-w",
					}); err != nil {
						t.Fatalf("round %d AckLease: %v", round, err)
					}
					h.oracleOnItemRemoved(ackIt, h.clk.NowMS(), "gc-ack")

					// Re-enqueue SAME ItemID at exact SAME AtMS (colliding rewrite!)
					reReq := queue.EnqueueReq{
						Pointer: ackIt.ptr,
						ItemID:  bytes.Clone(ackIt.itemID),
						GroupID: ackIt.groupID,
						AtMS:    ackIt.atMS,
						Payload: h.makePayload(fmt.Sprintf("re-same-at:r%d:", round)),
					}
					reResp, err := h.part.Enqueue(ctx, reReq)
					if err != nil {
						t.Fatalf("round %d colliding re-enqueue: %v", round, err)
					}
					h.oracleOnEnqueue(reReq, uint64(reResp.Seq))

					// Deferred rewrite via Requeue(ReplacePayload: true)
					rqIt := claimed[1]
					newAt := h.makeAtMS(true)
					newPay := h.makePayload(fmt.Sprintf("rq-gc:r%d:", round))
					if err := h.part.Requeue(ctx, RequeueReq{
						ItemKey:        rqIt.itemKey,
						Token:          rqIt.token,
						NewAtMS:        newAt,
						ReplacePayload: true,
						Payload:        newPay,
						ClientID:       "gc-w",
					}); err != nil {
						t.Fatalf("round %d Requeue: %v", round, err)
					}
					rqIt.leased = false
					rqIt.atMS = newAt
					rqIt.payload = newPay
				}

				// Deferred reschedule via MutateItemByID on an unleased item.
				if mutIt := h.pickOracle(func(it *fuzzOracleItem) bool { return !it.leased && !it.isFinalize }); mutIt != nil {
					newAt := h.makeAtMS(true)
					if newAt == mutIt.atMS {
						newAt += 1000
					}
					if err := h.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
						ItemIDHash:   mutIt.itemKey,
						Pointer:      &mutIt.ptr,
						UnleasedOnly: true,
						HasAtMS:      true,
						NewAtMS:      newAt,
					}); err != nil {
						t.Fatalf("round %d MutateItemByID: %v", round, err)
					}
					mutIt.atMS = newAt
				}

				// Deferred scope cancel (CancelGroup on groups[1] in L4=10, leaving
				// groups[0] and any ItemFlagFinalize untouched!).
				cancelGID := h.groupsByL4[h.ptrs[0].Scope.L4][1]
				if err := h.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: cancelGID}); err != nil {
					t.Fatalf("round %d CancelGroup: %v", round, err)
				}
				h.oracleOnCancelGroup(cancelGID, h.clk.NowMS())

				// Verify uncommitted pendingCut is non-empty BEFORE GC!
				if h.part.PendingCutSize() == 0 && h.cstore.PendingCutSize() == 0 {
					t.Fatalf("round %d expected non-empty PendingCutSize before GC", round)
				}

				// Phase C: Hammer Seal + RunMaintenanceGC(RelocateLiveRatio=0.99)
				// BEFORE Checkpoint while pendingCut is uncommitted!
				h.runGCAndSeal(fmt.Sprintf("r%d/gc-before-ckpt-1", round))
				h.runGCAndSeal(fmt.Sprintf("r%d/gc-before-ckpt-2", round))

				// Phase D: Crash BEFORE Checkpoint -> reopen -> replay -> verify
				// zero ErrSegmentNotFound and exact payload CRCs!
				h.crashAndReopen(round%2 == 1, fmt.Sprintf("r%d/crash-before-ckpt", round))

				// Re-run GC again before committing the cut!
				h.runGCAndSeal(fmt.Sprintf("r%d/gc-after-replay-before-ckpt", round))

				// Phase E: Mid-checkpoint crash right between writeCheckpointFileAtomic
				// and CommitCheckpointCut via beforeCommitCutHook!
				h.checkpointAndCrashBeforeCommitCut(round == 1, round == 2, fmt.Sprintf("r%d/mid-ckpt-crash", round))

				// Phase F: Hammer Seal + RunMaintenanceGC(RelocateLiveRatio=0.99)
				// AFTER Checkpoint cut is committed!
				h.runGCAndSeal(fmt.Sprintf("r%d/gc-after-ckpt-1", round))
				h.runGCAndSeal(fmt.Sprintf("r%d/gc-after-ckpt-2", round))

				// Crash after post-checkpoint GC to verify relocated segments and
				// updated Pebble refs survived power loss!
				h.crashAndReopen(false, fmt.Sprintf("r%d/crash-after-postckpt-gc", round))
			}

			h.drainAndVerifyResourceReturn()
		})
	}
}
