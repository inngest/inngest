package queue

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// ccConformHiddenSteps is the number of spec steps that may happen before an
// observation without a record in the trace.  the harness names every step,
// and a freed block takes its stale copies with it, so no step is hidden.
const ccConformHiddenSteps = 0

// ccPayload is larger than one 0x11 slot, so the store writes every spilled
// item to a 0x10 block and returns its block location at once.
var ccPayload = bytes.Repeat([]byte("c"), coldqueue.SharedSlotPayloadCap+1024)

type ccObs struct {
	Action string         `json:"action,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

type ccItem struct {
	name    string
	hash    ItemKey
	idx     int
	ptrB    bool
	done    bool
	doneLSN int
}

// ccSnap is one observed state in spec terms.
type ccSnap struct {
	tier  []string
	loc   []int
	mut   []int
	live  []int
	freed []bool
}

type ccPendingStale struct {
	block int
	item  int
}

// ccHarness drives a real Table over a real coldqueue store and records each
// state as a QueueColdCopies observation.  the tracker and ColdIndex give the
// tier, the mutLSN, and the block of each item.  the store gives the LiveItems
// of each block and whether the block is freed.
type ccHarness struct {
	t     *testing.T
	ctx   context.Context
	sh    *Shard
	tbl   *Table
	cold  *coldqueue.ODirectFIFOWheelStore
	clk   *sim.SimClock
	items []*ccItem

	// nItems and nBlocks are the sizes of Items and FifoBlocks in
	// QueueColdCopies_Conformance.cfg.
	nItems  int
	nBlocks int

	// specLSN maps a WAL LSN that the tracker or ColdIndex reports as a mutLSN
	// to the LSN of the matching spec record.  the spec has no record for a
	// claim, so its LSNs are dense.
	specLSN     map[uint64]int
	nextSpecLSN int
	blocks      map[coldCopyBlockKey]int
	blockOrder  []coldCopyBlockKey
	obs         []ccObs
	prev        *ccSnap

	// pendingStale records cold copies superseded by MutateItemByID whose
	// BlockMeta.LiveItems decrement happens lazily when PopFIFO/MaintainCold
	// skips or trims the dead copy.
	pendingStale []ccPendingStale
}

// newCCHarness opens a shard whose store keeps one open 0x10 block.  a spill
// on a second pointer seals the open block of the first pointer, so the next
// spill of the first pointer writes to a new block.
func newCCHarness(t *testing.T, kHot, nItems, nBlocks int) *ccHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(5151))
	coldFS := sim.NewSimFS(sim.NewRand(5152))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                  coldFS,
		Clock:               clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     kHot,
		MinKHot:     kHot,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	t.Cleanup(func() {
		_ = sh.Close()
		_ = cold.Close()
		_ = w.Close()
	})
	h := &ccHarness{
		t:       t,
		ctx:     ctx,
		sh:      sh,
		tbl:     sh.Table(),
		cold:    cold,
		clk:     clk,
		nItems:  nItems,
		nBlocks: nBlocks,
		specLSN: map[uint64]int{},
		blocks:  map[coldCopyBlockKey]int{},
	}
	h.observe("", nil, false)
	return h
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

// bindLSN maps the current mutLSN of it (from Hot/L0/InProg tracker or
// ColdIndex) to the next spec LSN.
func (h *ccHarness) bindLSN(it *ccItem) {
	h.nextSpecLSN++
	if r, ok := h.ref(it); ok {
		h.specLSN[r.mutLSN()] = h.nextSpecLSN
		return
	}
	if ent, _, ok := h.tbl.lookupLiveColdItem(it.hash); ok {
		h.specLSN[ent.MutLSN] = h.nextSpecLSN
	}
}

func (h *ccHarness) enqueue(ptr PointerKey, ptrB bool, name string, atMS int64) {
	h.t.Helper()
	r, err := h.tbl.Enqueue(h.ctx, EnqueueReq{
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
	h.bindLSN(it)
	h.observe("Enqueue", map[string]any{
		"i": it.idx,
		"d": "Now",
	}, true)
}

func (h *ccHarness) mutate(name string, req MutateItemByIDReq) {
	h.t.Helper()
	it := h.item(name)
	wasCold := h.prev.tier[it.idx-1] == "Cold"
	var oldEnt ColdIndexEntry
	var oldBlock int
	var oldLive int
	if wasCold {
		var ok bool
		oldEnt, _, ok = h.tbl.lookupLiveColdItem(it.hash)
		if !ok || !oldEnt.ColdLoc.Valid {
			h.t.Fatalf("cold item %s missing from ColdIndex before mutate", name)
		}
		oldBlock = h.prev.loc[it.idx-1]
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
		liveAfter, ok := h.cold.BlockLiveItems(oldEnt.ColdLoc.BlockID, oldEnt.ColdLoc.BlockEpoch)
		if !ok || int(liveAfter) != oldLive {
			h.t.Fatalf("cold mutate %s eagerly mutated BlockMeta.LiveItems: got (%d, %v), want (%d, true)",
				name, liveAfter, ok, oldLive)
		}
		h.pendingStale = append(h.pendingStale, ccPendingStale{
			block: oldBlock,
			item:  it.idx,
		})
	}
	h.bindLSN(it)
	kind := "ResetAttempt"
	switch {
	case req.Delete:
		kind = "Delete"
		it.done = true
		it.doneLSN = h.nextSpecLSN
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
	if _, err := h.sh.FlushAndCheckpoint(h.ctx); err != nil {
		h.t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	h.observe("", nil, false)
}

// claimAck claims one item of ptr and acks it.  the spec has no lease, so
// the observation after the ack matches the refill of cold items and a
// delete of the claimed item.  it returns false when no item is ready.
func (h *ccHarness) claimAck(ptr PointerKey) bool {
	h.t.Helper()
	resp, err := h.tbl.ClaimBatch(h.ctx, ClaimBatchReq{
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
	if err := h.tbl.AckLease(h.ctx, AckLeaseReq{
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
	h.nextSpecLSN++
	claimed.doneLSN = h.nextSpecLSN
	h.observe("Mutate", map[string]any{
		"i": claimed.idx,
		"k": "Delete",
		"d": "Now",
	}, false)
	return true
}

func (h *ccHarness) specBlock(k coldCopyBlockKey) int {
	if b, ok := h.blocks[k]; ok {
		return b
	}
	b := len(h.blockOrder) + 1
	h.blocks[k] = b
	h.blockOrder = append(h.blockOrder, k)
	return b
}

// snap reads the tracker and store state in spec terms.  an item not yet
// enqueued is "Absent", and a spec block that no tracker ref has named yet is
// unused.
func (h *ccHarness) snap() *ccSnap {
	h.t.Helper()
	c := &ccSnap{
		tier:  make([]string, h.nItems),
		loc:   make([]int, h.nItems),
		mut:   make([]int, h.nItems),
		live:  make([]int, h.nBlocks),
		freed: make([]bool, h.nBlocks),
	}
	for i := range c.tier {
		c.tier[i] = "Absent"
	}
	for _, it := range h.items {
		i := it.idx - 1
		if r, ok := h.ref(it); ok {
			c.tier[i] = "Hot"
			lsn, ok := h.specLSN[r.mutLSN()]
			if !ok {
				h.t.Fatalf("item %s has mutLSN %d with no spec record", it.name, r.mutLSN())
			}
			c.mut[i] = lsn
			continue
		}
		if ent, _, ok := h.tbl.lookupLiveColdItem(it.hash); ok {
			if !ent.ColdLoc.Valid {
				h.t.Fatalf("cold item %s has no block location", it.name)
			}
			c.tier[i] = "Cold"
			c.loc[i] = h.specBlock(coldCopyBlockKey{
				id:    ent.ColdLoc.BlockID,
				epoch: ent.ColdLoc.BlockEpoch,
			})
			lsn, ok := h.specLSN[ent.MutLSN]
			if !ok {
				h.t.Fatalf("cold item %s has mutLSN %d with no spec record", it.name, ent.MutLSN)
			}
			c.mut[i] = lsn
			continue
		}
		if !it.done {
			h.t.Fatalf("item %s left the tracker and ColdIndex without a claim or a delete", it.name)
		}
		c.tier[i] = "Done"
		c.mut[i] = it.doneLSN
	}
	if len(h.blockOrder) > h.nBlocks {
		h.t.Fatalf("the run used %d blocks, the conformance cfg has %d:\n%s", len(h.blockOrder), h.nBlocks, h.describe())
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

// stateOf returns c as a trace state.  every item in the run is due at once,
// so every due value is "Now".
func (h *ccHarness) stateOf(c *ccSnap) map[string]any {
	due := make([]string, h.nItems)
	for i := range due {
		due[i] = "Now"
	}
	return map[string]any{
		"lsn":     h.nextSpecLSN,
		"rp":      h.nextSpecLSN,
		"crashes": 0,
		"st": map[string]any{
			"tier":   c.tier,
			"loc":    c.loc,
			"mutLSN": c.mut,
			"due":    due,
			"live":   c.live,
			"freed":  c.freed,
			"...":    0,
		},
	}
}

// observe records the steps of one real operation.  an item that left the
// cold tier without a mutate is a pop from its old block, and an item that
// entered the cold tier is a spill to its new block.  with opFirst the
// operation comes before the pops and spills, as an enqueue that spills at
// once.  without it the operation comes after them, as a claim that refills
// cold items first.  the last step carries the full state.
func (h *ccHarness) observe(action string, params map[string]any, opFirst bool) {
	h.t.Helper()
	cur := h.snap()
	prev := h.prev
	h.prev = cur
	if prev == nil {
		h.obs = append(h.obs, ccObs{State: h.stateOf(cur)})
		return
	}
	// a mutate moves its cold item out of the cold tier with no pop.  a claim
	// pops its item first, so a claimed item gets a Pop step.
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
	for i := range cur.tier {
		if prev.tier[i] == "Cold" && cur.tier[i] != "Cold" && i+1 != mutated {
			ptr := "A"
			if h.items[i].ptrB {
				ptr = "B"
			}
			livePopsByBlock[prev.loc[i]]++
			popSteps = append(popSteps, ccObs{
				Action: "Pop",
				Params: map[string]any{
					"p": ptr,
					"b": prev.loc[i],
				},
			})
		}
	}
	// Any drop in BlockMeta.LiveItems beyond the live items popped from block b
	// corresponds to superseded stale copies skipped/trimmed in coldqueue.
	for bi := range cur.live {
		b := bi + 1
		delta := prev.live[bi] - cur.live[bi]
		extraDec := delta - livePopsByBlock[b]
		for extraDec > 0 {
			foundIdx := -1
			for idx, ps := range h.pendingStale {
				if ps.block == b {
					foundIdx = idx
					break
				}
			}
			if foundIdx < 0 {
				break
			}
			ps := h.pendingStale[foundIdx]
			h.pendingStale = append(h.pendingStale[:foundIdx], h.pendingStale[foundIdx+1:]...)
			steps = append(steps, ccObs{
				Action: "DrainDec",
				Params: map[string]any{
					"b": ps.block,
					"i": ps.item,
				},
			})
			extraDec--
		}
	}
	steps = append(steps, popSteps...)
	for i := range cur.tier {
		if prev.tier[i] == "Cold" && cur.tier[i] == "Cold" && prev.loc[i] != cur.loc[i] {
			h.t.Fatalf("item %s moved between blocks in one operation:\n%s", h.items[i].name, h.describe())
		}
		if prev.tier[i] != "Cold" && cur.tier[i] == "Cold" {
			steps = append(steps, ccObs{
				Action: "Spill",
				Params: map[string]any{
					"i": i + 1,
					"b": cur.loc[i],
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
		fmt.Fprintf(&sb, "%s(%d): tracked=%v flags=%08b inCold=%v blk=%d/%d type=%#x mutLSN=%d coldMutLSN=%d\n",
			it.name, it.idx, tracked, r.StateFlags, inCold,
			ent.ColdLoc.BlockID, ent.ColdLoc.BlockEpoch, ent.ColdLoc.BlockType,
			r.mutLSN(), ent.MutLSN)
	}
	for b, k := range h.blockOrder {
		n, ok := h.cold.BlockLiveItems(k.id, k.epoch)
		fmt.Fprintf(&sb, "spec block %d = block %d epoch %d live=%d ok=%v\n", b+1, k.id, k.epoch, n, ok)
	}
	return sb.String()
}

// TestQueueColdCopiesConform records a run on a real store in which a
// mutate moves cold X out of its 0x10 block, X spills to a new block, and
// claims pop both blocks.  everystate checks the trace against
// QueueColdCopies.tla, with LiveItems and freed blocks read from the store.
// a refill reads two items, so W is read after the refill that reads the
// stale copy of X.  a decrement for that stale copy frees the old block with W
// unread, and no spec behaviour matches that trace.
func TestQueueColdCopiesConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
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
	h.mutate("X", MutateItemByIDReq{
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
	if _, err := h.tbl.MaintainCold(h.ctx, h.clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}
	if cs := h.cold.Stats(); cs.LiveItems != 0 {
		t.Fatalf("expected cold LiveItems=0 after drain+MaintainCold, got %+v:\n%s", cs, h.describe())
	}

	tracePath := writeQueueTrace(t, t.Name(), h.obs)
	out, err := runQueueConform(t, everystateBin, "QueueColdCopies.tla", "QueueColdCopies_Conformance.cfg", tracePath, ccConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed (%v):\n%s\nstate:\n%s\ntrace (%s):\n%s",
			err, out, h.describe(), tracePath, string(traceBytes))
	}
	t.Logf("%d observations: %s", len(h.obs), strings.TrimSpace(out))
	for _, it := range h.items {
		if !it.done {
			t.Errorf("item %s was never claimed:\n%s", it.name, h.describe())
		}
	}
}
