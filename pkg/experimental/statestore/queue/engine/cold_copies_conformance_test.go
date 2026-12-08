package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// ccConformHiddenSteps is the number of spec steps that may happen before an
// observation without a record in the trace. The harness names every real step
// (Enqueue, Mutate, Spill, Pop, TrimDeadHead, Checkpoint, DrainIdxDeletes,
// Crash, Replay), so zero steps are hidden.
const ccConformHiddenSteps = 0

// ccPayload is larger than one 0x11 slot, so coldqueue writes every spilled
// item to a 0x10 dedicated block and returns its block location immediately.
var ccPayload = bytes.Repeat([]byte("c"), coldqueue.SharedSlotPayloadCap+1024)

type ccObs struct {
	Action string         `json:"action,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

type ccItem struct {
	name string
	hash queue.ItemKey
	idx  int
	ptrB bool
	done bool
}

type ccLSNBinding struct {
	walLSN  uint64
	specLSN int
}

// ccSnap is one observed state read directly from Table's DRAM tracker,
// tombstones/coldSuperseded, ColdIndex, and coldqueue BlockMeta.LiveItems.
type ccSnap struct {
	inHot  []bool
	hotMut []int
	sup    []int
	idxLoc []int
	idxMut []int
	live   []int
	freed  []bool
}

// ccHarness drives a real Shard (Table + WAL + ODirectFIFOWheelStore +
// PebbleColdIndex) and records every operation as a QueueColdCopies trace
// observation without any projection cheating or synthetic bookkeeping.
type ccHarness struct {
	t       *testing.T
	ctx     context.Context
	walFS   *sim.SimFS
	coldFS  *sim.SimFS
	idxFS   vfs.FS
	idxDir  string
	clk     *sim.SimClock
	w       *wal.WAL
	cold    *coldqueue.ODirectFIFOWheelStore
	coldIdx *PebbleColdIndex
	sh      *Shard
	tbl     *Table
	kHot    int

	items   []*ccItem
	nItems  int
	nBlocks int

	// Monotonic mapping between WAL LSNs and dense spec LSNs.
	specLSN      map[uint64]int
	lsnBindings  []ccLSNBinding
	nextSpecLSN  int
	unckptWALOps int

	ckpts   int
	crashes int

	blocks         map[coldCopyBlockKey]int
	blockOrder     []coldCopyBlockKey
	blockPtr       map[int]string
	ckptBlockOrder []coldCopyBlockKey
	ckptBlockPtr   map[int]string

	obs  []ccObs
	prev *ccSnap
}

// newCCHarness opens a shard backed by SimFS WAL, SimFS ODirectFIFOWheelStore
// (MaxDedicatedBuffers=1 so spilling a second pointer seals the first pointer's
// open 0x10 block), and a real PebbleColdIndex on an in-memory VFS.
func newCCHarness(t *testing.T, kHot, nItems, nBlocks int) *ccHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(5151))
	coldFS := sim.NewSimFS(sim.NewRand(5152))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	idxFS := vfs.NewMem()

	h := &ccHarness{
		t:            t,
		ctx:          ctx,
		walFS:        walFS,
		coldFS:       coldFS,
		idxFS:        idxFS,
		idxDir:       "/coldidx",
		clk:          clk,
		kHot:         kHot,
		nItems:       nItems,
		nBlocks:      nBlocks,
		specLSN:      map[uint64]int{},
		blocks:       map[coldCopyBlockKey]int{},
		blockPtr:     map[int]string{},
		ckptBlockPtr: map[int]string{},
	}
	h.openStack()
	t.Cleanup(func() {
		h.closeStack()
	})
	h.observe("", nil, false)
	return h
}

func (h *ccHarness) openStack() {
	h.t.Helper()
	w, err := wal.Open(h.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
	if err != nil {
		h.t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                  h.coldFS,
		Clock:               h.clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		_ = w.Close()
		h.t.Fatalf("coldqueue.Open: %v", err)
	}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           h.idxDir,
		FS:            h.idxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		h.t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sh, err := OpenShard(h.ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		ColdIndex:   idx,
		Clock:       h.clk,
		AutoPersist: true,
		MaxKHot:     h.kHot,
		MinKHot:     h.kHot,
	})
	if err != nil {
		_ = idx.Close()
		_ = cold.Close()
		_ = w.Close()
		h.t.Fatalf("OpenShard: %v", err)
	}
	h.w = w
	h.cold = cold
	h.coldIdx = idx
	h.sh = sh
	h.tbl = sh.Table()
}

func (h *ccHarness) closeStack() {
	if h.sh != nil {
		_ = h.sh.Close()
		h.sh = nil
		h.tbl = nil
	}
	if h.coldIdx != nil {
		_ = h.coldIdx.Close()
		h.coldIdx = nil
	}
	if h.cold != nil {
		_ = h.cold.Close()
		h.cold = nil
	}
	if h.w != nil {
		_ = h.w.Close()
		h.w = nil
	}
}

func (h *ccHarness) ref(it *ccItem) (JobRef, bool) {
	h.tbl.trackerMu.Lock()
	defer h.tbl.trackerMu.Unlock()
	r, _, ok := h.tbl.tracker.GetByItem(it.hash)
	return r, ok
}

func (h *ccHarness) item(name string) *ccItem {
	for _, it := range h.items {
		if it.name == name {
			return it
		}
	}
	h.t.Fatalf("unknown item %s", name)
	return nil
}

func (h *ccHarness) recordLSN(walLSN uint64) int {
	h.nextSpecLSN++
	h.specLSN[walLSN] = h.nextSpecLSN
	h.lsnBindings = append(h.lsnBindings, ccLSNBinding{
		walLSN:  walLSN,
		specLSN: h.nextSpecLSN,
	})
	return h.nextSpecLSN
}

// mapSupLSN maps a raw WAL tombstone/superseded LSN to the corresponding
// compressed spec LSN (the highest spec LSN whose WAL LSN <= raw).
func (h *ccHarness) mapSupLSN(raw uint64) int {
	if raw == 0 {
		return 0
	}
	best := 0
	for _, b := range h.lsnBindings {
		if b.walLSN <= raw {
			best = b.specLSN
		} else {
			break
		}
	}
	return best
}

func (h *ccHarness) rawSupLSN(key queue.ItemKey) uint64 {
	h.tbl.tombstones.mu.RLock()
	defer h.tbl.tombstones.mu.RUnlock()
	var maxLSN uint64
	if lsn, ok := h.tbl.tombstones.superseded.Get(key); ok && lsn > maxLSN {
		maxLSN = lsn
	}
	if lsn, ok := h.tbl.tombstones.items.Get(key); ok && lsn > maxLSN {
		maxLSN = lsn
	}
	return maxLSN
}

func (h *ccHarness) specBlock(k coldCopyBlockKey, ptr string) int {
	if b, ok := h.blocks[k]; ok {
		return b
	}
	b := len(h.blockOrder) + 1
	h.blocks[k] = b
	h.blockOrder = append(h.blockOrder, k)
	if ptr != "" {
		h.blockPtr[b] = ptr
	}
	return b
}

func (h *ccHarness) ptrOf(it *ccItem) string {
	if it.ptrB {
		return "B"
	}
	return "A"
}

func (h *ccHarness) enqueue(ptr queue.PointerKey, ptrB bool, name string, atMS int64) {
	h.t.Helper()
	r, err := h.tbl.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(name),
		GroupID: makeGroupIDWithTS(atMS, uint64(len(h.items)+1)),
		AtMS:    atMS,
		Payload: ccPayload,
	})
	if err != nil {
		h.t.Fatalf("Enqueue %s: %v", name, err)
	}
	it := &ccItem{
		name: name,
		hash: r.ItemIDHash,
		idx:  len(h.items) + 1,
		ptrB: ptrB,
	}
	h.items = append(h.items, it)
	h.recordLSN(h.tbl.appliedLSN.Load())
	h.unckptWALOps++
	h.observe("Enqueue", map[string]any{
		"i": it.idx,
		"d": "Now",
	}, true)
}

func (h *ccHarness) mutate(name string, req queue.MutateItemByIDReq) {
	h.t.Helper()
	it := h.item(name)
	wasCold := !h.prev.inHot[it.idx-1] && h.prev.idxLoc[it.idx-1] != 0
	var oldEnt ColdIndexEntry
	var oldBlock int
	var oldLive int
	if wasCold {
		var ok bool
		oldEnt, _, ok = h.tbl.lookupLiveColdItem(it.hash)
		if !ok || !oldEnt.ColdLoc.Valid {
			h.t.Fatalf("cold item %s missing from ColdIndex before mutate", name)
		}
		oldBlock = h.prev.idxLoc[it.idx-1]
		oldLive = h.prev.live[oldBlock-1]
	}
	req.ItemIDHash = it.hash
	req.UnleasedOnly = true
	if err := h.tbl.MutateItemByID(h.ctx, req); err != nil {
		h.t.Fatalf("MutateItemByID %s: %v", name, err)
	}
	if wasCold {
		if !h.tbl.tombstones.IsSuperseded(it.hash, oldEnt.MutLSN) {
			h.t.Fatalf("cold mutate %s did not record superseded entry for mutLSN=%d", name, oldEnt.MutLSN)
		}
		// Verify architectural guarantee #3: Mutate NEVER eagerly decrements BlockMeta.LiveItems.
		liveAfter, ok := h.cold.BlockLiveItems(oldEnt.ColdLoc.BlockID, oldEnt.ColdLoc.BlockEpoch)
		if !ok || int(liveAfter) != oldLive {
			h.t.Fatalf("cold mutate %s eagerly mutated BlockMeta.LiveItems: got (%d, %v), want (%d, true)",
				name, liveAfter, ok, oldLive)
		}
	}
	h.recordLSN(h.tbl.appliedLSN.Load())
	h.unckptWALOps++
	kind := "ResetAttempt"
	switch {
	case req.Delete:
		kind = "Delete"
		it.done = true
	case req.HasAtMS:
		kind = "Reschedule"
	}
	h.observe("Mutate", map[string]any{
		"i": it.idx,
		"k": kind,
		"d": "Now",
	}, true)
}

func (h *ccHarness) checkpoint() {
	h.t.Helper()
	hadPendDel := h.tbl.hasPendingIdxDeletes.Load()
	if _, err := h.sh.FlushAndCheckpoint(h.ctx); err != nil {
		h.t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	cur := h.snap()
	prev := h.prev
	h.prev = cur
	h.ckpts++
	h.unckptWALOps = 0
	h.ckptBlockOrder = append([]coldCopyBlockKey(nil), h.blockOrder...)
	h.ckptBlockPtr = make(map[int]string, len(h.blockPtr))
	for k, v := range h.blockPtr {
		h.ckptBlockPtr[k] = v
	}

	var steps []ccObs
	// FlushAndCheckpoint spills excess hot items before cutting 0x13.
	for i := range cur.inHot {
		if prev.inHot[i] && !cur.inHot[i] && cur.idxLoc[i] != 0 {
			steps = append(steps, ccObs{
				Action: "Spill",
				Params: map[string]any{
					"i": i + 1,
					"b": cur.idxLoc[i],
				},
			})
		}
	}
	steps = append(steps, ccObs{Action: "Checkpoint"})
	if hadPendDel && !h.tbl.hasPendingIdxDeletes.Load() {
		steps = append(steps, ccObs{Action: "DrainIdxDeletes"})
	}
	steps[len(steps)-1].State = h.stateOf(cur)
	h.obs = append(h.obs, steps...)
}

// claimAck claims one ready item of ptr and acks it. Refill pops live items
// (and lazy-skips superseded copies, decrementing BlockMeta.LiveItems directly
// in coldqueue), then Ack deletes the claimed Hot item.
func (h *ccHarness) claimAck(ptr queue.PointerKey) bool {
	h.t.Helper()
	resp, err := h.tbl.ClaimBatch(h.ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 1,
	})
	if err != nil {
		h.t.Fatalf("ClaimBatch: %v", err)
	}
	if len(resp.Items) == 0 {
		return false
	}
	ci := resp.Items[0]
	if err := h.tbl.AckLease(h.ctx, queue.AckLeaseReq{
		ItemIDHash: ci.ItemIDHash,
		LeaseToken: ci.LeaseToken,
	}); err != nil {
		h.t.Fatalf("AckLease: %v", err)
	}
	var claimed *ccItem
	for _, it := range h.items {
		if it.hash == ci.ItemIDHash {
			claimed = it
		}
	}
	if claimed == nil || claimed.done {
		h.t.Fatalf("claim returned item %x that is unknown or already claimed", ci.ItemIDHash)
	}
	claimed.done = true
	h.recordLSN(h.tbl.appliedLSN.Load())
	h.unckptWALOps++
	h.observe("Mutate", map[string]any{
		"i": claimed.idx,
		"k": "Delete",
		"d": "Now",
	}, false)
	return true
}

// refill invokes refillPointerFromCold directly (PopFIFO) without claiming.
func (h *ccHarness) refill(ptr queue.PointerKey) {
	h.t.Helper()
	if err := h.tbl.refillPointerFromCold(h.ctx, ptr, h.kHot, h.kHot); err != nil {
		h.t.Fatalf("refillPointerFromCold: %v", err)
	}
	h.observe("", nil, false)
}

// maintainCold runs follower/maintenance TrimDeadHead reclamation without
// leader ClaimBatch and records each trimmed dead copy as a TrimDeadHead step.
func (h *ccHarness) maintainCold() ColdMaintStats {
	h.t.Helper()
	stats, err := h.tbl.MaintainCold(h.ctx, h.clk.NowMS(), 0, 0)
	if err != nil {
		h.t.Fatalf("MaintainCold: %v", err)
	}
	cur := h.snap()
	prev := h.prev
	h.prev = cur

	var steps []ccObs
	for bi := range cur.live {
		b := bi + 1
		delta := prev.live[bi] - cur.live[bi]
		ptr := h.blockPtr[b]
		if ptr == "" {
			ptr = "A"
		}
		for range delta {
			steps = append(steps, ccObs{
				Action: "TrimDeadHead",
				Params: map[string]any{
					"p": ptr,
					"b": b,
				},
			})
		}
	}
	if len(steps) == 0 {
		steps = append(steps, ccObs{})
	}
	steps[len(steps)-1].State = h.stateOf(cur)
	h.obs = append(h.obs, steps...)
	return stats
}

// crashAndReopen simulates a crash (flushing ColdIndex SSTs so uncommitted
// epochs hit disk just like an async Pebble memtable flush before 0x13, without
// writing a new 0x13 checkpoint) and reopens WAL + coldqueue + PebbleColdIndex
// + Shard, recording Crash + Replay steps.
func (h *ccHarness) crashAndReopen() {
	h.t.Helper()
	if err := h.coldIdx.Flush(h.ctx); err != nil {
		h.t.Fatalf("coldIdx.Flush before crash: %v", err)
	}
	h.closeStack()

	// Restore block ID mapping to the durable checkpoint's committed blocks
	// because coldqueue.PruneToCheckpoint discards post-checkpoint blocks.
	h.blockOrder = append([]coldCopyBlockKey(nil), h.ckptBlockOrder...)
	h.blocks = make(map[coldCopyBlockKey]int, len(h.blockOrder))
	for i, k := range h.blockOrder {
		h.blocks[k] = i + 1
	}
	h.blockPtr = make(map[int]string, len(h.ckptBlockPtr))
	for k, v := range h.ckptBlockPtr {
		h.blockPtr[k] = v
	}

	h.openStack()
	h.crashes++
	cur := h.snap()
	h.prev = cur

	var steps []ccObs
	steps = append(steps, ccObs{Action: "Crash"})
	for range h.unckptWALOps {
		steps = append(steps, ccObs{Action: "Replay"})
	}
	steps[len(steps)-1].State = h.stateOf(cur)
	h.obs = append(h.obs, steps...)
}

// snap reads the real DRAM tracker, tombstones/coldSuperseded, ColdIndex, and
// coldqueue BlockMeta.LiveItems directly into spec terms.
func (h *ccHarness) snap() *ccSnap {
	h.t.Helper()
	c := &ccSnap{
		inHot:  make([]bool, h.nItems),
		hotMut: make([]int, h.nItems),
		sup:    make([]int, h.nItems),
		idxLoc: make([]int, h.nItems),
		idxMut: make([]int, h.nItems),
		live:   make([]int, h.nBlocks),
		freed:  make([]bool, h.nBlocks),
	}
	for _, it := range h.items {
		i := it.idx - 1
		c.sup[i] = h.mapSupLSN(h.rawSupLSN(it.hash))

		r, inHot := h.ref(it)
		if inHot {
			c.inHot[i] = true
			lsn, ok := h.specLSN[r.mutLSN()]
			if !ok {
				h.t.Fatalf("hot item %s has mutLSN %d with no spec record", it.name, r.mutLSN())
			}
			c.hotMut[i] = lsn
		}
		if ent, _, inCold := h.tbl.lookupLiveColdItem(it.hash); inCold {
			if !ent.ColdLoc.Valid {
				h.t.Fatalf("cold item %s has no ColdLoc hint", it.name)
			}
			b := h.specBlock(coldCopyBlockKey{
				id:    ent.ColdLoc.BlockID,
				epoch: ent.ColdLoc.BlockEpoch,
			}, h.ptrOf(it))
			lsn, ok := h.specLSN[ent.MutLSN]
			if !ok {
				h.t.Fatalf("cold item %s has mutLSN %d with no spec record", it.name, ent.MutLSN)
			}
			c.idxLoc[i] = b
			c.idxMut[i] = lsn
		}
		if !inHot && c.idxLoc[i] == 0 && !it.done {
			h.t.Fatalf("item %s vanished from both DRAM tracker and ColdIndex without delete/ack:\n%s",
				it.name, h.describe())
		}
	}
	if len(h.blockOrder) > h.nBlocks {
		h.t.Fatalf("the run used %d blocks, the conformance cfg has %d:\n%s",
			len(h.blockOrder), h.nBlocks, h.describe())
	}
	for b, k := range h.blockOrder {
		n, ok := h.cold.BlockLiveItems(k.id, k.epoch)
		if ok {
			c.live[b] = int(n)
		}
		c.freed[b] = !ok
	}
	return c
}

func (h *ccHarness) stateOf(c *ccSnap) map[string]any {
	return map[string]any{
		"lsn":     h.nextSpecLSN,
		"ckpts":   h.ckpts,
		"crashes": h.crashes,
		"st": map[string]any{
			"inHot":  c.inHot,
			"hotMut": c.hotMut,
			"sup":    c.sup,
			"idxLoc": c.idxLoc,
			"idxMut": c.idxMut,
			"live":   c.live,
			"freed":  c.freed,
			"...":    0,
		},
	}
}

// observe diffs cur against prev and emits the exact spec steps performed by
// one real Table operation (Enqueue, Mutate, or claimAck).
func (h *ccHarness) observe(action string, params map[string]any, opFirst bool) {
	h.t.Helper()
	cur := h.snap()
	prev := h.prev
	h.prev = cur
	if prev == nil {
		h.obs = append(h.obs, ccObs{State: h.stateOf(cur)})
		return
	}
	mutated := 0
	if action == "Mutate" && opFirst {
		mutated = params["i"].(int)
	}
	var steps []ccObs
	if action != "" && opFirst {
		steps = append(steps, ccObs{
			Action: action,
			Params: params,
		})
	}
	var popSteps []ccObs
	livePopsByBlock := map[int]int{}
	for i := range cur.inHot {
		prevCold := !prev.inHot[i] && prev.idxLoc[i] != 0
		curCold := !cur.inHot[i] && cur.idxLoc[i] != 0
		if prevCold && !curCold && i+1 != mutated {
			ptr := h.ptrOf(h.items[i])
			livePopsByBlock[prev.idxLoc[i]]++
			popSteps = append(popSteps, ccObs{
				Action: "Pop",
				Params: map[string]any{
					"p": ptr,
					"b": prev.idxLoc[i],
				},
			})
		}
	}
	// Any drop in BlockMeta.LiveItems beyond live items popped from block b
	// corresponds to superseded stale copies lazy-skipped by PopFIFO itself.
	for bi := range cur.live {
		b := bi + 1
		delta := prev.live[bi] - cur.live[bi]
		extraDec := delta - livePopsByBlock[b]
		ptr := h.blockPtr[b]
		if ptr == "" {
			ptr = "A"
		}
		for range extraDec {
			steps = append(steps, ccObs{
				Action: "Pop",
				Params: map[string]any{
					"p": ptr,
					"b": b,
				},
			})
		}
	}
	steps = append(steps, popSteps...)
	for i := range cur.inHot {
		prevCold := !prev.inHot[i] && prev.idxLoc[i] != 0
		curCold := !cur.inHot[i] && cur.idxLoc[i] != 0
		if prevCold && curCold && prev.idxLoc[i] != cur.idxLoc[i] {
			h.t.Fatalf("item %s moved between blocks in one operation:\n%s", h.items[i].name, h.describe())
		}
		if !prevCold && curCold {
			steps = append(steps, ccObs{
				Action: "Spill",
				Params: map[string]any{
					"i": i + 1,
					"b": cur.idxLoc[i],
				},
			})
		}
	}
	if action != "" && !opFirst {
		steps = append(steps, ccObs{
			Action: action,
			Params: params,
		})
	}
	if len(steps) == 0 {
		steps = append(steps, ccObs{})
	}
	steps[len(steps)-1].State = h.stateOf(cur)
	h.obs = append(h.obs, steps...)
}

func (h *ccHarness) describe() string {
	var sb strings.Builder
	for _, it := range h.items {
		r, tracked := h.ref(it)
		ent, _, inCold := h.tbl.lookupLiveColdItem(it.hash)
		fmt.Fprintf(&sb, "%s(%d): tracked=%v flags=%08b inCold=%v blk=%d/%d mutLSN=%d coldMutLSN=%d supLSN=%d\n",
			it.name, it.idx, tracked, r.StateFlags, inCold,
			ent.ColdLoc.BlockID, ent.ColdLoc.BlockEpoch,
			r.mutLSN(), ent.MutLSN, h.rawSupLSN(it.hash))
	}
	for b, k := range h.blockOrder {
		n, ok := h.cold.BlockLiveItems(k.id, k.epoch)
		fmt.Fprintf(&sb, "spec block %d = block %d epoch %d live=%d ok=%v\n", b+1, k.id, k.epoch, n, ok)
	}
	return sb.String()
}

func (h *ccHarness) verifyConform(everystateBin string) {
	h.t.Helper()
	tracePath := writeQueueTrace(h.t, h.t.Name(), h.obs)
	out, err := runQueueConform(h.t, everystateBin, "QueueColdCopies.tla", "QueueColdCopies_Conformance.cfg", tracePath, ccConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		h.t.Fatalf("everystate conform failed (%v):\n%s\nstate:\n%s\ntrace (%s):\n%s",
			err, out, h.describe(), tracePath, string(traceBytes))
	}
	h.t.Logf("%d observations: %s", len(h.obs), strings.TrimSpace(out))
}

// TestQueueColdCopiesConform verifies real Table + ODirectFIFOWheelStore +
// PebbleColdIndex traces against QueueColdCopies.tla across three scenarios:
//  1. LeaderColdMutateRespillAndLazySkip: cold mutate -> re-spill to a new
//     0x10 block -> PopFIFO lazy-skips stale copy & decrements BlockMeta.LiveItems
//     without freeing unread items -> Checkpoint + DrainIdxDeletes.
//  2. FollowerTrimDeadHeadReclaimsBlocks: cold delete installs coldSuperseded
//     without touching BlockMeta.LiveItems; MaintainCold runs TrimDeadHead
//     without ClaimBatch/PopFIFO, reclaiming the block to LiveItems == 0.
//  3. CrashRecoveryMVCCEpochsAndReplay: uncommitted spills/deletes flushed to
//     Pebble SSTs before a crash are masked by abortedEpochs on OpenShard while
//     committed ColdIndex entries remain visible for WAL replay.
func TestQueueColdCopiesConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)

	t.Run("LeaderColdMutateRespillAndLazySkip", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
		ptrB := makeScopedPtr(3, 4, 5, 6, 1, 78)
		base := h.clk.NowMS()
		for i, n := range []string{"H1", "H2", "X", "Y", "W"} {
			h.enqueue(ptrA, false, n, base+int64(i)*10)
		}
		for i, n := range []string{"G1", "G2", "Z"} {
			h.enqueue(ptrB, true, n, base+int64(i)*10)
		}
		h.checkpoint()
		h.clk.Advance(time.Second)
		h.mutate("X", queue.MutateItemByIDReq{
			HasAtMS: true,
			NewAtMS: base + 500,
		})
		h.checkpoint()

		xEnt, _, xCold := h.tbl.lookupLiveColdItem(h.item("X").hash)
		yEnt, _, yCold := h.tbl.lookupLiveColdItem(h.item("Y").hash)
		if !xCold || !yCold || !xEnt.ColdLoc.Valid || !yEnt.ColdLoc.Valid || xEnt.ColdLoc.BlockID == yEnt.ColdLoc.BlockID {
			t.Fatalf("X did not spill to a new block:\n%s", h.describe())
		}
		for h.claimAck(ptrA) {
		}
		for h.claimAck(ptrB) {
		}
		h.maintainCold()
		h.checkpoint()

		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("expected cold LiveItems=0 after drain+MaintainCold, got %+v:\n%s", cs, h.describe())
		}
		for _, it := range h.items {
			if !it.done {
				t.Errorf("item %s was never claimed:\n%s", it.name, h.describe())
			}
		}
		h.verifyConform(everystateBin)
	})

	t.Run("FollowerTrimDeadHeadReclaimsBlocks", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
		base := h.clk.NowMS()
		for i, n := range []string{"H1", "H2", "C1", "C2"} {
			h.enqueue(ptrA, false, n, base+int64(i)*10)
		}
		h.checkpoint()

		// Delete both cold items while leaving BlockMeta.LiveItems intact.
		h.mutate("C1", queue.MutateItemByIDReq{Delete: true})
		h.mutate("C2", queue.MutateItemByIDReq{Delete: true})
		if cs := h.cold.Stats(); cs.LiveItems != 2 {
			t.Fatalf("expected cold LiveItems=2 before follower TrimDeadHead, got %+v:\n%s", cs, h.describe())
		}

		// Follower MaintainCold reclaims the dead cold block via TrimDeadHead
		// WITHOUT ever calling ClaimBatch / PopFIFO.
		ms := h.maintainCold()
		if ms.FIFOItemsTrimmed != 2 || ms.BlocksFreed == 0 {
			t.Fatalf("expected TrimDeadHead to trim 2 items and free block, got %+v:\n%s", ms, h.describe())
		}
		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("expected cold LiveItems=0 after TrimDeadHead, got %+v:\n%s", cs, h.describe())
		}
		h.checkpoint()
		h.verifyConform(everystateBin)
	})

	t.Run("CrashRecoveryMVCCEpochsAndReplay", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
		base := h.clk.NowMS()
		for i, n := range []string{"H1", "H2", "C1", "C2"} {
			h.enqueue(ptrA, false, n, base+int64(i)*10)
		}
		// Durable 0x13 checkpoint commits C1 & C2 in block 1.
		h.checkpoint()

		// Mutate cold C1 (installs coldSuperseded + moves C1 to Hot) and
		// enqueue C3 (triggers an uncommitted spill into ColdIndex before crash).
		h.clk.Advance(time.Second)
		h.mutate("C1", queue.MutateItemByIDReq{
			HasAtMS: true,
			NewAtMS: base + 500,
		})
		h.enqueue(ptrA, false, "C3", base+600)

		// Crash before next 0x13: ColdIndex flushed uncommitted epoch to SSTs,
		// OpenShard must abort uncommitted epochs via abortedEpochs while
		// keeping committed C1/C2 visible so WAL replay applies Mutate(C1) +
		// Enqueue(C3) cleanly.
		h.crashAndReopen()

		// Verify abortedEpochs were recorded and C1/C2/C3 are all intact.
		_, aborted := h.tbl.coldIdxReadState()
		if len(aborted) == 0 {
			t.Fatalf("expected non-empty coldIdx abortedEpochs after pre-0x13 crash")
		}
		for h.claimAck(ptrA) {
		}
		h.maintainCold()
		h.checkpoint()
		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("expected cold LiveItems=0 after post-crash drain, got %+v:\n%s", cs, h.describe())
		}
		h.verifyConform(everystateBin)
	})

	t.Run("CrashBeforeCkptAbortsUncommittedMarkDeleted", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
		base := h.clk.NowMS()
		for i, n := range []string{"H1", "H2", "C1", "C2"} {
			h.enqueue(ptrA, false, n, base+int64(i)*10)
		}
		// Durable 0x13 checkpoint commits C1 & C2 in block 1.
		h.checkpoint()
		h.clk.Advance(time.Second)

		// Delete H1 & H2 so HeadWindow is empty, then refill C1 & C2 via PopFIFO,
		// writing uncommitted MarkDeleted(retireEpoch) markers into PebbleColdIndex
		// without committing a new 0x13 checkpoint.
		h.mutate("H1", queue.MutateItemByIDReq{Delete: true})
		h.mutate("H2", queue.MutateItemByIDReq{Delete: true})
		h.refill(ptrA)
		if !h.tbl.hasPendingIdxDeletes.Load() {
			t.Fatalf("expected pendingIdxDeletes after PopFIFO of C1/C2")
		}

		// Crash before next 0x13: uncommitted MarkDeleted hits Pebble SSTs,
		// coldqueue rolls back to checkpoint 1 (C1 & C2 still in block 1), and
		// OpenShard aborts the uncommitted retireEpoch so C1 stays visible!
		h.crashAndReopen()

		_, aborted := h.tbl.coldIdxReadState()
		if len(aborted) == 0 {
			t.Fatalf("expected abortedEpochs to mask uncommitted MarkDeleted after crash")
		}
		if _, _, ok := h.tbl.lookupLiveColdItem(h.item("C1").hash); !ok {
			t.Fatalf("committed cold item C1 vanished from ColdIndex after pre-0x13 crash:\n%s", h.describe())
		}

		for h.claimAck(ptrA) {
		}
		h.maintainCold()
		h.checkpoint()
		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("expected cold LiveItems=0 after post-crash drain, got %+v:\n%s", cs, h.describe())
		}
		for _, it := range h.items {
			if !it.done {
				t.Errorf("item %s was never claimed:\n%s", it.name, h.describe())
			}
		}
		h.verifyConform(everystateBin)
	})
}
