package engine

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// finConformHiddenSteps is the largest number of unlogged FinSpec steps before
// one observation.  Enqueue and ConfirmLease are a staging step and an apply,
// and the trace names only the apply.  a commit can also run a pending
// deferred bulk drop.
const finConformHiddenSteps = 2

// finObs is one observation of a FinSpec conformance trace.
type finObs struct {
	Action string         `json:"action,omitempty"`
	Params map[string]any `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// finSlot is one FinSpec job slot and the real queue item it stands for.
type finSlot struct {
	name    string
	run     string
	home    string
	isF     bool
	id      []byte
	key     queue.ItemKey
	enqLSN  uint64
	seen    bool
	lastPtr string
	token   uint64
}

// finHarness drives a real Table and records FinSpec observations.  every
// observed value comes from the Table, except fObs and released, which are
// the F handler's own state, and the harness is that handler.
type finHarness struct {
	*qsHarness
	cfg      string
	runIDs   map[string][16]byte
	runTS    map[string]int64
	ptrs     map[string]queue.PointerKey
	slots    map[string]*finSlot
	names    []string
	fObs     map[string]string
	released map[string]bool
	sglRuns  map[string]bool
	optedIn  map[string]bool
	envSteps int
	trace    []finObs
	// trackerLags skips the tracker-against-table comparison in observe.  a test
	// sets it while the run tracker counts a job that is gone from the table,
	// which is the state a reconcile record repairs.
	trackerLags bool
}

const (
	finConformCfg          = "QueueSemantics_FinalizeConformance.cfg"
	finSingletonConformCfg = "QueueSemantics_FinalizeSingletonConformance.cfg"
)

func newFinHarness(t *testing.T, seed uint64, cfg string) *finHarness {
	t.Helper()
	qs := newQSHarness(t, seed, false)
	p1 := qs.ptr
	h := &finHarness{
		qsHarness: qs,
		cfg:       cfg,
		runIDs:    map[string][16]byte{},
		runTS:     map[string]int64{},
		ptrs: map[string]queue.PointerKey{
			"p1": p1,
			"p2": makePtr(2, 1, 2003),
			"ps": makePtr(3, 1, 3001),
			"pf": queue.FinalizePointer(p1.Scope),
		},
		slots:    map[string]*finSlot{},
		fObs:     map[string]string{"r1": "none", "r2": "none"},
		released: map[string]bool{},
		sglRuns:  map[string]bool{},
		optedIn:  map[string]bool{},
	}
	if cfg == finSingletonConformCfg {
		h.sglRuns["r2"] = true
	}
	for i, r := range []string{"r1", "r2"} {
		h.runTS[r] = qs.baseMS + int64(i+1)*1000
		h.runIDs[r] = makeGroupIDWithTS(h.runTS[r], uint64(i+1))
	}
	add := func(name, run, home string, isF bool) {
		s := &finSlot{
			name: name,
			run:  run,
			home: home,
			isF:  isF,
			id:   []byte("fin-conform-" + name),
		}
		if isF {
			s.key = queue.FinalizeItemKey(h.runIDs[run])
		}
		h.slots[name] = s
		h.names = append(h.names, name)
	}
	add("a1", "r1", "p1", false)
	add("a2", "r1", "p2", false)
	add("a3", "r1", "p2", false)
	add("s1", "r1", "ps", false)
	add("f1", "r1", "pf", true)
	add("b1", "r2", "p1", false)
	add("b2", "r2", "p2", false)
	add("f2", "r2", "pf", true)
	return h
}

func (h *finHarness) ptrName(p queue.PointerKey) string {
	for n, k := range h.ptrs {
		if k == p {
			return n
		}
	}
	h.t.Fatalf("pointer %+v is not a FinSpec pointer", p)
	return ""
}

func (h *finHarness) slotByKey(key queue.ItemKey) string {
	for _, n := range h.names {
		s := h.slots[n]
		if (s.seen || s.isF) && s.key == key {
			return n
		}
	}
	return ""
}

// enqReq builds the enqueue of slot name.  a non-zero sgl makes it a
// singleton Start.  every job of a run in sglRuns tracks the run, so the lock
// stays while the run has jobs.
func (h *finHarness) enqReq(name string, foe bool, sgl [16]byte) queue.EnqueueReq {
	s := h.slots[name]
	return queue.EnqueueReq{
		Pointer:          h.ptrs[s.home],
		ItemID:           s.id,
		GroupID:          h.runIDs[s.run],
		AtMS:             h.baseMS,
		Payload:          []byte(name),
		FinalizeOnEmpty:  foe,
		SingletonKeyHash: sgl,
		HasSingletonKey:  sgl != [16]byte{},
		TrackSingleton:   h.sglRuns[s.run],
	}
}

func (h *finHarness) markEnqueued(name string, resp queue.EnqueueResp) {
	s := h.slots[name]
	s.key = resp.ItemIDHash
	s.enqLSN = resp.LSN
	s.seen = true
	s.lastPtr = s.home
}

func (h *finHarness) enqueue(ctx context.Context, name string, foe bool, sgl [16]byte) {
	h.t.Helper()
	resp, err := h.tbl.Enqueue(ctx, h.enqReq(name, foe, sgl))
	if err != nil {
		h.t.Fatalf("Enqueue %s: %v", name, err)
	}
	h.markEnqueued(name, resp)
	h.observe("TrkApplyEnqueue", nil)
}

func (h *finHarness) claim(ctx context.Context, name string, prov bool) {
	h.t.Helper()
	s := h.slots[name]
	ptr := h.ptrs[s.lastPtr]
	if s.isF {
		ptr = h.ptrs["pf"]
	}
	resp, err := h.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		Provisional: prov,
		LeaseTTLMS:  qsLeaseTTLMS,
		ClientID:    "e1",
	})
	if err != nil || len(resp.Items) != 1 || resp.Items[0].ItemIDHash != s.key {
		h.t.Fatalf("ClaimBatch %s: items=%+v err=%v", name, resp.Items, err)
	}
	s.token = resp.Items[0].LeaseToken
	if s.isF {
		h.fObs[s.run] = "none"
		h.observe("TrkClaimF", map[string]any{"r": s.run})
		return
	}
	h.observe("TrkClaim", map[string]any{"j": name})
}

func (h *finHarness) confirm(ctx context.Context, name string) {
	h.t.Helper()
	s := h.slots[name]
	if err := h.tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: s.key,
		LeaseToken: s.token,
		LeaseTTLMS: qsLeaseTTLMS,
		ClientID:   "e1",
	}); err != nil {
		h.t.Fatalf("ConfirmLease %s: %v", name, err)
	}
	if s.name == "a1" || s.name == "b1" {
		if ins := h.tbl.InspectRun(h.ptrs["p1"].Scope.L4, h.runIDs[s.run]); ins.Tracked {
			h.optedIn[s.run] = true
		}
	}
	h.observe("TrkApplyConfirm", nil)
}

func (h *finHarness) ackReq(name string) queue.AckLeaseReq {
	s := h.slots[name]
	return queue.AckLeaseReq{
		ItemIDHash:       s.key,
		LeaseToken:       s.token,
		ClientID:         "e1",
		IdempotencyTTLMS: 60_000,
	}
}

func (h *finHarness) ack(ctx context.Context, name string) {
	h.t.Helper()
	s := h.slots[name]
	if err := h.tbl.AckLease(ctx, h.ackReq(name)); err != nil {
		h.t.Fatalf("AckLease %s: %v", name, err)
	}
	if s.isF {
		h.fObs[s.run] = "none"
		h.observe("TrkFinAck", map[string]any{"r": s.run})
		return
	}
	h.observe("TrkAck", map[string]any{"j": name})
}

func (h *finHarness) commitLease(ctx context.Context, name string, succ ...string) {
	h.t.Helper()
	req := queue.CommitLeaseReq{Ack: h.ackReq(name)}
	for _, n := range succ {
		req.Next = append(req.Next, h.enqReq(n, false, [16]byte{}))
	}
	resps, err := h.tbl.CommitLease(ctx, req)
	if err != nil || len(resps) != len(succ) {
		h.t.Fatalf("CommitLease %s %v: resps=%+v err=%v", name, succ, resps, err)
	}
	for i, n := range succ {
		h.markEnqueued(n, resps[i])
	}
	h.observe("TrkCommitLease", map[string]any{
		"i": name,
		"S": append([]string{}, succ...),
	})
}

// finObserve is F's handler.  it reads the run with InspectTrackedRun and
// calls Finalize, which releases the run's semaphores, only at NormalJobs 0.
func (h *finHarness) finObserve(r string) {
	h.t.Helper()
	ins, err := h.tbl.InspectTrackedRun(h.ptrs["p1"].Scope.L4, h.runIDs[r])
	if err != nil {
		h.t.Fatalf("InspectTrackedRun %s: %v", r, err)
	}
	if ins.NormalJobs == 0 {
		h.fObs[r] = "zero"
		h.released[r] = true
	} else {
		h.fObs[r] = "nonzero"
	}
	h.observe("TrkFinObserve", map[string]any{"r": r})
}

// finLifecycle claims F of r, runs its handler, and acks it.
func (h *finHarness) finLifecycle(ctx context.Context, r string) {
	h.t.Helper()
	f := "f1"
	if r == "r2" {
		f = "f2"
	}
	h.claim(ctx, f, false)
	h.finObserve(r)
	h.ack(ctx, f)
}

func (h *finHarness) spill(ctx context.Context, p string) {
	h.t.Helper()
	persisted := h.tbl.Stats().PersistedCommitLSN
	if err := h.tbl.spillPointerUpTo(h.ptrs[p], 0, persisted); err != nil {
		h.t.Fatalf("spill %s: %v", p, err)
	}
	if err := h.cold.FlushUpTo(ctx, 1, persisted); err != nil {
		h.t.Fatalf("FlushUpTo: %v", err)
	}
}

func (h *finHarness) refill(ctx context.Context, p string) {
	h.t.Helper()
	if err := h.tbl.refillPointerFromCold(ctx, h.ptrs[p], 4, 1); err != nil {
		h.t.Fatalf("refill %s: %v", p, err)
	}
}

// coldCopy finds the physical cold copy of key, live or dead, in the cold
// FIFO lanes of the FinSpec pointers.  a dead copy stays in the
// ColdQueueStore until a refill, the deferred drop, or a checkpoint removes
// it, and FinSpec counts it as "cold" until then.
func (h *finHarness) coldCopy(key queue.ItemKey) (queue.PointerKey, bool) {
	h.t.Helper()
	for _, n := range []string{"p1", "p2", "ps", "pf"} {
		ptr := h.ptrs[n]
		for _, lane := range []coldqueue.LaneID{coldqueue.LaneNormal, coldqueue.LanePriority} {
			items, err := h.cold.PeekFIFO(context.Background(), 1, ptr.PointerHash(), lane, 0, math.MaxInt64, 512, func(coldqueue.ColdItem) bool {
				return false
			})
			if err != nil {
				h.t.Fatalf("PeekFIFO %s: %v", n, err)
			}
			for _, it := range items {
				if it.ItemIDHash == key {
					return ptr, true
				}
			}
		}
	}
	return queue.PointerKey{}, false
}

type finLoc struct {
	loc  string
	ptr  string
	prov bool
	live bool
}

func (h *finHarness) locate(name string) finLoc {
	h.t.Helper()
	s := h.slots[name]
	nowSec := msToSec(h.clk.NowMS())
	if s.isF {
		if _, ok := h.tbl.inProg.Get(s.key); ok {
			s.seen = true
			return finLoc{
				loc:  "inprog",
				ptr:  "pf",
				live: true,
			}
		}
		pf := h.ptrs["pf"]
		st := h.tbl.stripeOf(pf)
		st.mu.Lock()
		hot := false
		if ps := st.ptrs[pf]; ps != nil && ps.hw.HasID(s.key) {
			hot = true
		}
		st.mu.Unlock()
		if !hot {
			if it, err := h.tbl.GetItem(context.Background(), s.key); err == nil && it.Location != queue.ItemLocCold {
				hot = true
			}
		}
		if hot {
			s.seen = true
			return finLoc{
				loc:  "hot",
				ptr:  "pf",
				live: true,
			}
		}
		if _, ok := h.coldCopy(s.key); ok {
			return finLoc{
				loc: "cold",
				ptr: "pf",
			}
		}
		if s.seen {
			return finLoc{
				loc: "done",
				ptr: "pf",
			}
		}
		return finLoc{
			loc: "none",
			ptr: "none",
		}
	}
	if !s.seen {
		return finLoc{
			loc: "none",
			ptr: "none",
		}
	}
	if it, err := h.tbl.GetItem(context.Background(), s.key); err == nil {
		s.lastPtr = h.ptrName(it.Pointer)
		switch it.Location {
		case queue.ItemLocInProg:
			return finLoc{
				loc:  "inprog",
				ptr:  s.lastPtr,
				prov: it.Provisional,
				live: true,
			}
		case queue.ItemLocCold:
			return finLoc{
				loc:  "cold",
				ptr:  s.lastPtr,
				live: true,
			}
		default:
			return finLoc{
				loc:  "hot",
				ptr:  s.lastPtr,
				live: true,
			}
		}
	}
	if p, ok := h.coldCopy(s.key); ok {
		s.lastPtr = h.ptrName(p)
		return finLoc{
			loc: "cold",
			ptr: s.lastPtr,
		}
	}
	if h.tbl.seenRing.Contains(s.key, nowSec) {
		return finLoc{
			loc: "done",
			ptr: s.lastPtr,
		}
	}
	return finLoc{
		loc: "canceled",
		ptr: s.lastPtr,
	}
}

func sortedKeys(m map[string]bool) []string {
	out := []string{}
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// envActions are the FinSpec actions that count against MaxEnvSteps.
var envActions = map[string]bool{
	"TrkMutateDelete":      true,
	"TrkCancelItem":        true,
	"TrkCancelGroup":       true,
	"TrkCancelPointer":     true,
	"TrkBulkCancel":        true,
	"TrkPause":             true,
	"TrkUnpause":           true,
	"TrkCheckpointRestart": true,
	"TrkReleaseSingleton":  true,
}

// observe records the FinSpec state after one Go call.  it also checks the
// tracker against the table.  a tracked run counts exactly its live jobs
// under its L4, and no run is tracked under the system job's L4.
func (h *finHarness) observe(action string, params map[string]any) {
	t := h.t
	t.Helper()
	if envActions[action] {
		h.envSteps++
	}
	if err := h.tbl.VerifyRunTrackerInvariants(); err != nil {
		t.Fatalf("VerifyRunTrackerInvariants after %s: %v", action, err)
	}
	runL4 := h.ptrs["p1"].Scope.L4
	nowSec := msToSec(h.clk.NowMS())

	locs := map[string]finLoc{}
	jobs := map[string]any{}
	for _, n := range h.names {
		l := h.locate(n)
		locs[n] = l
		jobs[n] = map[string]any{
			"loc":  l.loc,
			"ptr":  l.ptr,
			"prov": l.prov,
		}
	}

	runs := map[string]any{}
	snap := h.tbl.RunTrackerSnapshot()
	for _, e := range snap {
		if e.Scope.L4 != runL4 {
			t.Fatalf("after %s: run %x is tracked under L4 %x, which only has system jobs", action, e.GroupID, e.Scope.L4)
		}
	}
	for _, r := range []string{"r1", "r2"} {
		rec := map[string]any{
			"tracked": false,
			"foe":     false,
			"fin":     false,
			"saw":     false,
			"lock":    false,
			"items":   []string{},
		}
		for _, e := range snap {
			if e.GroupID != h.runIDs[r] {
				continue
			}
			items := []string{}
			for _, it := range e.Items {
				n := h.slotByKey(it.ItemIDHash)
				if n == "" {
					t.Fatalf("after %s: run %s counts an unknown item %x", action, r, it.ItemIDHash)
				}
				items = append(items, n)
			}
			sort.Strings(items)
			live := []string{}
			for _, n := range h.names {
				s := h.slots[n]
				l := locs[n]
				if s.isF || s.run != r || (l.ptr != "p1" && l.ptr != "p2") {
					continue
				}
				if l.live {
					live = append(live, n)
				}
			}
			if !h.trackerLags && !slices.Equal(items, live) {
				t.Fatalf("after %s: tracker counts %v for %s, the table has live jobs %v", action, items, r, live)
			}
			rec = map[string]any{
				"tracked": true,
				"foe":     e.FinalizeOnEmpty,
				"fin":     e.Finalizing,
				"saw":     e.SawEnqueueWhileFinalizing,
				"lock":    e.HasSingleton,
				"items":   items,
			}
		}
		runs[r] = rec
	}

	tombItem := map[string]bool{}
	for _, n := range h.names {
		s := h.slots[n]
		if s.isF || !s.seen {
			continue
		}
		if _, ok := h.tbl.tombstones.IsItemCanceled(s.key); ok {
			tombItem[n] = true
		}
	}
	tombGroup := map[string]bool{}
	for _, r := range []string{"r1", "r2"} {
		if _, ok := h.tbl.tombstones.IsGroupCanceled(h.runIDs[r]); ok {
			tombGroup[r] = true
		}
	}
	tombPtr := map[string]bool{}
	for _, p := range []string{"p1", "p2", "ps"} {
		if _, ok := h.tbl.tombstones.IsPointerCanceled(h.ptrs[p].PointerHash()); ok {
			tombPtr[p] = true
		}
	}

	h.tbl.cmu.Lock()
	pending := append([]pendingColdOp(nil), h.tbl.pendingColdOps...)
	h.tbl.cmu.Unlock()
	rules := []any{}
	for _, ru := range h.tbl.tombstones.Snapshot().Rules {
		lo, hi := 2, 1
		for i, r := range []string{"r1", "r2"} {
			if h.runTS[r] >= ru.StartMS && h.runTS[r] <= ru.EndMS {
				lo = min(lo, i+1)
				hi = max(hi, i+1)
			}
		}
		isPending := false
		for _, op := range pending {
			if op.kind == coldOpDropGroupTS && op.groupScope == ru.GroupScope && op.startMS == ru.StartMS && op.endMS == ru.EndMS {
				isPending = true
			}
		}
		cov := []string{}
		for _, n := range h.names {
			s := h.slots[n]
			if !s.isF && s.seen && s.enqLSN <= ru.CancelLSN {
				cov = append(cov, n)
			}
		}
		rules = append(rules, map[string]any{
			"lo":      lo,
			"hi":      hi,
			"pending": isPending,
			"cov":     cov,
		})
	}

	fSeen := map[string]bool{}
	for _, r := range []string{"r1", "r2"} {
		if h.tbl.seenRing.Contains(queue.FinalizeItemKey(h.runIDs[r]), nowSec) {
			fSeen[r] = true
		}
	}

	h.trace = append(h.trace, finObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"job":       jobs,
			"run":       runs,
			"reserved":  int(h.tbl.runs.UnfinalizedCount()),
			"tombItem":  sortedKeys(tombItem),
			"tombGroup": sortedKeys(tombGroup),
			"tombPtr":   sortedKeys(tombPtr),
			"rules":     rules,
			"tPaused":   h.tbl.scopeCtrl.IsPointerPaused(h.ptrs["p1"]),
			"staged": map[string]any{
				"kind":  "none",
				"job":   "none",
				"bytes": 0,
			},
			"fObs": map[string]any{
				"r1": h.fObs["r1"],
				"r2": h.fObs["r2"],
			},
			"released":      sortedKeys(h.released),
			"optedIn":       sortedKeys(h.optedIn),
			"envSteps":      h.envSteps,
			"fSeen":         sortedKeys(fSeen),
			"applyDiverged": false,
		},
	})
}

func (h *finHarness) requireConform(everystateBin string) {
	t := h.t
	t.Helper()
	tracePath := writeQueueTrace(t, t.Name(), h.trace)
	out, err := runQueueConform(t, everystateBin, "QueueSemantics.tla", h.cfg, tracePath, finConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			t.Name(), err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", t.Name(), len(h.trace), strings.TrimSpace(out))
}

// bulkCancel cancels the GroupID range of run r.  the LocalLog persists the
// record at once, so the deferred cold drop can run before BulkCancel
// returns.  then the observation names TrkBulkColdDrop and TrkBulkCancel is
// the hidden step before it.
func (h *finHarness) bulkCancel(ctx context.Context, r string) {
	h.t.Helper()
	if err := h.tbl.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: h.ptrs["p1"].Scope.L4,
		StartMS:    h.runTS[r],
		EndMS:      h.runTS[r],
	}); err != nil {
		h.t.Fatalf("BulkCancel %s: %v", r, err)
	}
	h.tbl.cmu.Lock()
	pending := false
	for _, op := range h.tbl.pendingColdOps {
		if op.kind == coldOpDropGroupTS {
			pending = true
		}
	}
	h.tbl.cmu.Unlock()
	if pending {
		h.observe("TrkBulkCancel", map[string]any{
			"lo": 1,
			"hi": 1,
		})
		return
	}
	h.envSteps++
	h.observe("TrkBulkColdDrop", nil)
}

// startFOE enqueues a1, the FinalizeOnEmpty Start of r1, and claims and
// confirms it.  r1 is tracked with one job and F's reservation.
func (h *finHarness) startFOE(ctx context.Context) {
	h.t.Helper()
	h.enqueue(ctx, "a1", true, [16]byte{})
	h.claim(ctx, "a1", true)
	h.confirm(ctx, "a1")
}

// TestQueueFinalizeConformance checks real run tracker traces against FinSpec in
// QueueSemantics.tla.  each step names the FinSpec action that the Go call
// is, so a Go change to the tracker that the spec does not allow fails here.
func TestQueueFinalizeConformance(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()
	var (
		reenqueueTrace []finObs
		cancelsTrace   []finObs
		restartTrace   []finObs
	)

	t.Run("lifecycle_commitlease_with_system_successor", func(t *testing.T) {
		h := newFinHarness(t, 9101, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a2", "s1")
		h.claim(ctx, "s1", false)
		h.ack(ctx, "s1")
		h.claim(ctx, "a2", false)
		h.ack(ctx, "a2")
		h.finLifecycle(ctx, "r1")
		if ins := h.tbl.InspectRun(h.ptrs["p1"].Scope.L4, h.runIDs["r1"]); ins.Tracked {
			t.Fatalf("r1 must be untracked after F's ack, got %+v", ins)
		}
		h.requireConform(everystateBin)
	})

	t.Run("commitlease_successor_while_finalizing_then_f_reenqueue", func(t *testing.T) {
		h := newFinHarness(t, 9102, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.ack(ctx, "a1")
		h.enqueue(ctx, "a2", false, [16]byte{})
		h.claim(ctx, "a2", false)
		h.commitLease(ctx, "a2", "a3")
		h.claim(ctx, "a3", false)
		h.ack(ctx, "a3")
		h.finLifecycle(ctx, "r1")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
		reenqueueTrace = h.trace
	})

	t.Run("cancels_that_target_live_f_keep_it", func(t *testing.T) {
		h := newFinHarness(t, 9103, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.ack(ctx, "a1")

		if err := h.tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptrs["pf"],
			ItemIDHash: h.slots["f1"].key,
			GroupID:    h.runIDs["r1"],
		}); err != nil {
			t.Fatalf("CancelItem F: %v", err)
		}
		h.observe("", nil)
		if err := h.tbl.CancelPointer(ctx, h.ptrs["pf"]); err != nil {
			t.Fatalf("CancelPointer pf: %v", err)
		}
		h.observe("", nil)
		if err := h.tbl.CancelGroup(ctx, queue.CancelGroupReq{
			GroupID:    h.runIDs["r1"],
			GroupScope: h.ptrs["p1"].Scope.L4,
		}); err != nil {
			t.Fatalf("CancelGroup r1: %v", err)
		}
		h.observe("TrkCancelGroup", map[string]any{"r": "r1"})
		h.bulkCancel(ctx, "r1")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
		cancelsTrace = h.trace
	})

	t.Run("bulk_cancel_cold_copy_then_deferred_drop", func(t *testing.T) {
		h := newFinHarness(t, 9104, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a2")
		h.spill(ctx, "p2")
		h.observe("TrkSpill", map[string]any{"j": "a2"})
		h.bulkCancel(ctx, "r1")
		h.tbl.tryDrainPendingColdOps()
		h.observe("", nil)
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("job_enqueued_after_bulk_rule_survives_deferred_drop", func(t *testing.T) {
		h := newFinHarness(t, 9113, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a3")
		h.spill(ctx, "p2")
		h.observe("TrkSpill", map[string]any{"j": "a3"})

		// each Go call below runs with coldGateMu locked by the harness.  a
		// commit then cannot run the pending drop of the rule, so a2 is a cold
		// copy enqueued after the rule when the drop runs.
		gated := func(fn func()) {
			h.tbl.coldGateMu.Lock()
			defer h.tbl.coldGateMu.Unlock()
			fn()
		}
		gated(func() {
			if err := h.tbl.BulkCancel(ctx, queue.BulkCancelReq{
				GroupScope: h.ptrs["p1"].Scope.L4,
				StartMS:    h.runTS["r1"],
				EndMS:      h.runTS["r1"],
			}); err != nil {
				t.Fatalf("BulkCancel r1: %v", err)
			}
		})
		h.observe("TrkBulkCancel", map[string]any{
			"lo": 1,
			"hi": 1,
		})
		gated(func() {
			resp, err := h.tbl.Enqueue(ctx, h.enqReq("a2", false, [16]byte{}))
			if err != nil {
				t.Fatalf("Enqueue a2 after the rule: %v", err)
			}
			h.markEnqueued("a2", resp)
		})
		h.observe("TrkApplyEnqueue", nil)
		gated(func() {
			persisted := h.tbl.Stats().PersistedCommitLSN
			if err := h.tbl.spillPointerUpToLocked(h.ptrs["p2"], 0, persisted); err != nil {
				t.Fatalf("spill p2: %v", err)
			}
			if err := h.cold.FlushUpTo(ctx, 1, persisted); err != nil {
				t.Fatalf("FlushUpTo: %v", err)
			}
		})
		h.observe("TrkSpill", map[string]any{"j": "a2"})
		h.tbl.tryDrainPendingColdOps()
		h.observe("TrkBulkColdDrop", nil)
		if l := h.locate("a2"); l.loc != "cold" || !l.live {
			t.Fatalf("a2 was enqueued after the rule and must stay a live cold copy, got %+v", l)
		}
		if ins := h.tbl.InspectRun(h.ptrs["p1"].Scope.L4, h.runIDs["r1"]); ins.NormalJobs != 1 {
			t.Fatalf("r1 must count a2 after the deferred drop, got %+v", ins)
		}

		h.refill(ctx, "p2")
		h.observe("TrkRefill", map[string]any{"j": "a2"})
		h.claim(ctx, "a2", false)
		h.ack(ctx, "a2")
		h.finLifecycle(ctx, "r1")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("customer_job_with_f_item_id_is_rejected", func(t *testing.T) {
		h := newFinHarness(t, 9114, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		req := h.enqReq("a2", false, [16]byte{})
		req.ItemID = queue.FinalizeItemID(h.runIDs["r1"])
		req.Pointer = h.ptrs["p1"]
		_, _ = h.tbl.Enqueue(ctx, req)
		h.observe("", nil)
		h.ack(ctx, "a1")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("finalize_pointer_never_spills", func(t *testing.T) {
		h := newFinHarness(t, 9115, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.ack(ctx, "a1")
		h.spill(ctx, "pf")
		h.observe("", nil)
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("cancel_item_cold_copy_then_refill_drops_it", func(t *testing.T) {
		h := newFinHarness(t, 9105, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a2")
		h.spill(ctx, "p2")
		h.observe("TrkSpill", map[string]any{"j": "a2"})
		if err := h.tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    h.ptrs["p2"],
			ItemIDHash: h.slots["a2"].key,
			GroupID:    h.runIDs["r1"],
		}); err != nil {
			t.Fatalf("CancelItem a2: %v", err)
		}
		h.observe("TrkCancelItem", map[string]any{"j": "a2"})
		h.refill(ctx, "p2")
		h.observe("TrkRefillDropDead", map[string]any{"j": "a2"})
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("scavenge_requeue_and_drop", func(t *testing.T) {
		h := newFinHarness(t, 9106, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		expire := func() queue.ScavengeResp {
			t.Helper()
			h.clk.Advance(time.Duration(qsLeaseTTLMS+1) * time.Millisecond)
			resp, err := h.tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 8})
			if err != nil {
				t.Fatalf("Scavenge: %v", err)
			}
			return resp
		}
		for i := 1; ; i++ {
			resp := expire()
			if resp.ScavengeDropped > 0 {
				h.observe("TrkScavengeDrop", map[string]any{"j": "a1"})
				break
			}
			if i > ScavengeDropLimit {
				t.Fatalf("a1 was not dropped after %d scavenges", i)
			}
			h.observe("TrkScavengeRequeue", map[string]any{"j": "a1"})
			h.claim(ctx, "a1", false)
		}
		h.claim(ctx, "f1", false)
		expire()
		h.fObs["r1"] = "none"
		h.observe("TrkScavengeRequeue", map[string]any{"j": "f1"})
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("spill_refill_and_restart_keep_saw_enqueue", func(t *testing.T) {
		h := newFinHarness(t, 9107, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.ack(ctx, "a1")
		h.enqueue(ctx, "a2", false, [16]byte{})
		h.spill(ctx, "p2")
		h.observe("TrkSpill", map[string]any{"j": "a2"})
		h.refill(ctx, "p2")
		h.observe("TrkRefill", map[string]any{"j": "a2"})
		ckpt := h.checkpoint(ctx)
		h.restart(ctx, ckpt)
		h.observe("TrkCheckpointRestart", nil)
		h.refill(ctx, "p2")
		h.observe("TrkRefill", map[string]any{"j": "a2"})
		h.claim(ctx, "a2", false)
		h.ack(ctx, "a2")
		h.finLifecycle(ctx, "r1")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
		restartTrace = h.trace
	})

	t.Run("requeue_moves_pointer_and_drops_on_canceled_pointer", func(t *testing.T) {
		h := newFinHarness(t, 9108, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a2")
		h.claim(ctx, "a2", false)
		requeue := func(name, to string) {
			t.Helper()
			s := h.slots[name]
			np := h.ptrs[to]
			if err := h.tbl.Requeue(ctx, queue.RequeueReq{
				ItemIDHash: s.key,
				LeaseToken: s.token,
				NewAtMS:    h.baseMS,
				NewPointer: &np,
				ClientID:   "e1",
			}); err != nil {
				t.Fatalf("Requeue %s to %s: %v", name, to, err)
			}
			h.observe("TrkRequeue", map[string]any{
				"j": name,
				"p": to,
			})
		}
		requeue("a2", "p1")
		if err := h.tbl.CancelPointer(ctx, h.ptrs["p2"]); err != nil {
			t.Fatalf("CancelPointer p2: %v", err)
		}
		h.observe("TrkCancelPointer", map[string]any{"p": "p2"})
		h.claim(ctx, "a2", false)
		requeue("a2", "p2")
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("mutate_delete_of_queued_job", func(t *testing.T) {
		h := newFinHarness(t, 9109, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.commitLease(ctx, "a1", "a2")
		p2 := h.ptrs["p2"]
		if err := h.tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash:       h.slots["a2"].key,
			Pointer:          &p2,
			GroupScope:       p2.Scope.L4,
			Delete:           true,
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("MutateItemByID delete a2: %v", err)
		}
		h.observe("TrkMutateDelete", map[string]any{"j": "a2"})
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("pause_does_not_stop_f", func(t *testing.T) {
		h := newFinHarness(t, 9110, finConformCfg)
		defer h.close()
		h.observe("", nil)
		h.startFOE(ctx)
		h.ack(ctx, "a1")
		if err := h.tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: h.ptrs["p1"].Scope.L4,
		}); err != nil {
			t.Fatalf("PauseScope: %v", err)
		}
		h.observe("TrkPause", nil)
		h.finLifecycle(ctx, "r1")
		h.requireConform(everystateBin)
	})

	t.Run("singleton_lock_lifecycle", func(t *testing.T) {
		h := newFinHarness(t, 9111, finSingletonConformCfg)
		defer h.close()
		key := queue.HashSingletonKey("fin-conform-k")
		h.observe("", nil)
		h.enqueue(ctx, "b1", false, key)
		if _, err := h.tbl.Enqueue(ctx, h.enqReq("a1", false, key)); err == nil {
			t.Fatalf("a Start of another run must not take a lock that r2 owns")
		}
		h.claim(ctx, "b1", false)
		h.commitLease(ctx, "b1", "b2")
		h.claim(ctx, "b2", false)
		h.ack(ctx, "b2")
		if _, held, gErr := h.tbl.GetSingletonRunID(h.ptrs["p1"].Scope.L4, key); gErr != nil || held {
			t.Fatalf("the lock must go away when r2 has no jobs (held=%v err=%v)", held, gErr)
		}
		_, err := h.tbl.Enqueue(ctx, h.enqReq("b1", false, key))
		if err == nil || !errors.Is(err, queue.ErrIdempotentDuplicate) {
			t.Fatalf("a retry of the acked Start must hit the seen ring, got %v", err)
		}
		h.observe("", nil)
		h.requireConform(everystateBin)
	})

	t.Run("singleton_release_untracks_run", func(t *testing.T) {
		h := newFinHarness(t, 9112, finSingletonConformCfg)
		defer h.close()
		key := queue.HashSingletonKey("fin-conform-k")
		h.observe("", nil)
		h.enqueue(ctx, "b1", false, key)
		owner, released, err := h.tbl.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{
			ScopeL4:         h.ptrs["p1"].Scope.L4,
			KeyHash:         key,
			ExpectedGroupID: h.runIDs["r2"],
		})
		if err != nil || !released {
			t.Fatalf("ReleaseSingleton: owner=%x released=%v err=%v", owner, released, err)
		}
		h.observe("TrkReleaseSingleton", map[string]any{"r": "r2"})
		h.requireConform(everystateBin)
	})

	// each negative control changes one observation of a passing trace to a
	// wrong tracker result.  FinSpec must reject every one.
	t.Run("negative_controls", func(t *testing.T) {
		mutate := func(t *testing.T, src []finObs, action string, edit func(st map[string]any)) []finObs {
			t.Helper()
			if src == nil {
				t.Skip("the source trace did not pass")
			}
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var out []finObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			for i := range out {
				if out[i].Action == action {
					edit(out[i].State)
					return out[:i+1]
				}
			}
			t.Fatalf("trace has no %s", action)
			return nil
		}
		rejected := func(t *testing.T, trace []finObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, t.Name(), trace)
			out, err := runQueueConform(t, everystateBin, "QueueSemantics.tla", finConformCfg, tracePath, finConformHiddenSteps)
			var exitErr *exec.ExitError
			if err == nil || !errors.As(err, &exitErr) || (exitErr.ExitCode() != 12 && exitErr.ExitCode() != 20) {
				t.Fatalf("FinSpec must reject the changed trace, got err=%v:\n%s", err, out)
			}
		}
		runOf := func(st map[string]any, r string) map[string]any {
			return st["run"].(map[string]any)[r].(map[string]any)
		}
		jobOf := func(st map[string]any, j string) map[string]any {
			return st["job"].(map[string]any)[j].(map[string]any)
		}

		t.Run("ack_of_f_untracks_run_that_saw_a_job", func(t *testing.T) {
			rejected(t, mutate(t, reenqueueTrace, "TrkFinAck", func(st map[string]any) {
				st["run"].(map[string]any)["r1"] = map[string]any{
					"tracked": false,
					"foe":     false,
					"fin":     false,
					"saw":     false,
					"lock":    false,
					"items":   []string{},
				}
				jobOf(st, "f1")["loc"] = "done"
			}))
		})

		t.Run("restart_drops_saw_enqueue", func(t *testing.T) {
			rejected(t, mutate(t, restartTrace, "TrkCheckpointRestart", func(st map[string]any) {
				runOf(st, "r1")["saw"] = false
			}))
		})

		t.Run("cancel_group_removes_f", func(t *testing.T) {
			rejected(t, mutate(t, cancelsTrace, "TrkCancelGroup", func(st map[string]any) {
				jobOf(st, "f1")["loc"] = "canceled"
			}))
		})
	})
}
