package queuev2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// Conformance harness driving real Queue v2 + coldstore + coldlog + pebblepool
// + SimFS crash/recovery workloads and verifying every recorded behavior
// against queue/spec/QueueV2SingleCut.tla via everystate conform with
// ZERO -stutter and ZERO wildcards on idxLive.

var (
	crConformItems    = []string{"i1", "i2", "i3", "i4"}
	crConformDueTimes = []int{1, 2, 3}
)

const (
	crConformPartID      partition.PartitionID = 93
	crConformDirectLead  int64                 = 90_000
	crConformColdCushion int64                 = 1_000_000 // keeps cold AtMS > NowMS + DirectColdLeadMS even after runGC clock advances
	crConformMaxSeq                            = 24
	crConformMaxCrashes                        = 6
)

var errInjectedFileWrittenCrash = errors.New("injected power loss in FileWritten stage before CommitCheckpointCut")

type crSpecOracle struct {
	Live   bool `json:"live"`
	Leased bool `json:"leased"`
	At     int  `json:"at"`
	EnqSeq int  `json:"enqSeq"`
}

type crSpecHot struct {
	Present    bool `json:"present"`
	At         int  `json:"at"`
	EnqSeq     int  `json:"enqSeq"`
	LastMutSeq int  `json:"lastMutSeq"`
}

type crSpecInProg struct {
	Present bool `json:"present"`
	IsCold  bool `json:"isCold"`
	At      int  `json:"at"`
	EnqSeq  int  `json:"enqSeq"`
}

type crItemState struct {
	live   bool
	leased bool
	at     int
	enqSeq int
	token  queue.LogicalLeaseToken
	gid    [16]byte
}

type crColdRow struct {
	dt     int
	enqSeq int
}

type crPendingKey struct {
	name   string
	enqSeq int
}

type crDurableCkptObs struct {
	valid     bool
	seq       int
	hot       map[string]crSpecHot
	inProg    map[string]crSpecInProg
	coldCount int
	ptrExists bool
}

type crConformHarness struct {
	t      *testing.T
	ctx    context.Context
	clk    *sim.SimClock
	fs     *sim.SimFS
	ioPool *sys.IOPool
	rdPool *coldlog.ReadBufferPool
	pool   *pebblepool.MemPool
	mPart  *pebblepool.MemPartitionHandle
	clog   *coldlog.Store
	cstore *coldstore.Store
	part   *Partition

	fault  oracleFault
	during func()
	mode   sim.PowerLossMode

	ptr                queue.PointerKey
	baseMS             int64
	wal                []partition.MutationEnvelope
	walFloor           int
	specMode           string
	ckptStage          string
	fileWrittenCkptSeq int
	crashesSoFar       int
	arenaMax           int64
	isLowMem           bool

	itemHash map[string]queue.ItemKey
	hashToID map[queue.ItemKey]string
	oracle   map[string]*crItemState
	atToSpec map[int64]int
	groupSeq uint64
	obs      []coreSpecObs

	// Track active/in-flight Single-Cut deferred rewrite overlay items and
	// non-deferred unflushed pendingDelta items so idxLive accurately reflects
	// Pebble + non-deferred pendingDelta (never polluted by volatile defRewrites).
	deferredOverlay  map[string]crColdRow
	inFlightOverlay  map[string]crColdRow
	pendingDeltaRows map[crPendingKey]int
	scopeCanceledSeq int
	walIsScopeCancel map[int]bool

	lastIdxLiveJSON string
	lastIdxDurJSON  string
	minHidden       int
	durableCkpt     crDurableCkptObs
}

func newCRConformHarness(t *testing.T, seed int64, mode sim.PowerLossMode) *crConformHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	baseMS := clk.NowMS()
	fs := sim.NewSimFS(sim.NewRand(uint64(seed)))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	rdPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("ReadBufferPool: %v", err)
	}
	pool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	hPart, err := pool.CreatePartition(ctx, 1, crConformPartID, 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if err := hPart.Close(); err != nil {
		t.Fatalf("Close initial partition: %v", err)
	}
	if err := pool.DBForGroup(1).FlushContext(ctx); err != nil {
		t.Fatalf("initial FlushContext: %v", err)
	}

	h := &crConformHarness{
		t:                t,
		ctx:              ctx,
		clk:              clk,
		fs:               fs,
		ioPool:           ioPool,
		rdPool:           rdPool,
		pool:             pool,
		mode:             mode,
		ptr:              makePtr(9, 10, 1),
		baseMS:           baseMS,
		walFloor:         1,
		specMode:         "Normal",
		ckptStage:        "Idle",
		arenaMax:         256 << 10,
		itemHash:         make(map[string]queue.ItemKey, len(crConformItems)),
		hashToID:         make(map[queue.ItemKey]string, len(crConformItems)),
		oracle:           make(map[string]*crItemState, len(crConformItems)),
		atToSpec:         make(map[int64]int, len(crConformDueTimes)*2),
		deferredOverlay:  make(map[string]crColdRow, len(crConformItems)),
		inFlightOverlay:  make(map[string]crColdRow, len(crConformItems)),
		pendingDeltaRows: make(map[crPendingKey]int, len(crConformItems)*2),
		walIsScopeCancel: make(map[int]bool, 8),
		minHidden:        2,
		durableCkpt:      emptyDurableCkptObs(),
	}
	for _, dt := range crConformDueTimes {
		hotAt := baseMS + int64(dt)*1_000
		coldAt := baseMS + crConformDirectLead + crConformColdCushion + int64(dt)*10_000
		h.atToSpec[hotAt] = dt
		h.atToSpec[coldAt] = dt
	}
	for _, name := range crConformItems {
		hk := queue.HashItemID([]byte(name))
		h.itemHash[name] = hk
		h.hashToID[hk] = name
		h.oracle[name] = &crItemState{}
	}
	if err := h.open(h.arenaMax); err != nil {
		t.Fatalf("initial open: %v", err)
	}
	t.Cleanup(func() {
		h.shut()
		h.ioPool.Close()
	})
	h.observe("")
	return h
}

func (h *crConformHarness) atMSFor(dt int, routeCold bool) int64 {
	if routeCold {
		return h.baseMS + crConformDirectLead + crConformColdCushion + int64(dt)*10_000
	}
	return h.baseMS + int64(dt)*1_000
}

func (h *crConformHarness) specDueTime(atMS int64) int {
	if dt, ok := h.atToSpec[atMS]; ok {
		return dt
	}
	h.t.Fatalf("unexpected AtMS %d not mapped to spec due time", atMS)
	return 0
}

func (h *crConformHarness) open(arenaMaxBytes int64) error {
	ofs := &oracleFS{
		FileStore: h.fs,
		fault:     &h.fault,
		during:    &h.during,
	}
	var err error
	if h.clog, err = coldlog.Open(coldlog.Config{
		FS:                 ofs,
		Clock:              h.clk,
		IOPool:             h.ioPool,
		ReadPool:           h.rdPool,
		PartitionID:        uint32(crConformPartID),
		Epoch:              1,
		SegmentTargetBytes: 64 << 10,
		FlushThreshold:     16 << 10,
	}); err != nil {
		return fmt.Errorf("coldlog open: %w", err)
	}
	if h.mPart, err = h.pool.OpenPartition(1, crConformPartID); err != nil {
		return fmt.Errorf("index open: %w", err)
	}
	failAfter := false
	idx := &oracleIndex{
		IndexBackend:    coldstore.NewMemBackend(h.mPart),
		fault:           &h.fault,
		failAfterIngest: &failAfter,
	}
	if h.cstore, err = coldstore.Open(coldstore.Config{
		ColdLog:             h.clog,
		Index:               idx,
		Clock:               h.clk,
		DirectColdLeadMS:    crConformDirectLead,
		DisableAutoSSTFlush: true,
		SingleCut:           true,
	}); err != nil {
		return fmt.Errorf("coldstore open: %w", err)
	}
	onEnv := func(env partition.MutationEnvelope) error {
		env.Payload = bytes.Clone(env.Payload)
		h.wal = append(h.wal, env)
		return nil
	}
	if h.part, err = Open(h.ctx, Config{
		PartitionID:             crConformPartID,
		OwnershipEpoch:          1,
		Role:                    RolePrimary,
		ColdStore:               h.cstore,
		Index:                   idx,
		FS:                      ofs,
		Clock:                   h.clk,
		ReadySink:               &recordingSink{},
		ArenaMaxBytes:           arenaMaxBytes,
		HotHeadMaxItems:         16,
		DefaultLeaseTTLMS:       600_000,
		DefaultProvisionalTTLMS: 600_000,
		OnEnvelope:              onEnv,
	}); err != nil {
		return fmt.Errorf("partition open: %w", err)
	}
	return nil
}

func (h *crConformHarness) shut() {
	if h.part != nil {
		_ = h.part.Close()
	}
	if h.cstore != nil {
		_ = h.cstore.Close()
	}
	if h.clog != nil {
		_ = h.clog.Close()
	}
	if h.mPart != nil {
		_ = h.mPart.Close()
	}
	h.part, h.cstore, h.clog, h.mPart = nil, nil, nil, nil
}

func (h *crConformHarness) lookupQID() uint64 {
	st := &h.part.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, d, ok := st.store.LookupByPointer(h.ptr); ok {
		return d.QueueID()
	}
	return 0
}

func (h *crConformHarness) snapshotHotMutSeqs() map[string]uint64 {
	res := make(map[string]uint64, len(crConformItems))
	st := &h.part.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	defer st.mu.Unlock()
	if dh, _, ok := st.store.LookupByPointer(h.ptr); ok {
		_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
			if name, known := h.hashToID[hi.ItemKey]; known {
				res[name] = hi.LastMutSeq
			}
			return true
		})
	}
	return res
}

// scanVisibleCold returns the logically visible cold rows for the current pointer
// across Pebble + pendingDelta + inFlightCut + activeOverlay.
func (h *crConformHarness) scanVisibleCold() map[string]crColdRow {
	h.t.Helper()
	res := make(map[string]crColdRow, len(crConformItems))
	qid := h.lookupQID()
	if qid == 0 {
		return res
	}
	items, err := h.cstore.ScanDueOrder(h.ctx, qid, h.baseMS+crConformColdCushion+1_000_000, 1024)
	if err != nil {
		h.t.Fatalf("ScanDueOrder: %v", err)
	}
	for _, ci := range items {
		name, known := h.hashToID[ci.ItemKey]
		if !known {
			continue
		}
		dt := h.specDueTime(ci.AtMS)
		if prev, dup := res[name]; dup {
			h.t.Fatalf("ScanDueOrder returned duplicate visible cold rows for %s: %+v vs {dt:%d enqSeq:%d}",
				name, prev, dt, ci.EnqueueSeq)
		}
		res[name] = crColdRow{dt: dt, enqSeq: int(ci.EnqueueSeq)}
	}
	return res
}

type crRawPebbleState struct {
	order            map[string][]int
	exact            map[string][]int
	scopeCancel      int
	appliedCutSeq    int
	hasAppliedCutKey bool
}

func (h *crConformHarness) effectiveDurableCut() int {
	cut := int(h.part.CheckpointSeq())
	if h.ckptStage != "Idle" && h.fileWrittenCkptSeq > cut {
		cut = h.fileWrittenCkptSeq
	}
	return cut
}

func (h *crConformHarness) snapshotLeasedCold() map[string]bool {
	res := make(map[string]bool, len(crConformItems))
	for _, name := range crConformItems {
		if ip, ok := h.part.inProg.Get(h.itemHash[name]); ok && ip.IsCold {
			res[name] = true
		}
	}
	return res
}

// scanRawPebble unconditionally scans ALL raw Pebble 0x79, 0x7B, and 0x7C keys
// across all QIDs so orphaned rows, illegal mutations, or stale markers can
// never hide from conformance.
func (h *crConformHarness) scanRawPebble(action string) crRawPebbleState {
	h.t.Helper()
	specOrder := make(map[string][]int, len(crConformItems))
	specExact := make(map[string][]int, len(crConformItems))
	for _, name := range crConformItems {
		specOrder[name] = make([]int, len(crConformDueTimes))
		specExact[name] = make([]int, crConformMaxSeq)
	}

	// Scan 0x7C metadata first so committed scopeCancel and appliedCutSeq are
	// known before projecting 0x79/0x7B rows.
	specScopeCancel := 0
	rawAppliedCutSeq := 0
	hasAppliedCutKey := false
	if it, err := h.mPart.NewIter([]byte{coldstore.FamilyMeta}, []byte{coldstore.FamilyMeta + 1}); err != nil {
		h.t.Fatalf("NewIter(0x7C) during observe(%s): %v", action, err)
	} else {
		for ok := it.First(); ok; ok = it.Next() {
			lk := it.LogicalKey()
			val := it.Value()
			if len(lk) < 2 {
				continue
			}
			switch lk[1] {
			case coldstore.MetaSubtypeBulkCancel:
				if seq, derr := coldstore.DecodeCancelVal(val); derr == nil && int(seq) > specScopeCancel {
					specScopeCancel = int(seq)
				}
			case coldstore.MetaSubtypeAppliedCutSeq:
				seq, derr := coldstore.DecodeAppliedCutSeqVal(val)
				if derr != nil {
					_ = it.Close()
					h.t.Fatalf("observe(%s): DecodeAppliedCutSeqVal: %v", action, derr)
				}
				rawAppliedCutSeq = int(seq)
				hasAppliedCutKey = true
			case 0x05, 0x06, 0x07:
				_ = it.Close()
				h.t.Fatalf("observe(%s): legacy 0x7C subtype 0x%02x must NOT exist under Single-Cut", action, lk[1])
			}
		}
		if err := it.Error(); err != nil {
			_ = it.Close()
			h.t.Fatalf("iter(0x7C) error: %v", err)
		}
		_ = it.Close()
	}

	type qidOrderRow struct {
		qid    uint64
		enqSeq int
		atMS   int64
	}
	type qidAtKey struct {
		qid  uint64
		name string
		dt   int
	}
	orderByItemDT := make(map[string]map[int][]qidOrderRow, len(crConformItems))
	seenAtMS := make(map[qidAtKey]int64, len(crConformItems)*len(crConformDueTimes))

	if it, err := h.mPart.NewIter([]byte{coldstore.FamilyOrder}, []byte{coldstore.FamilyOrder + 1}); err != nil {
		h.t.Fatalf("NewIter(0x79) during observe(%s): %v", action, err)
	} else {
		for ok := it.First(); ok; ok = it.Next() {
			qid, atMS, itemKey, derr := coldstore.DecodeOrderKey(it.LogicalKey())
			if derr != nil {
				_ = it.Close()
				h.t.Fatalf("DecodeOrderKey: %v", derr)
			}
			ov, verr := coldstore.DecodeOrderVal(it.Value())
			if verr != nil {
				_ = it.Close()
				h.t.Fatalf("DecodeOrderVal: %v", verr)
			}
			name, known := h.hashToID[itemKey]
			if !known {
				continue
			}
			dt := h.specDueTime(atMS)
			qk := qidAtKey{qid: qid, name: name, dt: dt}
			if prevAt, exists := seenAtMS[qk]; exists && prevAt != atMS {
				_ = it.Close()
				h.t.Fatalf("observe(%s): duplicate raw Pebble 0x79 order rows for (qid=%d, %s) at spec due time %d (real AtMS %d and %d, enqSeq %d)",
					action, qid, name, dt, prevAt, atMS, ov.EnqueueSeq)
			}
			seenAtMS[qk] = atMS
			if orderByItemDT[name] == nil {
				orderByItemDT[name] = make(map[int][]qidOrderRow, len(crConformDueTimes))
			}
			orderByItemDT[name][dt] = append(orderByItemDT[name][dt], qidOrderRow{
				qid:    qid,
				enqSeq: int(ov.EnqueueSeq),
				atMS:   atMS,
			})
		}
		if err := it.Error(); err != nil {
			_ = it.Close()
			h.t.Fatalf("iter(0x79) error: %v", err)
		}
		_ = it.Close()
	}

	effCut := h.effectiveDurableCut()
	suppressedCrossQID := make(map[string]map[int]bool)

	for name, byDT := range orderByItemDT {
		for dt, rows := range byDT {
			// Check whether an intact pre-cut row from an earlier QID coexists
			// with a post-cut row written under a fresh monotonic QID (e.g. after
			// CancelPointer or last-item CancelItem released the old QID). In Go
			// those occupy distinct Pebble keys (cannot clobber each other, and
			// PurgeAboveSeq(effCut) cleans the fresh QID on crash), matching a
			// deferred rewrite in single-QID QueueV2SingleCut.tla.
			var intactPreCut *qidOrderRow
			for i := range rows {
				r := &rows[i]
				if r.enqSeq > 0 && r.enqSeq <= effCut && r.enqSeq > specScopeCancel {
					if intactPreCut == nil || r.enqSeq > intactPreCut.enqSeq {
						intactPreCut = r
					}
				}
			}
			if intactPreCut != nil {
				specOrder[name][dt-1] = intactPreCut.enqSeq
				for _, r := range rows {
					if r.qid > intactPreCut.qid && r.enqSeq > effCut {
						if suppressedCrossQID[name] == nil {
							suppressedCrossQID[name] = make(map[int]bool)
						}
						suppressedCrossQID[name][r.enqSeq] = true
					}
				}
				continue
			}
			for _, r := range rows {
				if r.enqSeq > specOrder[name][dt-1] {
					specOrder[name][dt-1] = r.enqSeq
				}
			}
		}
	}

	if it, err := h.mPart.NewIter([]byte{coldstore.FamilyExactItem}, []byte{coldstore.FamilyExactItem + 1}); err != nil {
		h.t.Fatalf("NewIter(0x7B) during observe(%s): %v", action, err)
	} else {
		for ok := it.First(); ok; ok = it.Next() {
			_, itemKey, enqSeq, derr := coldstore.DecodeExactItemKey(it.LogicalKey())
			if derr != nil {
				_ = it.Close()
				h.t.Fatalf("DecodeExactItemKey: %v", derr)
			}
			ev, verr := coldstore.DecodeExactItemVal(it.Value())
			if verr != nil {
				_ = it.Close()
				h.t.Fatalf("DecodeExactItemVal: %v", verr)
			}
			name, known := h.hashToID[itemKey]
			if !known {
				continue
			}
			if enqSeq == 0 || int(enqSeq) > crConformMaxSeq {
				_ = it.Close()
				h.t.Fatalf("observe(%s): out-of-range raw 0x7B enqSeq=%d for %s", action, enqSeq, name)
			}
			if suppressedCrossQID[name][int(enqSeq)] {
				continue
			}
			dt := h.specDueTime(ev.AtMS)
			if prevDT := specExact[name][enqSeq-1]; prevDT != 0 && prevDT != dt {
				_ = it.Close()
				h.t.Fatalf("observe(%s): conflicting raw 0x7B exact rows for (%s, enqSeq=%d): dt=%d vs dt=%d",
					action, name, enqSeq, prevDT, dt)
			}
			specExact[name][enqSeq-1] = dt
		}
		if err := it.Error(); err != nil {
			_ = it.Close()
			h.t.Fatalf("iter(0x7B) error: %v", err)
		}
		_ = it.Close()
	}

	return crRawPebbleState{
		order:            specOrder,
		exact:            specExact,
		scopeCancel:      specScopeCancel,
		appliedCutSeq:    rawAppliedCutSeq,
		hasAppliedCutKey: hasAppliedCutKey,
	}
}

// syncOverlayAfterSingleOp classifies newly visible non-Pebble cold rows into
// either deferredOverlay (active defRewrites) or pendingDeltaRows (idxLive),
// using exact raw Pebble state and coldstore.PendingCutSize() transitions.
func (h *crConformHarness) syncOverlayAfterSingleOp(action string, cutBefore int, prevVisible map[string]crColdRow) {
	h.t.Helper()
	cutAfter := h.cstore.PendingCutSize()
	curVisible := h.scanVisibleCold()
	raw := h.scanRawPebble(action)

	// Drop overlay entries for items that are no longer visible (acked, canceled,
	// promoted to hot, or swept).
	for name := range h.deferredOverlay {
		if _, ok := curVisible[name]; !ok {
			delete(h.deferredOverlay, name)
		}
	}
	// Drop pendingDeltaRows entries that are no longer visible unless they are
	// masked by scopeCanceledSeq or a newly added deferred delete (where the row
	// remains in idxLive until FlushPendingSST / CommitCheckpointCut / GC).
	if action != "CancelScope" {
		for pk, dt := range h.pendingDeltaRows {
			// If already ingested into raw Pebble, remove from pendingDeltaRows.
			if raw.order[pk.name][dt-1] == pk.enqSeq && raw.exact[pk.name][pk.enqSeq-1] == dt {
				delete(h.pendingDeltaRows, pk)
				continue
			}
			// Scope-canceled pendingDelta entries stay in idxLive until Flush/GC.
			if pk.enqSeq <= h.scopeCanceledSeq {
				continue
			}
			cur, vis := curVisible[pk.name]
			if !vis || cur.enqSeq != pk.enqSeq || cur.dt != dt {
				// If PendingCutSize grew, the item may have been masked by defDeletes
				// (e.g., unmodified pre-cut spill later canceled/acked before SST flush).
				if cutAfter <= cutBefore {
					delete(h.pendingDeltaRows, pk)
				}
			}
		}
	}

	for name, row := range curVisible {
		pk := crPendingKey{name: name, enqSeq: row.enqSeq}
		// Already present in raw Pebble -> lives in Pebble (not overlay, not pendingDelta).
		if raw.order[name][row.dt-1] == row.enqSeq && raw.exact[name][row.enqSeq-1] == row.dt {
			delete(h.deferredOverlay, name)
			delete(h.pendingDeltaRows, pk)
			continue
		}
		// Unchanged visible row -> preserve previous layer classification.
		if prevRow, existed := prevVisible[name]; existed && prevRow == row {
			continue
		}

		_, wasDeferred := h.deferredOverlay[name]
		collidesWithPebble := raw.order[name][row.dt-1] != 0 || raw.exact[name][row.enqSeq-1] != 0

		switch {
		case cutAfter == 0 && h.ckptStage == "Idle":
			// Active overlay is empty -> row must be in pendingDelta (idxLive).
			delete(h.deferredOverlay, name)
			h.pendingDeltaRows[pk] = row.dt
		case collidesWithPebble:
			// Collides on (k, at) or (k, enqSeq) with raw Pebble -> deferred rewrite.
			h.deferredOverlay[name] = row
			delete(h.pendingDeltaRows, pk)
		case cutAfter > cutBefore:
			// Single-item op increased PendingCutSize -> deferred rewrite.
			h.deferredOverlay[name] = row
			delete(h.pendingDeltaRows, pk)
		case wasDeferred && cutAfter == cutBefore:
			// Replaced an existing deferred rewrite in place -> still deferred.
			h.deferredOverlay[name] = row
			delete(h.pendingDeltaRows, pk)
		default:
			// Did not enter active overlay -> written directly to pendingDelta (idxLive).
			delete(h.deferredOverlay, name)
			h.pendingDeltaRows[pk] = row.dt
		}
	}
}

func (h *crConformHarness) moveOverlayToInFlight() {
	clear(h.inFlightOverlay)
	for k, v := range h.deferredOverlay {
		h.inFlightOverlay[k] = v
	}
	clear(h.deferredOverlay)
}

func (h *crConformHarness) buildIdxLive(action string) map[string]any {
	h.t.Helper()
	raw := h.scanRawPebble(action)

	storeAppliedCut := int(h.cstore.AppliedCutSeq())
	if raw.hasAppliedCutKey && raw.appliedCutSeq != storeAppliedCut {
		h.t.Fatalf("observe(%s): raw Pebble 0x7C|0x08 appliedCutSeq=%d != cstore.AppliedCutSeq()=%d",
			action, raw.appliedCutSeq, storeAppliedCut)
	}
	if !raw.hasAppliedCutKey && storeAppliedCut != 0 {
		h.t.Fatalf("observe(%s): missing raw Pebble 0x7C|0x08 key while cstore.AppliedCutSeq()=%d",
			action, storeAppliedCut)
	}

	// Merge non-deferred unflushed pendingDelta rows into idxLive.
	// Never merge deferredOverlay or inFlightOverlay rows (those belong to the
	// volatile overlay / ckptSnap.pendingCut, NOT idxLive!).
	for pk, dt := range h.pendingDeltaRows {
		if raw.order[pk.name][dt-1] == pk.enqSeq && raw.exact[pk.name][pk.enqSeq-1] == dt {
			delete(h.pendingDeltaRows, pk)
			continue
		}
		if pk.enqSeq > raw.order[pk.name][dt-1] {
			raw.order[pk.name][dt-1] = pk.enqSeq
		}
		if raw.exact[pk.name][pk.enqSeq-1] == 0 {
			raw.exact[pk.name][pk.enqSeq-1] = dt
		}
	}

	// Also merge any visible ScanDueOrder row not tracked in deferredOverlay or
	// inFlightOverlay (e.g., lowMem RestoreSpillIdx before FlushPendingSST).
	curVisible := h.scanVisibleCold()
	for name, row := range curVisible {
		if defRow, ok := h.deferredOverlay[name]; ok && defRow == row {
			continue
		}
		if fltRow, ok := h.inFlightOverlay[name]; ok && fltRow == row {
			continue
		}
		if raw.order[name][row.dt-1] == row.enqSeq && raw.exact[name][row.enqSeq-1] == row.dt {
			continue
		}
		if raw.order[name][row.dt-1] != 0 && raw.order[name][row.dt-1] != row.enqSeq {
			h.t.Fatalf("observe(%s): untracked visible cold row (%s, dt=%d, enqSeq=%d) collides with raw Pebble order enqSeq=%d",
				action, name, row.dt, row.enqSeq, raw.order[name][row.dt-1])
		}
		if raw.exact[name][row.enqSeq-1] != 0 && raw.exact[name][row.enqSeq-1] != row.dt {
			h.t.Fatalf("observe(%s): untracked visible cold row (%s, dt=%d, enqSeq=%d) collides with raw Pebble exact dt=%d",
				action, name, row.dt, row.enqSeq, raw.exact[name][row.enqSeq-1])
		}
		raw.order[name][row.dt-1] = row.enqSeq
		raw.exact[name][row.enqSeq-1] = row.dt
		h.pendingDeltaRows[crPendingKey{name: name, enqSeq: row.enqSeq}] = row.dt
	}

	// ZERO wildcards on idxLive! All four QueueV2SingleCut.tla idxLive fields
	// are observed directly.
	return map[string]any{
		"order":         raw.order,
		"exact":         raw.exact,
		"scopeCancel":   raw.scopeCancel,
		"appliedCutSeq": storeAppliedCut,
	}
}

func emptyDurableCkptObs() crDurableCkptObs {
	hot := make(map[string]crSpecHot, len(crConformItems))
	ip := make(map[string]crSpecInProg, len(crConformItems))
	for _, name := range crConformItems {
		hot[name] = crSpecHot{}
		ip[name] = crSpecInProg{}
	}
	return crDurableCkptObs{
		hot:    hot,
		inProg: ip,
	}
}

func (h *crConformHarness) snapshotMemState() (map[string]crSpecHot, map[string]crSpecInProg, int, bool) {
	p := h.part
	specHot := make(map[string]crSpecHot, len(crConformItems))
	specIP := make(map[string]crSpecInProg, len(crConformItems))
	for _, name := range crConformItems {
		specHot[name] = crSpecHot{}
		specIP[name] = crSpecInProg{}
	}
	var qid uint64
	var coldCount int
	st := &p.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	if dh, d, ok := st.store.LookupByPointer(h.ptr); ok {
		qid = d.QueueID()
		coldCount = int(d.ColdCount())
		_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
			if name, known := h.hashToID[hi.ItemKey]; known {
				specHot[name] = crSpecHot{
					Present:    true,
					At:         h.specDueTime(hi.AtMS),
					EnqSeq:     int(hi.EnqueueSeq),
					LastMutSeq: int(hi.LastMutSeq),
				}
			}
			return true
		})
	}
	st.mu.Unlock()

	for _, name := range crConformItems {
		hk := h.itemHash[name]
		if ip, ok := p.inProg.Get(hk); ok {
			specIP[name] = crSpecInProg{
				Present: true,
				IsCold:  ip.IsCold,
				At:      h.specDueTime(ip.AtMS),
				EnqSeq:  int(ip.EnqueueSeq),
			}
		}
	}
	return specHot, specIP, coldCount, qid != 0
}

func (h *crConformHarness) observe(action string) {
	h.t.Helper()
	p := h.part

	specOracle := make(map[string]crSpecOracle, len(crConformItems))
	for _, name := range crConformItems {
		o := h.oracle[name]
		specOracle[name] = crSpecOracle{
			Live:   o.live,
			Leased: o.leased,
			At:     o.at,
			EnqSeq: o.enqSeq,
		}
	}
	specHot, specIP, coldCount, ptrExists := h.snapshotMemState()

	idxLiveObs := h.buildIdxLive(action)
	if b, merr := json.Marshal(idxLiveObs); merr == nil {
		h.lastIdxLiveJSON = string(b)
		if h.lastIdxDurJSON == "" {
			h.lastIdxDurJSON = h.lastIdxLiveJSON
		}
	}

	if h.ckptStage != "FileWritten" {
		if h.durableCkpt.valid != p.hasCheckpointed || h.durableCkpt.seq != int(p.CheckpointSeq()) {
			h.t.Fatalf("observe(%s): durableCkpt=(valid:%v,seq:%d) != partition=(hasCheckpointed:%v,ckptSeq:%d)",
				action, h.durableCkpt.valid, h.durableCkpt.seq, p.hasCheckpointed, p.CheckpointSeq())
		}
	}

	state := map[string]any{
		"mode":         h.specMode,
		"appliedSeq":   int(p.AppliedSeq()),
		"walFloor":     h.walFloor,
		"crashesSoFar": h.crashesSoFar,
		"oracle":       specOracle,
		"hot":          specHot,
		"inProg":       specIP,
		"coldCount":    coldCount,
		"ptrExists":    ptrExists,
		"ckptStage":    h.ckptStage,
		"ckpt": map[string]any{
			"valid":     h.durableCkpt.valid,
			"seq":       h.durableCkpt.seq,
			"hot":       h.durableCkpt.hot,
			"inProg":    h.durableCkpt.inProg,
			"coldCount": h.durableCkpt.coldCount,
			"ptrExists": h.durableCkpt.ptrExists,
			"...":       0,
		},
		"idxLive": idxLiveObs,
	}
	h.obs = append(h.obs, coreSpecObs{
		Action: action,
		State:  state,
	})
}

func (h *crConformHarness) enqueue(name string, dt int, routeCold bool) {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()

	h.groupSeq++
	gid := makeGroupID(h.clk.NowMS(), h.groupSeq)
	payload := bytes.Repeat([]byte("p"), 512)
	resp, err := h.part.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer: h.ptr,
		ItemID:  []byte(name),
		GroupID: gid,
		AtMS:    h.atMSFor(dt, routeCold),
		Payload: payload,
	})
	if err != nil {
		h.t.Fatalf("Enqueue(%s, dt=%d, cold=%v): %v", name, dt, routeCold, err)
	}
	o := h.oracle[name]
	o.live = true
	o.leased = false
	o.at = dt
	o.enqSeq = int(resp.Seq)
	o.gid = gid
	h.syncOverlayAfterSingleOp("Enqueue", cutBefore, prevVis)
	if h.isLowMem && !routeCold && !h.isQueuedHot(name) {
		h.observe("SpillHotToCold")
	} else {
		h.observe("Enqueue")
	}
}

func (h *crConformHarness) claimOne() bool {
	h.t.Helper()
	resp, err := h.part.ClaimBatch(h.ctx, ClaimBatchReq{
		Pointer:     h.ptr,
		MaxItems:    1,
		LookaheadMS: crConformColdCushion + 500_000,
		LeaseTTLMS:  600_000,
		ClientID:    "w1",
	})
	if err != nil {
		h.t.Fatalf("ClaimBatch(1): %v", err)
	}
	if len(resp.Items) == 0 {
		return false
	}
	got := resp.Items[0]
	gotName := h.hashToID[got.ItemKey]
	o := h.oracle[gotName]
	o.leased = true
	o.token = got.Token
	h.observe("Claim")
	return true
}

func (h *crConformHarness) requeue(name string, newDT int, toCold bool) {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()

	o := h.oracle[name]
	err := h.part.Requeue(h.ctx, RequeueReq{
		ItemKey:  h.itemHash[name],
		Token:    o.token,
		NewAtMS:  h.atMSFor(newDT, toCold),
		ClientID: "w1",
	})
	if err != nil {
		h.t.Fatalf("Requeue(%s, dt=%d, cold=%v): %v", name, newDT, toCold, err)
	}
	o.leased = false
	o.at = newDT
	h.syncOverlayAfterSingleOp("Requeue", cutBefore, prevVis)
	if h.isLowMem && !toCold && !h.isQueuedHot(name) {
		h.observe("SpillHotToCold")
	} else {
		h.observe("Requeue")
	}
}

func (h *crConformHarness) reschedule(name string, newDT int, toCold bool) {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()

	o := h.oracle[name]
	err := h.part.MutateItemByID(h.ctx, queue.MutateItemByIDReq{
		Pointer:      &h.ptr,
		ItemIDHash:   h.itemHash[name],
		UnleasedOnly: true,
		HasAtMS:      true,
		NewAtMS:      h.atMSFor(newDT, toCold),
	})
	if err != nil {
		h.t.Fatalf("Reschedule(%s, dt=%d, cold=%v): %v", name, newDT, toCold, err)
	}
	o.at = newDT
	h.syncOverlayAfterSingleOp("Reschedule", cutBefore, prevVis)
	if h.isLowMem && !toCold && !h.isQueuedHot(name) {
		h.observe("SpillHotToCold")
	} else {
		h.observe("Reschedule")
	}
}

func (h *crConformHarness) ack(name string) {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()

	o := h.oracle[name]
	err := h.part.AckLease(h.ctx, AckLeaseReq{
		ItemKey:  h.itemHash[name],
		Token:    o.token,
		ClientID: "w1",
	})
	if err != nil {
		h.t.Fatalf("Ack(%s): %v", name, err)
	}
	*o = crItemState{}
	h.syncOverlayAfterSingleOp("Ack", cutBefore, prevVis)
	h.observe("Ack")
}

func (h *crConformHarness) isQueuedHot(name string) bool {
	st := &h.part.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	defer st.mu.Unlock()
	dh, _, ok := st.store.LookupByPointer(h.ptr)
	if !ok {
		return false
	}
	found, _ := st.store.HasID(dh, h.itemHash[name])
	return found
}

func (h *crConformHarness) cancelItem(name string) {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()

	o := h.oracle[name]
	err := h.part.CancelItem(h.ctx, queue.CancelItemReq{
		Pointer:    h.ptr,
		ItemIDHash: h.itemHash[name],
		GroupID:    o.gid,
	})
	if err != nil {
		h.t.Fatalf("CancelItem(%s): %v", name, err)
	}
	*o = crItemState{}
	h.syncOverlayAfterSingleOp("CancelItem", cutBefore, prevVis)
	h.observe("CancelItem")
}

func (h *crConformHarness) cancelScope() {
	h.t.Helper()
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()
	leasedCold := h.snapshotLeasedCold()
	effCut := h.effectiveDurableCut()

	if err := h.part.CancelPointer(h.ctx, h.ptr); err != nil {
		h.t.Fatalf("CancelPointer: %v", err)
	}
	if s := int(h.part.AppliedSeq()); s > 0 {
		h.walIsScopeCancel[s] = true
		if s > h.scopeCanceledSeq {
			h.scopeCanceledSeq = s
		}
	}
	for _, name := range crConformItems {
		*h.oracle[name] = crItemState{}
	}
	for pk := range h.pendingDeltaRows {
		if leasedCold[pk.name] && pk.enqSeq > effCut {
			delete(h.pendingDeltaRows, pk)
		}
	}
	h.syncOverlayAfterSingleOp("CancelScope", cutBefore, prevVis)
	h.observe("CancelScope")
}

func (h *crConformHarness) runGC() {
	h.t.Helper()
	rawBefore := h.scanRawPebble("beforeGC")
	beforeIdx := h.lastIdxLiveJSON

	h.clk.Advance(5 * time.Second)
	if _, err := h.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
		SealIdleAge:       time.Second,
		RelocateLiveRatio: 0.99,
	}); err != nil {
		h.t.Fatalf("RunMaintenanceGC: %v", err)
	}

	rawAfter := h.scanRawPebble("afterGC")
	if rawBefore.scopeCancel == 0 {
		// Before scopeCancel is committed into Pebble, GC MUST NOT delete any
		// pre-checkpoint cold rows!
		for _, name := range crConformItems {
			for i, seq := range rawBefore.order[name] {
				if seq != 0 && rawAfter.order[name][i] != seq {
					h.t.Fatalf("RunMaintenanceGC deleted raw Pebble order row (%s, dt=%d, enqSeq=%d) while committed scopeCancel==0",
						name, i+1, seq)
				}
			}
			for i, dt := range rawBefore.exact[name] {
				if dt != 0 && rawAfter.exact[name][i] != dt {
					h.t.Fatalf("RunMaintenanceGC deleted raw Pebble exact row (%s, enqSeq=%d, dt=%d) while committed scopeCancel==0",
						name, i+1, dt)
				}
			}
		}
	}

	afterIdxObj := h.buildIdxLive("GCSweepCanceled")
	afterBytes, err := json.Marshal(afterIdxObj)
	if err != nil {
		h.t.Fatalf("marshal afterGC idxLive: %v", err)
	}
	if string(afterBytes) != beforeIdx {
		sweptRows := 0
		for _, name := range crConformItems {
			for i, dt := range rawBefore.exact[name] {
				if dt != 0 && rawAfter.exact[name][i] == 0 {
					sweptRows++
				}
			}
		}
		if rawAfter.scopeCancel < rawBefore.scopeCancel {
			// Swept canceled rows + FlushIndex (for idxDur) + GCPruneScopeCancel.
			if needed := sweptRows + 1; needed > h.minHidden {
				h.minHidden = needed
			}
			h.observe("GCPruneScopeCancel")
		} else {
			if needed := sweptRows - 1; needed > h.minHidden {
				h.minHidden = needed
			}
			h.observe("GCSweepCanceled")
		}
	}
}

func (h *crConformHarness) spillHot() bool {
	h.t.Helper()
	beforeHot := h.snapshotHotMutSeqs()
	if len(beforeHot) == 0 {
		return false
	}
	cutBefore := h.cstore.PendingCutSize()
	prevVis := h.scanVisibleCold()
	appliedCut := h.cstore.AppliedCutSeq()

	reclaimed := h.part.TryReclaimBytes(512)
	if reclaimed == 0 {
		return false
	}
	afterHot := h.snapshotHotMutSeqs()
	spilledCount := len(beforeHot) - len(afterHot)
	if spilledCount <= 0 {
		return false
	}

	if spilledCount == 1 {
		h.syncOverlayAfterSingleOp("SpillHotToCold", cutBefore, prevVis)
		h.observe("SpillHotToCold")
		return true
	}

	// Multiple hot items spilled in one TryReclaimBytes call: classify each
	// spilled item individually against enqSeq > effCut || lastMutSeq <= appliedCut
	// and raw Pebble collisions.
	curVis := h.scanVisibleCold()
	raw := h.scanRawPebble("SpillHotToCold")
	effCut := h.effectiveDurableCut()
	for name, lastMutSeq := range beforeHot {
		if _, stillHot := afterHot[name]; stillHot {
			continue
		}
		row, vis := curVis[name]
		if !vis {
			continue
		}
		pk := crPendingKey{name: name, enqSeq: row.enqSeq}
		if raw.order[name][row.dt-1] == row.enqSeq && raw.exact[name][row.enqSeq-1] == row.dt {
			delete(h.deferredOverlay, name)
			delete(h.pendingDeltaRows, pk)
			continue
		}
		collides := raw.order[name][row.dt-1] != 0 || raw.exact[name][row.enqSeq-1] != 0
		if (row.enqSeq > effCut || lastMutSeq <= appliedCut) && !collides {
			delete(h.deferredOverlay, name)
			h.pendingDeltaRows[pk] = row.dt
		} else {
			h.deferredOverlay[name] = row
			delete(h.pendingDeltaRows, pk)
		}
	}
	if needed := spilledCount - 1; needed > h.minHidden {
		h.minHidden = needed
	}
	h.observe("SpillHotToCold")
	return true
}

func (h *crConformHarness) checkpoint() {
	h.t.Helper()
	if h.part.hasCheckpointed && h.part.AppliedSeq() <= h.part.CheckpointSeq() {
		return
	}
	prevAppliedCut := h.cstore.AppliedCutSeq()
	h.fileWrittenCkptSeq = int(h.part.AppliedSeq())
	snapHot, snapIP, snapColdCount, snapPtrExists := h.snapshotMemState()
	h.moveOverlayToInFlight()

	hookCalled := false
	h.part.beforeCommitCutHook = func() error {
		hookCalled = true
		if got := h.cstore.AppliedCutSeq(); got != prevAppliedCut {
			h.t.Fatalf("BugCommitCutBeforeCkptRename: AppliedCutSeq advanced from %d to %d before CommitCheckpointCut",
				prevAppliedCut, got)
		}
		// WriteCheckpointFile flushed non-colliding pendingDelta SSTs into Pebble
		// and atomically replaced checkpoint.bin with the Phase-1 snapshot.
		clear(h.pendingDeltaRows)
		h.durableCkpt = crDurableCkptObs{
			valid:     true,
			seq:       h.fileWrittenCkptSeq,
			hot:       snapHot,
			inProg:    snapIP,
			coldCount: snapColdCount,
			ptrExists: snapPtrExists,
		}
		h.ckptStage = "FileWritten"
		h.observe("WriteCheckpointFile")
		h.lastIdxDurJSON = h.lastIdxLiveJSON
		return nil
	}
	defer func() {
		if h.part != nil {
			h.part.beforeCommitCutHook = nil
		}
	}()

	_, err := h.part.Checkpoint(h.ctx)
	if err != nil {
		h.t.Fatalf("Checkpoint: %v", err)
	}
	if !hookCalled {
		h.t.Fatal("expected beforeCommitCutHook to fire during Checkpoint")
	}
	h.ckptStage = "Idle"
	clear(h.inFlightOverlay)
	h.observe("CommitCheckpointCut")
	// CommitCheckpointCut flushes Pebble durably after committing the cut.
	h.lastIdxDurJSON = h.lastIdxLiveJSON
}

// checkpointCrashBeforeCommitCut simulates power loss in the FileWritten stage:
// strictly AFTER writeCheckpointFileAtomic succeeds and BEFORE CommitCheckpointCut.
func (h *crConformHarness) checkpointCrashBeforeCommitCut() {
	h.t.Helper()
	if h.part.hasCheckpointed && h.part.AppliedSeq() <= h.part.CheckpointSeq() {
		return
	}
	prevAppliedCut := h.cstore.AppliedCutSeq()
	h.fileWrittenCkptSeq = int(h.part.AppliedSeq())
	snapHot, snapIP, snapColdCount, snapPtrExists := h.snapshotMemState()
	h.moveOverlayToInFlight()

	hookCalled := false
	h.part.beforeCommitCutHook = func() error {
		hookCalled = true
		if got := h.cstore.AppliedCutSeq(); got != prevAppliedCut {
			h.t.Fatalf("BugCommitCutBeforeCkptRename: AppliedCutSeq advanced from %d to %d before CommitCheckpointCut",
				prevAppliedCut, got)
		}
		clear(h.pendingDeltaRows)
		h.durableCkpt = crDurableCkptObs{
			valid:     true,
			seq:       h.fileWrittenCkptSeq,
			hot:       snapHot,
			inProg:    snapIP,
			coldCount: snapColdCount,
			ptrExists: snapPtrExists,
		}
		h.ckptStage = "FileWritten"
		h.observe("WriteCheckpointFile")
		h.lastIdxDurJSON = h.lastIdxLiveJSON
		return errInjectedFileWrittenCrash
	}
	_, err := h.part.Checkpoint(h.ctx)
	h.part.beforeCommitCutHook = nil
	if !hookCalled {
		h.t.Fatalf("expected beforeCommitCutHook to fire during Checkpoint, got err=%v", err)
	}
	if !errors.Is(err, errInjectedFileWrittenCrash) {
		h.t.Fatalf("expected errInjectedFileWrittenCrash from Checkpoint, got %v", err)
	}
}

func (h *crConformHarness) flushIndex() {
	h.t.Helper()
	if _, err := h.cstore.FlushPendingSST(h.ctx); err != nil {
		h.t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.pool.DBForGroup(1).FlushContext(h.ctx); err != nil {
		h.t.Fatalf("FlushContext: %v", err)
	}
	clear(h.pendingDeltaRows)
	curObj := h.buildIdxLive("FlushIndex")
	curBytes, err := json.Marshal(curObj)
	if err != nil {
		h.t.Fatalf("marshal idxLive on flushIndex: %v", err)
	}
	curJSON := string(curBytes)
	if curJSON != "" && curJSON != h.lastIdxDurJSON {
		h.lastIdxLiveJSON = curJSON
		h.lastIdxDurJSON = curJSON
		h.observe("FlushIndex")
	}
}

// advanceWALFloor observes the raw WALReclaimFloor reported by Partition
// without manually clamping to CheckpointSeq()+1, so any real Go WAL floor
// violation immediately fails WALFloorSafe in everystate conform.
func (h *crConformHarness) advanceWALFloor() {
	h.t.Helper()
	floor := int(h.part.WALReclaimFloor())
	if floor == 0 {
		floor = int(h.part.AppliedSeq()) + 1
	}
	if floor > h.walFloor {
		h.walFloor = floor
		h.observe("AdvanceWALFloor")
	}
}

func (h *crConformHarness) crashAndOpen(lowMem bool, replayLimit int) {
	h.t.Helper()
	h.shut()
	h.fault.disarm()
	h.fs.Crash(h.mode)
	if err := h.pool.DBForGroup(1).Crash(); err != nil {
		h.t.Fatalf("MemPool Crash: %v", err)
	}
	arenaCap := h.arenaMax
	if lowMem {
		// Force Arena.Alloc to fail on RestoreFromCheckpoint so checkpointed
		// hot queued & hot inProg items spill to coldstore on restart.
		arenaCap = 256
	}
	if err := h.open(arenaCap); err != nil {
		h.t.Fatalf("reopen(lowMem=%v): %v", lowMem, err)
	}
	clear(h.deferredOverlay)
	clear(h.inFlightOverlay)
	clear(h.pendingDeltaRows)
	h.scopeCanceledSeq = 0
	h.ckptStage = "Idle"
	h.fileWrittenCkptSeq = 0
	h.isLowMem = lowMem

	if got := h.cstore.PendingCutSize(); got != 0 {
		h.t.Fatalf("expected PendingCutSize()==0 immediately after CrashAndOpen, got %d", got)
	}
	if h.part.hasCheckpointed {
		if got, want := h.cstore.AppliedCutSeq(), h.part.CheckpointSeq(); got < uint64(want) {
			h.t.Fatalf("BugSkipPendingCutOnOpen: AppliedCutSeq=%d < CheckpointSeq=%d after Open", got, want)
		}
	}

	h.crashesSoFar++
	lastWALSeq := 0
	if len(h.wal) > 0 {
		last, _ := h.wal[len(h.wal)-1].LastSeq()
		lastWALSeq = int(last)
	}
	if int(h.part.AppliedSeq()) < lastWALSeq {
		h.specMode = "Recovering"
	} else {
		h.specMode = "Normal"
	}
	h.observe("CrashAndOpen")

	replayed := 0
	for _, env := range h.wal {
		last, _ := env.LastSeq()
		if int(last) <= int(h.part.AppliedSeq()) {
			continue
		}
		if int(env.FirstSeq) < h.walFloor {
			continue
		}
		cutBefore := h.cstore.PendingCutSize()
		prevVis := h.scanVisibleCold()
		leasedCold := h.snapshotLeasedCold()
		effCut := h.effectiveDurableCut()
		if err := h.part.ApplyEnvelopeForRecovery(h.ctx, env); err != nil {
			h.t.Fatalf("ApplyEnvelopeForRecovery seq=%d: %v", env.FirstSeq, err)
		}
		if int(h.part.AppliedSeq()) >= lastWALSeq {
			h.specMode = "Normal"
		}
		if s := int(h.part.AppliedSeq()); h.walIsScopeCancel[s] {
			if s > h.scopeCanceledSeq {
				h.scopeCanceledSeq = s
			}
			for pk := range h.pendingDeltaRows {
				if leasedCold[pk.name] && pk.enqSeq > effCut {
					delete(h.pendingDeltaRows, pk)
				}
			}
		}
		h.syncOverlayAfterSingleOp("ReplayNextWAL", cutBefore, prevVis)
		if lowMem {
			// Under lowMem (ArenaMaxBytes=256 < 512B payload), a replayed hot op
			// may spill directly to cold (ReplayNextWAL + SpillHotToCold).
			h.observe("")
		} else {
			h.observe("ReplayNextWAL")
		}
		replayed++
		if replayLimit > 0 && replayed >= replayLimit && h.specMode == "Recovering" {
			return
		}
	}
	h.specMode = "Normal"
}

func (h *crConformHarness) checkConform(bin, name string, hidden int) {
	h.t.Helper()
	requireCoreSpecConform(h.t, bin, name, "QueueV2SingleCut.tla", "QueueV2SingleCut_Conformance.cfg", hidden, h.obs)
}

// TestQueueV2SingleCutConform_Scenarios verifies all targeted Single-Cut
// crash-recovery scenarios against QueueV2SingleCut.tla via everystate conform
// with ZERO -stutter and ZERO wildcards on idxLive.
func TestQueueV2SingleCutConform_Scenarios(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// 1. Requeue pre-ckpt cold item -> GC/flush -> crash -> replay (N1 / BugDirectDeletePreCkptRow).
	t.Run("RequeuePreCkptCold_GCAndCrash", func(t *testing.T) {
		h := newCRConformHarness(t, 601, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.checkpoint()
		h.claimOne() // cold lease on i1 (enqSeq=1 <= ckptSeq=1)
		h.requeue("i1", 2, true)
		if h.cstore.PendingCutSize() == 0 {
			t.Fatal("expected pre-ckpt cold requeue to populate Single-Cut pending overlay")
		}
		h.flushIndex()
		h.runGC()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_requeue_pre_ckpt_gc_crash", 2)
	})

	// 1b. Reschedule pre-ckpt cold item -> flush -> crash -> replay (BugDirectDeletePreCkptRow).
	t.Run("ReschedulePreCkptCold_FlushAndCrash", func(t *testing.T) {
		h := newCRConformHarness(t, 602, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.checkpoint()
		h.reschedule("i1", 2, true)
		if h.cstore.PendingCutSize() == 0 {
			t.Fatal("expected pre-ckpt cold reschedule to populate Single-Cut pending overlay")
		}
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_reschedule_pre_ckpt_crash", 2)
	})

	// 2a. Same-ID + same-AtMS re-enqueue after CancelItem -> flush -> crash -> replay
	// (BugIngestCollidingSameIDRow). Keep sibling i2 alive so CancelItem("i1")
	// does NOT release qid=1, exercising a TRUE same-QID, same-AtMS order collision!
	t.Run("SameID_SameAtMS_AfterCancelItem_Crash", func(t *testing.T) {
		h := newCRConformHarness(t, 603, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.enqueue("i2", 2, true)
		h.checkpoint()
		h.cancelItem("i1")
		cutAfterCancel := h.cstore.PendingCutSize()
		h.enqueue("i1", 1, true)
		if h.cstore.PendingCutSize() <= cutAfterCancel {
			t.Fatalf("expected colliding same-QID same-AtMS re-enqueue to defer into Single-Cut overlay (cutAfterCancel=%d, now=%d)",
				cutAfterCancel, h.cstore.PendingCutSize())
		}
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_same_id_after_cancel_item", 2)
	})

	// 2b. Same-ID + same-AtMS re-enqueue after CancelScope -> flush -> GC -> crash -> replay
	// (BugIngestCollidingSameIDRow).
	t.Run("SameID_SameAtMS_AfterCancelScope_Crash", func(t *testing.T) {
		h := newCRConformHarness(t, 604, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.checkpoint()
		h.cancelScope()
		h.enqueue("i1", 1, true)
		if h.cstore.PendingCutSize() == 0 {
			t.Fatal("expected CancelScope to populate Single-Cut pending overlay")
		}
		h.flushIndex()
		h.runGC()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_same_id_after_cancel_scope", 2)
	})

	// 3. Crash strictly between writeCheckpointFileAtomic and CommitCheckpointCut
	// via beforeCommitCutHook -> reopen -> CommitCheckpointCut finishes idempotently -> replay
	// (BugSkipPendingCutOnOpen + BugCommitCutBeforeCkptRename).
	t.Run("CrashBetweenWriteCkptFileAndCommitCut", func(t *testing.T) {
		h := newCRConformHarness(t, 605, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.enqueue("i2", 2, true)
		h.checkpoint()
		h.claimOne()             // cold lease on i1
		h.requeue("i1", 3, true) // pre-ckpt cold rewrite (defDeletes + defRewrites)
		h.cancelItem("i2")       // pre-ckpt cold delete (defDeletes)
		if h.cstore.PendingCutSize() == 0 {
			t.Fatal("expected non-empty pendingCut before FileWritten crash")
		}
		wantCkptSeq := h.part.AppliedSeq()
		h.checkpointCrashBeforeCommitCut()
		h.crashAndOpen(false, 0)
		if got := h.part.CheckpointSeq(); got != wantCkptSeq {
			t.Fatalf("expected CheckpointSeq=%d after FileWritten crash reopen, got %d", wantCkptSeq, got)
		}
		if got := h.cstore.AppliedCutSeq(); got != uint64(wantCkptSeq) {
			t.Fatalf("expected AppliedCutSeq=%d after Open committed embedded pendingCut, got %d", wantCkptSeq, got)
		}
		// Verify post-recovery state is fully live: claim and ack i1 (now at dt=3).
		if !h.claimOne() {
			t.Fatal("expected to claim i1 after FileWritten crash recovery")
		}
		h.ack("i1")
		h.checkConform(bin, "v2_singlecut_crash_file_written_before_commit_cut", 2)
	})

	// 4. Reopen after already-committed cut -> verify AppliedCutSeq == ckptSeq
	// and cut is NOT reapplied (BugReapplyCommittedCut).
	t.Run("ReopenAfterAlreadyCommittedCut_NoReapply", func(t *testing.T) {
		h := newCRConformHarness(t, 606, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.checkpoint()
		h.cancelItem("i1")
		h.enqueue("i1", 2, true)
		h.checkpoint()
		wantCut := h.part.CheckpointSeq()
		if got := h.cstore.AppliedCutSeq(); got != uint64(wantCut) {
			t.Fatalf("expected AppliedCutSeq=%d after committed checkpoint, got %d", wantCut, got)
		}
		h.flushIndex()
		// Post-ckpt mutations after committed cut.
		h.cancelItem("i1")
		h.enqueue("i2", 1, true)
		h.flushIndex()
		h.crashAndOpen(false, 0)
		if got := h.cstore.AppliedCutSeq(); got != uint64(wantCut) {
			t.Fatalf("expected AppliedCutSeq=%d to remain monotonic after reopen, got %d", wantCut, got)
		}
		// Second crash confirms already-committed cut stays strictly idempotent.
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_reopen_already_committed_cut", 2)
	})

	// 5. Low-memory restore with BOTH hot queued AND hot inProg lease -> crash again
	// -> reopen (BugLowMemNoInProgDedup).
	t.Run("LowMemDoubleCrash_HotQueuedAndHotInProg", func(t *testing.T) {
		h := newCRConformHarness(t, 607, sim.PowerLossDropAll)
		h.enqueue("i1", 1, false)
		h.enqueue("i2", 2, false)
		h.claimOne() // hot lease on i1 (earliest due time dt=1)
		h.checkpoint()
		h.requeue("i1", 3, true) // post-ckpt requeue to cold
		h.flushIndex()
		// Crash 1 (lowMem): spills BOTH hot queued i2 AND hot inProg lease i1 to coldstore.
		h.crashAndOpen(true, 1)
		h.flushIndex()
		// Crash 2 (normal mem): restores hot queued i2 AND hot inProg lease i1,
		// dedups BOTH cold overlaps via DedupHotColdOverlap, then replays requeue.
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_lowmem_double_hot_inprog_dedup", 2)
	})

	// 6. CancelScope before checkpoint -> GC runs -> crash before checkpoint ->
	// verify <= ckptSeq rows survive intact!
	t.Run("CancelScopeBeforeCkpt_GCPreservesPreCkptRows", func(t *testing.T) {
		h := newCRConformHarness(t, 608, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.enqueue("i2", 2, true)
		h.claimOne() // cold lease on i1
		h.checkpoint()
		h.cancelScope()
		h.flushIndex()
		// GC must NOT sweep pre-ckpt rows because CancelScope is still in volatile defCancels.
		h.runGC()
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_cancel_scope_before_ckpt_gc", 2)
	})

	// 7. Post-checkpoint CancelScope -> checkpoint commits -> GC sweeps canceled rows
	// -> crash -> reopen.
	t.Run("PostCkptCancelScope_CkptCommitAndGCSweep", func(t *testing.T) {
		h := newCRConformHarness(t, 609, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.enqueue("i2", 2, true)
		h.checkpoint()
		h.cancelScope()
		h.checkpoint()
		// Now idxLive.scopeCancel == ckptSeq; GC sweeps canceled cold rows from Pebble.
		h.runGC()
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_post_ckpt_cancel_scope_gc_sweep", 3)
	})

	// 8. Concurrent post-capture Requeue + SpillHotToCold during Checkpoint
	// ("Captured" stage) -> verifies double-buffered overlay separation.
	t.Run("SpillDuringCheckpoint_DoubleBufferedOverlay", func(t *testing.T) {
		h := newCRConformHarness(t, 610, sim.PowerLossDropAll)
		h.enqueue("i1", 1, false)
		h.claimOne()
		var duringErr error
		h.during = func() {
			h.ckptStage = "Captured"
			cutBefore := h.cstore.PendingCutSize()
			prevVis := h.scanVisibleCold()
			if err := h.part.Requeue(h.ctx, RequeueReq{
				ItemKey:  h.itemHash["i1"],
				Token:    h.oracle["i1"].token,
				NewAtMS:  h.atMSFor(2, false),
				ClientID: "w1",
			}); err != nil {
				duringErr = err
				return
			}
			h.oracle["i1"].leased = false
			h.oracle["i1"].at = 2
			h.syncOverlayAfterSingleOp("Requeue", cutBefore, prevVis)
			h.observe("Requeue")

			h.spillHot()
		}
		h.checkpoint()
		h.during = nil
		if duringErr != nil {
			t.Fatalf("concurrent op during Checkpoint: %v", duringErr)
		}
		h.flushIndex()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_spill_during_ckpt", 2)
	})

	// 9. Checkpoint mid-replay (mode == "Recovering") succeeds cleanly under
	// Single-Cut without ErrReplayIncomplete, followed by crash and remaining replay.
	t.Run("CheckpointDuringRecoveringMode", func(t *testing.T) {
		h := newCRConformHarness(t, 611, sim.PowerLossDropAll)
		h.enqueue("i1", 1, true)
		h.checkpoint()
		h.enqueue("i2", 2, true)
		h.reschedule("i1", 3, true)
		h.flushIndex()
		// Crash and replay only 1 of 2 post-ckpt envelopes (stays in Recovering mode).
		h.crashAndOpen(false, 1)
		if h.specMode != "Recovering" {
			t.Fatalf("expected Recovering mode after partial replay, got %s", h.specMode)
		}
		// Single-Cut allows Checkpoint in Recovering mode!
		h.checkpoint()
		h.crashAndOpen(false, 0)
		h.checkConform(bin, "v2_singlecut_ckpt_during_recovering", 2)
	})
}

// TestQueueV2SingleCutConform_Random runs 24 seeded random multi-crash
// workloads (6 in -short) against the real Queue v2 + coldstore + coldlog +
// pebblepool + SimFS stack and checks EVERY recorded behavior against
// QueueV2SingleCut.tla via everystate conform (ZERO -stutter, ZERO idxLive
// wildcards).
func TestQueueV2SingleCutConform_Random(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	seeds := 24
	if testing.Short() {
		seeds = 6
	}
	for seed := int64(1); seed <= int64(seeds); seed++ {
		mode := sim.PowerLossDropAll
		if seed%2 == 0 {
			mode = sim.PowerLossReorderSubset
		}
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			h := newCRConformHarness(t, seed+2000, mode)
			rng := rand.New(rand.NewSource(seed))

			steps := 20
			for step := 0; step < steps && len(h.wal) < crConformMaxSeq-2; step++ {
				pickLive := func(leased bool) (string, bool) {
					var cands []string
					for _, name := range crConformItems {
						o := h.oracle[name]
						if o.live && o.leased == leased {
							cands = append(cands, name)
						}
					}
					if len(cands) == 0 {
						return "", false
					}
					return cands[rng.Intn(len(cands))], true
				}
				pickDead := func() (string, bool) {
					var cands []string
					for _, name := range crConformItems {
						if !h.oracle[name].live {
							cands = append(cands, name)
						}
					}
					if len(cands) == 0 {
						return "", false
					}
					return cands[rng.Intn(len(cands))], true
				}
				hasAnyLive := func() bool {
					for _, name := range crConformItems {
						if h.oracle[name].live {
							return true
						}
					}
					return false
				}

				op := rng.Intn(100)
				switch {
				case op < 24:
					if name, ok := pickDead(); ok {
						dt := crConformDueTimes[rng.Intn(len(crConformDueTimes))]
						h.enqueue(name, dt, rng.Intn(2) == 0)
					}
				case op < 38:
					h.claimOne()
				case op < 51:
					if name, ok := pickLive(true); ok {
						dt := crConformDueTimes[rng.Intn(len(crConformDueTimes))]
						h.requeue(name, dt, rng.Intn(2) == 0)
					}
				case op < 60:
					if name, ok := pickLive(false); ok {
						o := h.oracle[name]
						newDT := crConformDueTimes[rng.Intn(len(crConformDueTimes))]
						if newDT == o.at {
							newDT = (newDT % len(crConformDueTimes)) + 1
						}
						h.reschedule(name, newDT, rng.Intn(2) == 0)
					}
				case op < 68:
					if name, ok := pickLive(true); ok {
						h.ack(name)
					}
				case op < 74:
					if name, ok := pickLive(false); ok {
						h.cancelItem(name)
					} else if name, ok := pickLive(true); ok {
						h.cancelItem(name)
					}
				case op < 78:
					if hasAnyLive() {
						h.cancelScope()
						if rng.Intn(2) == 0 {
							h.flushIndex()
							h.runGC()
						}
					}
				case op < 82:
					h.spillHot()
				case op < 89:
					if h.part.AppliedSeq() > h.part.CheckpointSeq() || !h.part.hasCheckpointed {
						// ~25% of checkpoints inject a FileWritten crash right before CommitCheckpointCut.
						if rng.Intn(4) == 0 && h.crashesSoFar < crConformMaxCrashes-1 {
							h.checkpointCrashBeforeCommitCut()
							h.crashAndOpen(rng.Intn(4) == 0, 0)
						} else {
							h.checkpoint()
							if rng.Intn(2) == 0 {
								h.advanceWALFloor()
							}
							if rng.Intn(2) == 0 {
								h.runGC()
							}
						}
					}
				case op < 93:
					h.flushIndex()
				default:
					if h.crashesSoFar < crConformMaxCrashes-1 && len(h.wal) > 0 {
						if rng.Intn(2) == 0 {
							h.flushIndex()
						}
						lowMem := rng.Intn(3) == 0
						if rng.Intn(3) == 0 && h.crashesSoFar < crConformMaxCrashes-2 && int(h.part.AppliedSeq()) > int(h.part.CheckpointSeq())+1 {
							h.crashAndOpen(lowMem, 1)
							if rng.Intn(2) == 0 {
								h.flushIndex()
							}
							h.crashAndOpen(rng.Intn(3) == 0, 0)
						} else {
							h.crashAndOpen(lowMem, 0)
						}
					}
				}
			}
			if h.crashesSoFar < crConformMaxCrashes && len(h.wal) > 0 {
				h.flushIndex()
				h.crashAndOpen(false, 0)
			}

			h.checkConform(bin, fmt.Sprintf("v2_singlecut_random_seed_%d", seed), h.minHidden)
		})
	}
}

// TestQueueV2SingleCut_NegativeControls verifies that ALL 6 real crash bugs
// modeled as Bug* switches in QueueV2SingleCut.tla genuinely violate Safety
// under everystate (exit code 12).
func TestQueueV2SingleCut_NegativeControls(t *testing.T) {
	bin := findCoreSpecEverystate(t)
	specDir := coreSpecDir(t)
	specPath := filepath.Join(specDir, "QueueV2SingleCut.tla")

	bugCfgs := []string{
		"QueueV2SingleCut_BugDirectDeletePreCkptRow.cfg",
		"QueueV2SingleCut_BugIngestCollidingSameIDRow.cfg",
		"QueueV2SingleCut_BugCommitCutBeforeCkptRename.cfg",
		"QueueV2SingleCut_BugSkipPendingCutOnOpen.cfg",
		"QueueV2SingleCut_BugReapplyCommittedCut.cfg",
		"QueueV2SingleCut_BugLowMemNoInProgDedup.cfg",
	}

	for _, cfg := range bugCfgs {
		t.Run(strings.TrimSuffix(cfg, ".cfg"), func(t *testing.T) {
			cmd := exec.Command(
				bin,
				"-workers", "4",
				"-deadlock",
				"-config", filepath.Join(specDir, cfg),
				specPath,
			)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 12 {
				t.Fatalf("negative control %s MUST fail with exit code 12 (safety violation), got err=%v\n%s",
					cfg, err, string(out))
			}
			if !strings.Contains(string(out), "Invariant Safety is violated") {
				t.Fatalf("negative control %s exited 12 without Safety violation:\n%s", cfg, string(out))
			}
		})
	}
}
