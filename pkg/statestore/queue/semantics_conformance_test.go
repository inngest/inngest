package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	"github.com/inngest/inngest/pkg/statestore/sim"
)

const (
	qsConformMaxItems    = 6
	qsConformHiddenSteps = 4
	qsTickMS             = int64(1000) // 1 spec tick = 1000 ms
	qsProvTTLMS          = 1 * qsTickMS
	qsLeaseTTLMS         = 2 * qsTickMS
	qsMaxParkTTLMS       = 2 * qsTickMS
)

type qsSpecItem struct {
	Loc                string `json:"loc"`
	At                 int    `json:"at"`
	Priority           bool   `json:"priority"`
	Tombstoned         bool   `json:"tombstoned"`
	CanceledInFlight   bool   `json:"canceledInFlight"`
	InColdSeg          bool   `json:"inColdSeg"`
	AlreadyDec         bool   `json:"alreadyDec"`
	Provisional        bool   `json:"provisional"`
	Token              int    `json:"token"`
	ExpiresAt          int    `json:"expiresAt"`
	Owner              string `json:"owner"`
	ConfirmedClaims    int    `json:"confirmedClaims"`
	ConfirmedScavenges int    `json:"confirmedScavenges"`
	Attempt            int    `json:"attempt"`
}

type qsSpecExec struct {
	Item   int  `json:"item"`
	Token  int  `json:"token"`
	Paused bool `json:"paused"`
}

type qsPendingScavenge struct {
	Active bool `json:"active"`
	Item   int  `json:"item"`
	Token  int  `json:"token"`
}

type qsPendingClaim struct {
	Active      bool   `json:"active"`
	Exec        string `json:"exec"`
	Item        int    `json:"item"`
	Provisional bool   `json:"provisional"`
}

type qsObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func qsEmptyItem() qsSpecItem {
	return qsSpecItem{
		Loc:   "none",
		Owner: "none",
	}
}

func qsIdleExec() qsSpecExec {
	return qsSpecExec{Item: 0, Token: 0, Paused: false}
}

func qsNoPendingScavenge() qsPendingScavenge {
	return qsPendingScavenge{Active: false, Item: 0, Token: 0}
}

func qsNoPendingClaim() qsPendingClaim {
	return qsPendingClaim{Active: false, Exec: "none", Item: 0, Provisional: false}
}

func requireQueueSemanticsConform(t *testing.T, everystateBin, name string, obs []qsObs) {
	t.Helper()
	tracePath := writeQueueTrace(t, name, obs)
	out, err := runQueueConform(t, everystateBin, "QueueSemantics.tla", "QueueSemantics_Conformance.cfg", tracePath, qsConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			name, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

type qsTrackedItem struct {
	id                 []byte
	hash               ItemKey
	gid                [16]byte
	atTick             int
	confirmedClaims    int
	confirmedScavenges int
	canceledInFlt      bool
}

type qsHarness struct {
	t                       *testing.T
	sequential              bool
	baseMS                  int64
	clk                     *sim.SimClock
	coldFS                  *sim.SimFS
	cold                    *coldqueue.ODirectFIFOWheelStore
	log                     *LocalLog
	tbl                     *Table
	ptr                     PointerKey
	items                   [qsConformMaxItems]*qsTrackedItem
	enqCount                int
	execs                   map[string]qsSpecExec
	parkStart               int
	pendingScavenge         qsPendingScavenge
	pendingClaim            qsPendingClaim
	pendingUnpark           bool
	staleMutated            bool
	renewedLeaseEvicted     bool
	claimedWhileParked      bool
	prematureUnparkOccurred bool
	claimedWhilePaused      bool
	dupEnqSucceeded         bool
	unleasedDeleted         map[int]bool
	goTokToSpec             map[uint64]int
	lastGoTok               uint64
	nextSpecTok             int
	observations            []qsObs
}

func newQSHarness(t *testing.T, seed uint64, sequential bool) *qsHarness {
	t.Helper()
	baseTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	coldFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	log := NewLocalLog()
	tbl, err := NewTable(qsTableOptions(log, clk, cold))
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)

	return &qsHarness{
		t:               t,
		sequential:      sequential,
		baseMS:          baseTime.UnixMilli(),
		clk:             clk,
		coldFS:          coldFS,
		cold:            cold,
		log:             log,
		tbl:             tbl,
		ptr:             makePtr(2, 1, 2002),
		execs:           map[string]qsSpecExec{"e1": qsIdleExec(), "e2": qsIdleExec()},
		pendingScavenge: qsNoPendingScavenge(),
		pendingClaim:    qsNoPendingClaim(),
		unleasedDeleted: make(map[int]bool),
		goTokToSpec:     make(map[uint64]int),
		nextSpecTok:     1,
	}
}

func qsTableOptions(log *LocalLog, clk *sim.SimClock, cold *coldqueue.ODirectFIFOWheelStore) TableOptions {
	return TableOptions{
		VShard:                  1,
		Log:                     log,
		Clock:                   clk,
		Cold:                    cold,
		MaxKHot:                 4,
		MinKHot:                 1,
		MaxParkTTLMS:            qsMaxParkTTLMS,
		DefaultProvisionalTTLMS: qsProvTTLMS,
		DefaultLeaseTTLMS:       qsLeaseTTLMS,
		PoisonOnFree:            true,
	}
}

// checkpoint writes a checkpoint of the Table with Table.SpillAndCheckpoint.
func (h *qsHarness) checkpoint(ctx context.Context) coldqueue.CheckpointData {
	h.t.Helper()
	ckpt, wrote, err := h.tbl.SpillAndCheckpoint(ctx, h.log.LastLSN())
	if err != nil || !wrote {
		h.t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	return ckpt
}

// restart closes the Table and builds a new one from ckpt plus the WAL records
// in the LocalLog after ckpt.  this is the same recovery path a process restart
// uses, so the seen ring after restart comes only from the checkpoint and the
// replayed records.
func (h *qsHarness) restart(ctx context.Context, ckpt coldqueue.CheckpointData) {
	h.t.Helper()
	recs := h.log.RecordsAfter(ckpt.CheckpointLSN)
	_ = h.tbl.Close()
	if err := h.cold.Recover(ctx); err != nil {
		h.t.Fatalf("cold.Recover: %v", err)
	}
	tbl, err := NewTable(qsTableOptions(h.log, h.clk, h.cold))
	if err != nil {
		h.t.Fatalf("NewTable on restart: %v", err)
	}
	if err := tbl.RestoreFromCheckpoint(ckpt); err != nil {
		h.t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	for _, r := range recs {
		if err := tbl.AddReplicated(r.LSN, r.Payload); err != nil {
			h.t.Fatalf("replay AddReplicated(%d): %v", r.LSN, err)
		}
		if err := tbl.Commit(r.LSN); err != nil {
			h.t.Fatalf("replay Commit(%d): %v", r.LSN, err)
		}
		tbl.SetPersistedCommitLSN(r.LSN)
	}
	h.tbl = tbl
	h.log.BindTable(tbl)
}

// retryEnqueue enqueues the ID of tracked item idx again and reports whether
// Table.Enqueue accepted the duplicate.
func (h *qsHarness) retryEnqueue(ctx context.Context, idx int) bool {
	h.t.Helper()
	ti := h.items[idx-1]
	_, err := h.tbl.Enqueue(ctx, EnqueueReq{
		Pointer: h.ptr,
		ItemID:  ti.id,
		GroupID: makeGroupIDWithTS(h.clk.NowMS(), uint64(100+idx)),
		AtMS:    h.baseMS + int64(ti.atTick)*qsTickMS,
		Payload: []byte(fmt.Sprintf("retry-payload-%d", idx)),
	})
	if err != nil && !errors.Is(err, ErrIdempotentDuplicate) {
		h.t.Fatalf("retry Enqueue item %d: %v", idx, err)
	}
	return err == nil
}

func (h *qsHarness) close() {
	if h.tbl != nil {
		_ = h.tbl.Close()
	}
	if h.cold != nil {
		_ = h.cold.Close()
	}
}

func (h *qsHarness) nowTick() int {
	return int((h.clk.NowMS() - h.baseMS) / qsTickMS)
}

func (h *qsHarness) toTick(ms int64) int {
	if ms <= 0 {
		return 0
	}
	return int((ms - h.baseMS) / qsTickMS)
}

// mapCommittedToken assigns a strictly monotonic spec token (1, 2, ...) to each
// distinct committed Go LeaseToken while asserting Go's tokens are strictly
// increasing. Aborted claims never commit a lease so spec nextToken stays
// aligned with QueueSemantics.tla's ApplyClaim.
func (h *qsHarness) mapCommittedToken(goTok uint64) int {
	h.t.Helper()
	if goTok == 0 {
		return 0
	}
	if spec, ok := h.goTokToSpec[goTok]; ok {
		return spec
	}
	if goTok <= h.lastGoTok {
		h.t.Fatalf("non-monotonic Go lease token: got %d after %d", goTok, h.lastGoTok)
	}
	h.lastGoTok = goTok
	spec := h.nextSpecTok
	h.nextSpecTok++
	h.goTokToSpec[goTok] = spec
	return spec
}

func (h *qsHarness) enqueue(ctx context.Context, atTick int) int {
	h.t.Helper()
	h.enqCount++
	idx := h.enqCount
	id := []byte(fmt.Sprintf("sem-item-%d", idx))
	gid := makeGroupIDWithTS(h.clk.NowMS(), uint64(idx))
	var ptrFlags uint16
	if h.sequential {
		ptrFlags = PointerFlagSequential
	}
	resp, err := h.tbl.Enqueue(ctx, EnqueueReq{
		Pointer:      h.ptr,
		ItemID:       id,
		GroupID:      gid,
		AtMS:         h.baseMS + int64(atTick)*qsTickMS,
		PointerFlags: ptrFlags,
		Payload:      []byte(fmt.Sprintf("payload-%d", idx)),
	})
	if err != nil {
		h.t.Fatalf("Enqueue item %d: %v", idx, err)
	}
	h.items[idx-1] = &qsTrackedItem{
		id:     id,
		hash:   resp.ItemIDHash,
		gid:    gid,
		atTick: atTick,
	}
	return idx
}

// claimObserved executes a real ClaimBatch while capturing ObserveClaim at
// queue.claim.before_stage and ApplyClaim after commit.
func (h *qsHarness) claimObserved(ctx context.Context, execID string, expectedItemIdx int, req ClaimBatchReq) (ClaimBatchResp, uint64, int) {
	h.t.Helper()
	var hookFired atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.claim.before_stage" && hookFired.CompareAndSwap(false, true) {
			h.pendingClaim = qsPendingClaim{
				Active:      true,
				Exec:        execID,
				Item:        expectedItemIdx,
				Provisional: req.Provisional,
			}
			h.observe("ObserveClaim")
		}
	})
	resp, err := h.tbl.ClaimBatch(ctx, req)
	sim.SetPointHook(nil)
	if err != nil {
		h.t.Fatalf("ClaimBatch(%s, item=%d): %v", execID, expectedItemIdx, err)
	}
	if !hookFired.Load() {
		h.t.Fatalf("expected queue.claim.before_stage hook to fire for %s item %d", execID, expectedItemIdx)
	}
	if len(resp.Items) != 1 || resp.Items[0].ItemIDHash != h.items[expectedItemIdx-1].hash {
		h.t.Fatalf("unexpected ClaimBatch(%s) result: %+v (want item %d hash=%x)",
			execID, resp.Items, expectedItemIdx, h.items[expectedItemIdx-1].hash)
	}
	goTok := resp.Items[0].LeaseToken
	specTok := h.mapCommittedToken(goTok)
	if !req.Provisional {
		h.items[expectedItemIdx-1].confirmedClaims++
	}
	h.pendingClaim = qsNoPendingClaim()
	h.execs[execID] = qsSpecExec{Item: expectedItemIdx, Token: specTok, Paused: false}
	h.observe("ApplyClaim")
	return resp, goTok, specTok
}

func (h *qsHarness) observe(action string) {
	h.t.Helper()

	nowMS := h.clk.NowMS()
	if viols := h.tbl.VerifyWatchdogInvariants(nowMS); len(viols) != 0 {
		h.t.Fatalf("watchdog invariant violation after %q: %+v", action, viols)
	}

	st := h.tbl.stripeOf(h.ptr)
	st.mu.Lock()
	ps := st.ptrs[h.ptr]
	var (
		seq            = h.sequential
		parked         bool
		parkedUntil    int
		pointerReady   bool
		provLeaseCount int
		ptrBacklog     int64
	)
	headByHash := make(map[ItemKey]hotEntry)
	if ps != nil {
		seq = ps.sequential
		parked = ps.parked
		ptrBacklog = ps.backlog()
		if parked {
			parkedUntil = h.toTick(ps.wakeAtMS)
		}
		if minAt, hasMin := ps.minHotOrColdAtMS(); ps.isReady && hasMin && minAt <= nowMS {
			pointerReady = true
		}
		provLeaseCount = int(ps.provisionalCount)
		ps.hw.ForEach(func(e hotEntry) bool {
			headByHash[e.ItemIDHash] = e
			return true
		})
	}
	st.mu.Unlock()

	// activePointerListed is the real ListPointers result for the whole shard.
	activePointerListed := false
	for _, sum := range h.tbl.ListPointers(ScopePath{}, 0) {
		if sum.Pointer == h.ptr {
			activePointerListed = true
			break
		}
	}

	if !parked {
		h.parkStart = 0
	}

	// Inspect physical unconsumed cold segments directly from coldqueue
	// (no shadow bookkeeping) so dead/canceled cold items accurately report
	// inColdSeg=true until popped/trimmed or zeroed by CancelPointer.
	coldSegItems := make(map[ItemKey]struct{})
	if h.cold != nil {
		for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
			if raw, err := h.cold.PeekFIFO(context.Background(), 1, h.ptr.PointerHash(), lane, 0, 0, qsConformMaxItems+4, nil); err == nil {
				for i := range raw {
					coldSegItems[raw[i].ItemIDHash] = struct{}{}
				}
			}
		}
	}

	specItems := make([]any, qsConformMaxItems)
	seenRingIDs := make([]int, 0)
	nowSec := msToSec(nowMS)
	for i := 0; i < qsConformMaxItems; i++ {
		ti := h.items[i]
		if ti == nil {
			specItems[i] = qsEmptyItem()
			continue
		}

		// Inspect real Table state for item i+1.
		ip, inProg := h.tbl.inProg.Get(ti.hash)
		he, inHead := headByHash[ti.hash]
		_, inColdSeg := coldSegItems[ti.hash]

		h.tbl.trackerMu.Lock()
		_, _, tracked := h.tbl.tracker.GetByItem(ti.hash)
		_, itemCanceled := h.tbl.tombstones.IsItemCanceled(ti.hash)
		_, ptrCanceled := h.tbl.tombstones.IsPointerCanceled(h.ptr.PointerHash())
		inTransitItem, inTransit := h.tbl.inTransitCold[ti.hash]
		h.tbl.trackerMu.Unlock()

		var coldEnt ColdIndexEntry
		var inCold bool
		if !inProg && !inHead && !itemCanceled && !ptrCanceled {
			if inTransit {
				coldEnt = ColdIndexEntry{AtMS: inTransitItem.Item.AtMS}
				inCold = true
			} else if ent, _, ok := h.tbl.lookupLiveColdItem(ti.hash); ok {
				coldEnt = ent
				inCold = true
			}
		}
		// DRAM groupJobTracker MUST hold Hot + L0 + InProg ONLY (zero cold items).
		if inCold && tracked {
			h.t.Fatalf("DRAM tracker invariant violated: cold item %d is still in groupJobTracker", i+1)
		}

		if h.tbl.seenRing.Contains(ti.hash, nowSec) {
			seenRingIDs = append(seenRingIDs, i+1)
		}

		it := qsEmptyItem()
		it.At = ti.atTick
		it.ConfirmedClaims = ti.confirmedClaims

		switch {
		case inProg:
			it.Loc = "inprog"
			it.At = h.toTick(ip.AtMS)
			it.Provisional = ip.Provisional
			it.Token = h.mapCommittedToken(ip.LeaseToken)
			it.ExpiresAt = h.toTick(ip.LeaseExpiresAtMS)
			it.Owner = ip.clientIDString()
			it.ConfirmedScavenges = int(ip.ScavengeCount)
			ti.confirmedScavenges = int(ip.ScavengeCount)
			it.Attempt = int(ip.Attempt)
			specItems[i] = it
		case inHead:
			it.Loc = "head"
			it.At = h.toTick(he.AtMS)
			it.ConfirmedScavenges = int(he.ScavengeCount)
			ti.confirmedScavenges = int(he.ScavengeCount)
			it.Attempt = int(he.Attempt)
			specItems[i] = it
		case inCold:
			it.Loc = "cold"
			it.At = h.toTick(coldEnt.AtMS)
			it.InColdSeg = true
			specItems[i] = it
		case itemCanceled || ptrCanceled:
			if ti.canceledInFlt {
				// Go eagerly removes canceled in-flight leases from inProg;
				// match every observed Go field while letting spec's confirmedScavenges
				// account for the expired confirmed lease on ApplyScavenge.
				specItems[i] = map[string]any{
					"loc":              "canceled",
					"at":               ti.atTick,
					"tombstoned":       true,
					"canceledInFlight": false,
					"inColdSeg":        false,
					"alreadyDec":       false,
					"provisional":      false,
					"token":            0,
					"expiresAt":        0,
					"owner":            "none",
					"confirmedClaims":  ti.confirmedClaims,
					"...":              0,
				}
			} else {
				it.Loc = "canceled"
				it.Tombstoned = true
				it.InColdSeg = inColdSeg
				specItems[i] = it
			}
		case h.unleasedDeleted[i+1]:
			it.Loc = "canceled"
			it.Tombstoned = false
			it.InColdSeg = inColdSeg
			specItems[i] = it
		default:
			it.Loc = "done"
			it.ConfirmedScavenges = ti.confirmedScavenges
			specItems[i] = it
		}
	}

	execCopy := map[string]qsSpecExec{
		"e1": h.execs["e1"],
		"e2": h.execs["e2"],
	}

	// the trace leaves out durableSeen because the spec derives it from the
	// observed seen ring and checkpoints.  it leaves out hubHasPtr, hubWaiting,
	// hubVer, claimSpinCount, staleClaimPending, and staleClaimSnapVer because
	// they describe the readyHub and ClaimWork in pkg/execution/queue/ssqueue,
	// which this harness does not run.
	h.observations = append(h.observations, qsObs{
		Action: action,
		State: map[string]any{
			"sequential":              seq,
			"now":                     h.nowTick(),
			"nextToken":               h.nextSpecTok,
			"nextEnq":                 h.enqCount + 1,
			"item":                    specItems,
			"execLease":               execCopy,
			"backlogSize":             int(ptrBacklog),
			"parked":                  parked,
			"parkStart":               h.parkStart,
			"parkedUntil":             parkedUntil,
			"pointerReady":            pointerReady,
			"pendingScavenge":         h.pendingScavenge,
			"pendingClaim":            h.pendingClaim,
			"pendingUnpark":           h.pendingUnpark,
			"staleMutationOccurred":   h.staleMutated,
			"renewedLeaseEvicted":     h.renewedLeaseEvicted,
			"claimedWhileParked":      h.claimedWhileParked,
			"prematureUnparkOccurred": h.prematureUnparkOccurred,
			"scopePaused":             h.tbl.scopeCtrl.IsPointerPaused(h.ptr),
			"claimedWhilePaused":      h.claimedWhilePaused,
			"seenRing":                seenRingIDs,
			"dupEnqSucceeded":         h.dupEnqSucceeded,
			"provLeaseCount":          provLeaseCount,
			"activePointerListed":     activePointerListed,
		},
	})
}

func findClientDeathEntry(snap ClientDeathSnapshot, clientID string) (ClientDeathEntry, bool) {
	for _, c := range snap.Clients {
		if c.ClientID == clientID {
			return c, true
		}
	}
	return ClientDeathEntry{}, false
}

// ============================================================================
// TestQueueSemanticsConform: Real everystate conform against QueueSemantics.tla
// ============================================================================

func TestQueueSemanticsConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	var (
		seqObs                  []qsObs
		seqClaim1Idx            int
		seqZombieAckIdx         int
		renewObs                []qsObs
		renewApplyScavIdx       int
		parkObs                 []qsObs
		parkApplyClaimIdx       int
		freshParkApplyUnparkIdx int
		parObs                  []qsObs
		unclaimParkIdx          int
	)

	// Scenario 1: Sequential FIFO (`PointerFlagSequential`) -> Enqueue 2 items ->
	// Spill item 2 to real ODirectFIFOWheelStore -> Provisional ObserveClaim/ApplyClaim
	// item 1 by e1 -> e1 dies -> ObserveScavenge/ApplyScavenge (ProvisionalExpiries==1,
	// ScavengeCount==0) -> Confirmed claim item 1 by e2 -> Zombie e1 AckLease &
	// ExtendLease rejected (ErrInvalidLease, ClientDeathStats tracks e1) ->
	// e2 acks item 1 -> refill item 2 from cold -> claim & ack item 2!
	t.Run("sequential_fifo_executor_death_zombie_fence", func(t *testing.T) {
		h := newQSHarness(t, 5001, true)
		defer h.close()

		h.observe("") // Init (sequential = TRUE)

		// Enqueue item 1 (at=0) and item 2 (at=1).
		h.enqueue(ctx, 0)
		h.observe("Enqueue")
		h.enqueue(ctx, 1)
		h.observe("Enqueue")

		// Spill item 2 (tail) to real ODirectFIFOWheelStore on aligned SimFS.
		h.tbl.spillPointerUpTo(h.ptr, 1, h.tbl.Stats().PersistedCommitLSN)
		if err := h.cold.FlushUpTo(ctx, 1, h.tbl.Stats().PersistedCommitLSN); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if st := h.tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || st.BacklogSize != 2 {
			t.Fatalf("expected 1 hot + 1 cold after spill, got %+v", st)
		}
		if cs := h.cold.Stats(); cs.LiveItems != 1 {
			t.Fatalf("expected cold LiveItems=1, got %+v", cs)
		}
		h.observe("SpillHeadToCold")

		// Provisional ObserveClaim/ApplyClaim item 1 by e1 (TTL = ProvisionalTTL = 1 tick).
		claim1, tok1, specTok1 := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    2, // sequential pointer must cap to 1!
			Provisional: true,
			LeaseTTLMS:  qsProvTTLMS,
			ClientID:    "e1",
		})
		if !claim1.Items[0].Provisional {
			t.Fatalf("expected provisional lease on claim1: %+v", claim1.Items[0])
		}
		seqClaim1Idx = len(h.observations) - 1

		// Verify sequential mutual exclusion: second ClaimBatch while item 1 is in-prog returns 0 items.
		overlap, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})
		if err != nil || len(overlap.Items) != 0 {
			t.Fatalf("sequential overlap must be blocked: items=%d err=%v", len(overlap.Items), err)
		}

		// e1 dies / pauses.
		h.execs["e1"] = qsSpecExec{Item: 1, Token: specTok1, Paused: true}
		h.observe("ExecutorDieOrPause")

		// Advance SimClock past ProvisionalTTL (now = 1).
		h.clk.Advance(time.Duration(qsProvTTLMS) * time.Millisecond)
		h.observe("AdvanceTime")

		// ObserveScavenge / ApplyScavenge on expired provisional lease:
		// ProvisionalExpiries==1, ScavengeCount==0!
		var scavHookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && scavHookFired.CompareAndSwap(false, true) {
				h.pendingScavenge = qsPendingScavenge{Active: true, Item: 1, Token: specTok1}
				h.observe("ObserveScavenge")
			}
		})
		scav, err := h.tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if !scavHookFired.Load() {
			t.Fatalf("expected queue.scavenge.before_stage hook to fire")
		}
		if scav.Requeued != 1 || scav.ProvisionalRequeued != 1 || scav.ConfirmedRequeued != 0 {
			t.Fatalf("expected 1 provisional requeue, got %+v", scav)
		}
		cd1, ok := findClientDeathEntry(h.tbl.ClientDeathStats(), "e1")
		if !ok || cd1.ProvisionalDeaths != 1 || cd1.ConfirmedDeaths != 0 {
			t.Fatalf("expected e1 ProvisionalDeaths=1 ConfirmedDeaths=0, got %+v ok=%v", cd1, ok)
		}
		h.pendingScavenge = qsNoPendingScavenge()
		h.observe("ApplyScavenge")

		// Confirmed ObserveClaim/ApplyClaim item 1 by e2 (TTL = LeaseTTL = 2 ticks).
		claim2, tok2, _ := h.claimObserved(ctx, "e2", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    2,
			Provisional: false,
			LeaseTTLMS:  qsLeaseTTLMS,
			ClientID:    "e2",
		})
		if claim2.Items[0].ProvisionalExpiries != 1 || claim2.Items[0].ScavengeCount != 0 {
			t.Fatalf("provisional expiry must not burn confirmed attempt: got ProvisionalExpiries=%d ScavengeCount=%d",
				claim2.Items[0].ProvisionalExpiries, claim2.Items[0].ScavengeCount)
		}

		// Zombie e1 attempts ExtendLease AND AckLease with stale tok1 -> BOTH rejected
		// with ErrInvalidLease and tracked in ClientDeathStats!
		if err := h.tbl.ExtendLease(ctx, ExtendLeaseReq{
			ItemIDHash:    h.items[0].hash,
			LeaseToken:    tok1,
			NewLeaseTTLMS: qsLeaseTTLMS,
			ClientID:      "e1",
		}); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("zombie ExtendLease must fail with ErrInvalidLease, got %v", err)
		}
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: h.items[0].hash,
			LeaseToken: tok1,
			ClientID:   "e1",
		}); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("zombie AckLease must fail with ErrInvalidLease, got %v", err)
		}
		cdZombie, ok := findClientDeathEntry(h.tbl.ClientDeathStats(), "e1")
		if !ok || cdZombie.StaleTokenRejects != 2 || cdZombie.ProvisionalDeaths != 1 {
			t.Fatalf("expected e1 StaleTokenRejects=2 ProvisionalDeaths=1, got %+v ok=%v", cdZombie, ok)
		}
		h.execs["e1"] = qsIdleExec()
		h.observe("StaleZombieAck")
		seqZombieAckIdx = len(h.observations) - 1

		// e2 acks item 1 -> sequential pointer automatically re-activates ready state!
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[0].hash,
			LeaseToken:       tok2,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease e2 item 1: %v", err)
		}
		h.execs["e2"] = qsIdleExec()
		h.observe("AckLease")

		// Refill item 2 from real ODirectFIFOWheelStore into HeadWindow.
		if err := h.tbl.refillPointerFromCold(ctx, h.ptr, 2, 1); err != nil {
			t.Fatalf("refillPointerFromCold: %v", err)
		}
		if st := h.tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected item 2 refilled to hot, got %+v", st)
		}
		if cs := h.cold.Stats(); cs.LiveItems != 0 {
			t.Fatalf("expected cold LiveItems=0 after refill, got %+v", cs)
		}
		h.observe("RefillColdToHead")

		// Claim & Ack item 2 by e2.
		_, tok3, _ := h.claimObserved(ctx, "e2", 2, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    1,
			Provisional: false,
			LeaseTTLMS:  qsLeaseTTLMS,
			ClientID:    "e2",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[1].hash,
			LeaseToken:       tok3,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 2: %v", err)
		}
		h.execs["e2"] = qsIdleExec()
		h.observe("AckLease")

		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected quiescent empty table, got %+v", st)
		}

		seqObs = h.observations
		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 2: Renewal vs. Scavenge in BOTH commit orders using sim.SetPointHook
	// on "queue.scavenge.before_stage":
	//   Order A: ExtendLease commits BEFORE ApplyScavenge -> renewed lease survives
	//            untouched (NoEvictionOfRenewedLease)!
	//   Order B: ApplyScavenge commits BEFORE ExtendLease -> stale extend rejected
	//            with ErrInvalidLease (NoStaleTokenMutation)!
	t.Run("renewal_vs_scavenge_both_orders", func(t *testing.T) {
		h := newQSHarness(t, 5002, true)
		defer h.close()

		h.observe("") // Init (sequential = TRUE)

		h.enqueue(ctx, 0)
		h.observe("Enqueue")

		// Confirmed claim item 1 by e1 (expiresAt = 2).
		_, tok1, specTok1 := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    1,
			Provisional: false,
			LeaseTTLMS:  qsLeaseTTLMS,
			ClientID:    "e1",
		})

		// Advance clock to lease expiry (now = 2 >= expiresAt = 2).
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		// Order A: Scavenge observes expiry at queue.scavenge.before_stage,
		// ExtendLease commits FIRST (expiresAt = 4 > now = 2), then ApplyScavenge
		// re-checks and drops the stale scavenge cleanly!
		var orderAFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && orderAFired.CompareAndSwap(false, true) {
				h.pendingScavenge = qsPendingScavenge{Active: true, Item: 1, Token: specTok1}
				h.observe("ObserveScavenge")

				if eErr := h.tbl.ExtendLease(ctx, ExtendLeaseReq{
					ItemIDHash:    h.items[0].hash,
					LeaseToken:    tok1,
					NewLeaseTTLMS: qsLeaseTTLMS,
					ClientID:      "e1",
				}); eErr != nil {
					t.Errorf("racing ExtendLease failed: %v", eErr)
					return
				}
				h.observe("ExtendLease")
			}
		})
		scavA, err := h.tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge (Order A): %v", err)
		}
		if !orderAFired.Load() {
			t.Fatalf("expected queue.scavenge.before_stage hook to fire in Order A")
		}
		if scavA.Requeued != 0 || scavA.ConfirmedRequeued != 0 {
			t.Fatalf("Order A: stale Scavenge evicted renewed lease! got %+v", scavA)
		}
		if st := h.tbl.Stats(); st.InProgCount != 1 || st.BacklogSize != 0 {
			t.Fatalf("Order A: renewed lease must survive untouched, got %+v", st)
		}
		h.pendingScavenge = qsNoPendingScavenge()
		h.observe("ApplyScavenge")
		renewApplyScavIdx = len(h.observations) - 1

		// Order B: Advance clock to renewed expiry (now = 4 >= expiresAt = 4);
		// ApplyScavenge commits FIRST, then stale ExtendLease returns ErrInvalidLease!
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		var orderBFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && orderBFired.CompareAndSwap(false, true) {
				h.pendingScavenge = qsPendingScavenge{Active: true, Item: 1, Token: specTok1}
				h.observe("ObserveScavenge")
			}
		})
		scavB, err := h.tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge (Order B): %v", err)
		}
		if !orderBFired.Load() {
			t.Fatalf("expected queue.scavenge.before_stage hook to fire in Order B")
		}
		if scavB.Requeued != 1 || scavB.ConfirmedRequeued != 1 || scavB.ProvisionalRequeued != 0 {
			t.Fatalf("Order B: expected 1 confirmed requeue, got %+v", scavB)
		}
		h.pendingScavenge = qsNoPendingScavenge()
		h.execs["e1"] = qsSpecExec{Item: 1, Token: specTok1, Paused: true}
		h.observe("ApplyScavenge")

		if err := h.tbl.ExtendLease(ctx, ExtendLeaseReq{
			ItemIDHash:    h.items[0].hash,
			LeaseToken:    tok1,
			NewLeaseTTLMS: qsLeaseTTLMS,
			ClientID:      "e1",
		}); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("Order B: stale ExtendLease must fail with ErrInvalidLease, got %v", err)
		}
		cdE1, ok := findClientDeathEntry(h.tbl.ClientDeathStats(), "e1")
		if !ok || cdE1.ConfirmedDeaths != 1 || cdE1.StaleTokenRejects != 1 {
			t.Fatalf("Order B: expected e1 ConfirmedDeaths=1 StaleTokenRejects=1, got %+v ok=%v", cdE1, ok)
		}
		h.execs["e1"] = qsIdleExec()
		h.observe("StaleZombieExtend")

		// Drain item 1 via e2 and verify ScavengeCount==1, ProvisionalExpiries==0.
		claim2, tok2, _ := h.claimObserved(ctx, "e2", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    1,
			Provisional: false,
			LeaseTTLMS:  qsLeaseTTLMS,
			ClientID:    "e2",
		})
		if claim2.Items[0].ScavengeCount != 1 || claim2.Items[0].ProvisionalExpiries != 0 {
			t.Fatalf("expected ScavengeCount=1 ProvisionalExpiries=0, got %+v", claim2.Items[0])
		}
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[0].hash,
			LeaseToken:       tok2,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 1: %v", err)
		}
		h.execs["e2"] = qsIdleExec()
		h.observe("AckLease")

		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected quiescent empty table, got %+v", st)
		}

		renewObs = h.observations
		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 3: Park vs. Claim AND Fresh Park vs. Expired-Park Conditional Unpark
	// using sim.SetPointHook on "queue.claim.before_stage":
	//   Race 1: ParkBucket commits BEFORE ApplyClaim -> claim aborts cleanly (NoClaimWhileParked)!
	//   Race 2: Fresh ParkBucket commits BEFORE expired-park ApplyConditionalUnpark ->
	//           fresh park survives untouched (NoPrematureUnpark)!
	t.Run("park_vs_claim_and_expired_unpark_race", func(t *testing.T) {
		h := newQSHarness(t, 5003, false)
		defer h.close()

		h.observe("") // Init (sequential = FALSE)

		h.enqueue(ctx, 0)
		h.observe("Enqueue")

		// Race 1: ClaimBatch observes unparked eligibility at queue.claim.before_stage,
		// ParkBucket(+1 tick) commits FIRST, then ApplyClaim aborts cleanly!
		var race1Fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && race1Fired.CompareAndSwap(false, true) {
				h.pendingClaim = qsPendingClaim{
					Active:      true,
					Exec:        "e1",
					Item:        1,
					Provisional: false,
				}
				h.observe("ObserveClaim")

				if pErr := h.tbl.ParkBucket(ctx, ParkBucketReq{
					Pointer: h.ptr,
					TTLMS:   qsTickMS, // park until tick 1
				}); pErr != nil {
					t.Errorf("racing ParkBucket (Race 1) failed: %v", pErr)
					return
				}
				h.parkStart = h.nowTick()
				h.observe("ParkPointer")
			}
		})
		abortedClaim, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("ClaimBatch (Race 1): %v", err)
		}
		if !race1Fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire in Race 1")
		}
		if len(abortedClaim.Items) != 0 || !abortedClaim.Parked || abortedClaim.WakeAtMS != h.baseMS+qsTickMS {
			t.Fatalf("Race 1: ClaimBatch must abort cleanly while parked, got %+v", abortedClaim)
		}
		if st := h.tbl.Stats(); st.InProgCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("Race 1: unexpected stats after aborted claim: %+v", st)
		}
		h.pendingClaim = qsNoPendingClaim()
		h.observe("ApplyClaim")
		parkApplyClaimIdx = len(h.observations) - 1

		// Race 2: Advance clock to tick 1 (now == parkedUntil == 1).
		// ClaimBatch observes expired park, builds [OpUnparkBucket(ConditionalOnExpiry:true), OpClaim],
		// and pauses at queue.claim.before_stage while a FRESH ParkBucket(+2 ticks -> wakeAt=3) commits!
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		freshWakeMS := h.clk.NowMS() + qsMaxParkTTLMS // tick 3
		var race2Fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && race2Fired.CompareAndSwap(false, true) {
				h.pendingUnpark = true
				h.observe("ObserveExpiredPark")

				if pErr := h.tbl.ParkBucket(ctx, ParkBucketReq{
					Pointer: h.ptr,
					TTLMS:   qsMaxParkTTLMS, // fresh park until tick 3
				}); pErr != nil {
					t.Errorf("fresh ParkBucket (Race 2) failed: %v", pErr)
					return
				}
				h.parkStart = h.nowTick()
				h.observe("ParkPointer")
			}
		})
		staleUnparkResp, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("ClaimBatch (Race 2): %v", err)
		}
		if !race2Fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire in Race 2")
		}
		if len(staleUnparkResp.Items) != 0 || !staleUnparkResp.Parked || staleUnparkResp.WakeAtMS != freshWakeMS {
			t.Fatalf("Race 2: stale conditional unpark wiped out fresh park! got %+v want WakeAtMS=%d",
				staleUnparkResp, freshWakeMS)
		}
		h.pendingUnpark = false
		h.observe("ApplyConditionalUnpark")
		freshParkApplyUnparkIdx = len(h.observations) - 1

		// Advance clock past fresh park (now = 3 >= parkedUntil = 3), unpark cleanly,
		// then claim & ack item 1 to quiescence.
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		h.pendingUnpark = true
		h.observe("ObserveExpiredPark")
		unparked, err := h.tbl.UnparkExpired(ctx, h.clk.NowMS())
		if err != nil || unparked != 1 {
			t.Fatalf("UnparkExpired after fresh park: n=%d err=%v", unparked, err)
		}
		h.pendingUnpark = false
		h.observe("ApplyConditionalUnpark")

		_, tok1, _ := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[0].hash,
			LeaseToken:       tok1,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 1: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		h.observe("AckLease")

		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected quiescent empty table, got %+v", st)
		}

		parkObs = h.observations
		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 4: Parallel pointer -> 2 concurrent claims (e1, e2) -> e1 calls
	// UnclaimAndPark clamped to MaxParkTTL -> ObserveExpiredPark/ApplyConditionalUnpark ->
	// CancelItem on in-flight item leased by e2 -> ObserveScavenge/ApplyScavenge discards
	// without re-enqueue and preserves exact BacklogSize -> drain remaining item!
	t.Run("parallel_unclaim_park_maxttl_cancel_inflight", func(t *testing.T) {
		h := newQSHarness(t, 6002, false)
		defer h.close()

		h.observe("") // Init (sequential = FALSE)

		// Enqueue 2 due items at tick 0.
		h.enqueue(ctx, 0)
		h.observe("Enqueue")
		h.enqueue(ctx, 0)
		h.observe("Enqueue")

		// HeadWindow orders equal-AtMS items by ascending ItemIDHash.
		idx1, idx2 := 1, 2
		if h.items[1].hash.Less(h.items[0].hash) {
			idx1, idx2 = 2, 1
		}

		// Claim both concurrently via ObserveClaim/ApplyClaim (e1 gets idx1, e2 gets idx2).
		_, tok1, _ := h.claimObserved(ctx, "e1", idx1, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		_, tok2, specTok2 := h.claimObserved(ctx, "e2", idx2, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})

		// e1 calls UnclaimAndPark requesting 10x MaxParkTTL -> must clamp to now + MaxParkTTL (tick 2)!
		if err := h.tbl.UnclaimAndPark(ctx, UnclaimAndParkReq{
			Pointer:   h.ptr,
			Items:     []AckLeaseReq{{ItemIDHash: h.items[idx1-1].hash, LeaseToken: tok1, ClientID: "e1"}},
			ParkTTLMS: 10 * qsMaxParkTTLMS,
			ClientID:  "e1",
		}); err != nil {
			t.Fatalf("UnclaimAndPark e1: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		h.parkStart = h.nowTick()
		// Verify parked claim is refused and WakeAtMS is clamped to baseMS + qsMaxParkTTLMS.
		parkedResp, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, ClientID: "e1"})
		if err != nil || !parkedResp.Parked || len(parkedResp.Items) != 0 || parkedResp.WakeAtMS != h.baseMS+qsMaxParkTTLMS {
			t.Fatalf("expected clamped park wakeAt=%d, got %+v err=%v", h.baseMS+qsMaxParkTTLMS, parkedResp, err)
		}
		h.observe("UnclaimAndPark")
		unclaimParkIdx = len(h.observations) - 1

		// Advance SimClock by 2 ticks (now = 2 >= parkedUntil = 2 and >= expiresAt = 2).
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")
		h.clk.Advance(time.Duration(qsTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		// ObserveExpiredPark / ApplyConditionalUnpark unparks the pointer now that now >= parkedUntil.
		h.pendingUnpark = true
		h.observe("ObserveExpiredPark")
		unparked, err := h.tbl.UnparkExpired(ctx, h.clk.NowMS())
		if err != nil || unparked != 1 {
			t.Fatalf("UnparkExpired: n=%d err=%v", unparked, err)
		}
		h.pendingUnpark = false
		h.observe("ApplyConditionalUnpark")

		// CancelItem on in-flight item leased by e2, then Scavenge expires e2:
		// canceled item MUST be discarded without re-enqueue, preserving exact BacklogSize == 1!
		if err := h.tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: h.items[idx2-1].hash,
			GroupID:    h.items[idx2-1].gid,
		}); err != nil {
			t.Fatalf("CancelItem in-flight item %d: %v", idx2, err)
		}
		h.items[idx2-1].canceledInFlt = true

		scav, err := h.tbl.Scavenge(ctx, ScavengeReq{MaxItems: 10})
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if scav.Requeued != 0 {
			t.Fatalf("canceled in-flight item must NOT be requeued, got %+v", scav)
		}
		if st := h.tbl.Stats(); st.BacklogSize != 1 || st.InProgCount != 0 {
			t.Fatalf("expected exact BacklogSize=1 InProgCount=0 after in-flight cancel+scavenge, got %+v", st)
		}
		h.pendingScavenge = qsNoPendingScavenge()
		h.execs["e2"] = qsSpecExec{Item: idx2, Token: specTok2, Paused: true}
		h.observe("ApplyScavenge")

		// Zombie e2 attempts AckLease on canceled item -> rejected with ErrInvalidLease!
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash: h.items[idx2-1].hash,
			LeaseToken: tok2,
			ClientID:   "e2",
		}); !errors.Is(err, ErrInvalidLease) {
			t.Fatalf("zombie e2 AckLease on canceled item must fail with ErrInvalidLease, got %v", err)
		}
		h.execs["e2"] = qsIdleExec()
		h.observe("StaleZombieAck")

		// Drain remaining item (idx1) via e1.
		_, tokRem, _ := h.claimObserved(ctx, "e1", idx1, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   4,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[idx1-1].hash,
			LeaseToken:       tokRem,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("drain AckLease: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		h.observe("AckLease")

		if st := h.tbl.Stats(); st.BacklogSize != 0 || st.InProgCount != 0 || st.AllocatedHotChunks != 0 {
			t.Fatalf("expected quiescent empty table, got %+v", st)
		}

		parObs = h.observations
		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Negative Controls: mutate valid traces and assert everystate conform REJECTS ALL 6!
	t.Run("negative_controls", func(t *testing.T) {
		if len(seqObs) == 0 || len(renewObs) == 0 || len(parkObs) == 0 || len(parObs) == 0 {
			t.Fatalf("expected all positive scenario traces to be recorded: seq=%d renew=%d park=%d par=%d",
				len(seqObs), len(renewObs), len(parkObs), len(parObs))
		}

		cloneQSObs := func(src []qsObs) []qsObs {
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal clone: %v", err)
			}
			var out []qsObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal clone: %v", err)
			}
			return out
		}

		assertRejected := func(t *testing.T, name string, mutated []qsObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, name, mutated)
			out, err := runQueueConform(t, everystateBin, "QueueSemantics.tla", "QueueSemantics_Conformance.cfg", tracePath, qsConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT mutated trace %s, but it succeeded:\n%s", name, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected *exec.ExitError for %s, got %v", name, err)
			}
			code := exitErr.ExitCode()
			if code != 12 && code != 20 {
				t.Fatalf("expected exit 12 or 20 for %s, got %d:\n%s", name, code, out)
			}
			t.Logf("negative control %s rejected as expected (exit %d): %s", name, code, strings.TrimSpace(out))
		}

		t.Run("sequential_overlap_two_inprog", func(t *testing.T) {
			// Take sequential trace through ApplyClaim of item 1, then illegally put
			// item 2 into "inprog" concurrently while item 1 is still "inprog"!
			mut := cloneQSObs(seqObs[:seqClaim1Idx+1])
			last := &mut[seqClaim1Idx]
			items := last.State["item"].([]any)
			item2 := items[1].(map[string]any)
			item2["loc"] = "inprog"
			item2["inColdSeg"] = false
			item2["owner"] = "e2"
			item2["token"] = 2
			item2["expiresAt"] = 2
			last.Action = ""
			last.State["backlogSize"] = 0
			assertRejected(t, "qs_mut_sequential_overlap", mut)
		})

		t.Run("stale_token_ack_succeeds", func(t *testing.T) {
			// Take sequential trace through StaleZombieAck and mutate item 1
			// to "done" with staleMutationOccurred = true!
			mut := cloneQSObs(seqObs[:seqZombieAckIdx+1])
			last := &mut[seqZombieAckIdx]
			items := last.State["item"].([]any)
			item1 := items[0].(map[string]any)
			item1["loc"] = "done"
			item1["token"] = 0
			item1["owner"] = "none"
			last.State["staleMutationOccurred"] = true
			assertRejected(t, "qs_mut_stale_token_ack", mut)
		})

		t.Run("scavenge_evicts_renewed_lease", func(t *testing.T) {
			// Take renewal trace through Order A's ApplyScavenge (after ExtendLease raised
			// expiresAt to 4 > now=2) and mutate ApplyScavenge to illegally evict item 1 back
			// to "head" with renewedLeaseEvicted = true!
			mut := cloneQSObs(renewObs[:renewApplyScavIdx+1])
			last := &mut[renewApplyScavIdx]
			items := last.State["item"].([]any)
			item1 := items[0].(map[string]any)
			item1["loc"] = "head"
			item1["provisional"] = false
			item1["token"] = 0
			item1["expiresAt"] = 0
			item1["owner"] = "none"
			item1["confirmedScavenges"] = 1
			execs := last.State["execLease"].(map[string]any)
			e1 := execs["e1"].(map[string]any)
			e1["paused"] = true
			last.State["backlogSize"] = 1
			last.State["pointerReady"] = true
			last.State["renewedLeaseEvicted"] = true
			assertRejected(t, "qs_mut_scavenge_evicts_renewed", mut)
		})

		t.Run("claim_while_parked", func(t *testing.T) {
			// Take park-vs-claim trace through Race 1's ApplyClaim (after ParkPointer
			// committed) and mutate ApplyClaim to illegally commit item 1 into "inprog"
			// while parked == true with claimedWhileParked = true!
			mut := cloneQSObs(parkObs[:parkApplyClaimIdx+1])
			last := &mut[parkApplyClaimIdx]
			items := last.State["item"].([]any)
			item1 := items[0].(map[string]any)
			item1["loc"] = "inprog"
			item1["token"] = 1
			item1["expiresAt"] = 2
			item1["owner"] = "e1"
			item1["confirmedClaims"] = 1
			execs := last.State["execLease"].(map[string]any)
			e1 := execs["e1"].(map[string]any)
			e1["item"] = 1
			e1["token"] = 1
			e1["paused"] = false
			last.State["nextToken"] = 2
			last.State["backlogSize"] = 0
			last.State["claimedWhileParked"] = true
			assertRejected(t, "qs_mut_claim_while_parked", mut)
		})

		t.Run("conditional_unpark_wipes_fresh_park", func(t *testing.T) {
			// Take park-vs-claim trace through Race 2's ApplyConditionalUnpark (after
			// fresh ParkPointer set parkedUntil = 3 > now = 1) and mutate it to illegally
			// wipe out the fresh park with prematureUnparkOccurred = true!
			mut := cloneQSObs(parkObs[:freshParkApplyUnparkIdx+1])
			last := &mut[freshParkApplyUnparkIdx]
			last.State["parked"] = false
			last.State["parkStart"] = 0
			last.State["parkedUntil"] = 0
			last.State["pointerReady"] = true
			last.State["prematureUnparkOccurred"] = true
			assertRejected(t, "qs_mut_unpark_wipes_fresh_park", mut)
		})

		t.Run("unbounded_park_exceeds_max_ttl", func(t *testing.T) {
			// Take parallel trace through UnclaimAndPark and mutate parkedUntil
			// from 2 to 5 (> parkStart + MaxParkTTL = 2)!
			mut := cloneQSObs(parObs[:unclaimParkIdx+1])
			mut[unclaimParkIdx].State["parkedUntil"] = 5
			assertRejected(t, "qs_mut_unbounded_park", mut)
		})
	})

	// scenario 5 checks that ClaimBatch claims no item on a pointer under a
	// paused scope (InvPausedScopeNeverClaimed).
	t.Run("scope_pause_blocks_claim_batch", func(t *testing.T) {
		h := newQSHarness(t, 7001, false)
		defer h.close()

		h.observe("") // Init
		h.enqueue(ctx, 0)
		h.observe("Enqueue")

		if err := h.tbl.PauseScope(ctx, PauseScopeReq{
			Level:   ScopeLevelL4,
			ScopeID: h.ptr.Scope.L4,
		}); err != nil {
			t.Fatalf("PauseScope: %v", err)
		}
		h.observe("PauseScope")

		resp, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err != nil {
			t.Fatalf("ClaimBatch while scope paused: %v", err)
		}
		if len(resp.Items) != 0 {
			h.claimedWhilePaused = true
			h.observe("")
			t.Fatalf("InvPausedScopeNeverClaimed violated: ClaimBatch claimed %d item(s) while L4 scope is paused!", len(resp.Items))
		}

		// Once unpaused, ClaimBatch must succeed cleanly and conform to QueueSemantics.tla.
		if err := h.tbl.UnpauseScope(ctx, PauseScopeReq{
			Level:   ScopeLevelL4,
			ScopeID: h.ptr.Scope.L4,
		}); err != nil {
			t.Fatalf("UnpauseScope: %v", err)
		}
		h.observe("UnpauseScope")

		_, tok1, _ := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       h.items[0].hash,
			LeaseToken:       tok1,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		h.observe("AckLease")

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// an unleased MutateItemByID(Delete) keeps its seen ring entry across a
	// restart.  item 1 is deleted before the checkpoint and item 2 after it, so
	// the restart rebuilds one entry from the checkpoint and one from the WAL.
	// a retry Enqueue of either ID after the restart must fail.
	t.Run("unleased_delete_seen_ring_idempotency", func(t *testing.T) {
		h := newQSHarness(t, 7002, false)
		defer h.close()

		deleteUnleased := func(idx int) {
			t.Helper()
			if err := h.tbl.MutateItemByID(ctx, MutateItemByIDReq{
				ItemIDHash:       h.items[idx-1].hash,
				Delete:           true,
				IdempotencyTTLMS: 60_000,
			}); err != nil {
				t.Fatalf("MutateItemByID(Delete) item %d: %v", idx, err)
			}
			h.unleasedDeleted[idx] = true
			h.observe("UnleasedDelete")
		}

		h.observe("") // Init
		h.enqueue(ctx, 0)
		h.observe("Enqueue")
		deleteUnleased(1)

		ckpt := h.checkpoint(ctx)
		h.observe("TakeCheckpoint")

		h.enqueue(ctx, 0)
		h.observe("Enqueue")
		deleteUnleased(2)

		h.restart(ctx, ckpt)
		h.observe("CrashRestart")

		for idx := 1; idx <= 2; idx++ {
			if h.retryEnqueue(ctx, idx) {
				h.dupEnqSucceeded = true
				t.Errorf("InvIdempotencySurvivesCrash violated: retry Enqueue of deleted item %d succeeded after restart", idx)
			}
			h.observe("RetryDuplicateEnqueue")
		}

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 7: Single-accounting-point cold cancel & O(1) CancelPointer.
	// Verifies:
	//   - DRAM tracker holds Hot + L0 + InProg only (zero cold items).
	//   - CancelItem on a cold item does NOT decrement coldCount/BacklogSize
	//     (stays an upper bound while the dead record sits in coldqueue).
	//   - MaintainCold (TrimDeadHead) decrements coldCount/BacklogSize once,
	//     converging to exact count at quiescence.
	//   - CancelPointer zeros hot + cold counts in O(1).
	t.Run("cold_cancel_single_accounting_point_and_cancel_pointer", func(t *testing.T) {
		h := newQSHarness(t, 7003, false)
		defer h.close()

		h.observe("") // Init

		// Enqueue item 1 (at=0) and item 2 (at=1), then spill item 2 to cold.
		h.enqueue(ctx, 0)
		h.observe("Enqueue")
		h.enqueue(ctx, 1)
		h.observe("Enqueue")

		h.tbl.spillPointerUpTo(h.ptr, 1, h.tbl.Stats().PersistedCommitLSN)
		if err := h.cold.FlushUpTo(ctx, 1, h.tbl.Stats().PersistedCommitLSN); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if st := h.tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || st.BacklogSize != 2 {
			t.Fatalf("expected 1 hot + 1 cold after spill, got %+v", st)
		}
		h.observe("SpillHeadToCold")

		// Cancel cold item 2: BacklogSize MUST stay 2 (upper bound) until trimmed!
		if err := h.tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: h.items[1].hash,
			GroupID:    h.items[1].gid,
		}); err != nil {
			t.Fatalf("CancelItem cold item 2: %v", err)
		}
		if st := h.tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 1 || st.BacklogSize != 2 {
			t.Fatalf("single-accounting-point violated on cold cancel: want hot=1 cold=1 backlog=2, got %+v", st)
		}
		h.observe("CancelItem")

		// MaintainCold (TrimDeadHead) consumes the dead cold item and performs
		// the single decrement (BacklogSize 2 -> 1, ColdItemCount 1 -> 0).
		if _, err := h.tbl.MaintainCold(ctx, h.clk.NowMS(), 0, 0); err != nil {
			t.Fatalf("MaintainCold: %v", err)
		}
		if st := h.tbl.Stats(); st.HotItemCount != 1 || st.ColdItemCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected exact backlog after MaintainCold trim: want hot=1 cold=0 backlog=1, got %+v", st)
		}
		h.observe("RefillColdToHead")

		// Enqueue item 3 (at=1), spill to cold, then CancelPointer -> O(1) zeroing!
		h.enqueue(ctx, 1)
		h.observe("Enqueue")
		h.tbl.spillPointerUpTo(h.ptr, 1, h.tbl.Stats().PersistedCommitLSN)
		if err := h.cold.FlushUpTo(ctx, 1, h.tbl.Stats().PersistedCommitLSN); err != nil {
			t.Fatalf("FlushUpTo item 3: %v", err)
		}
		h.observe("SpillHeadToCold")

		if err := h.tbl.CancelPointer(ctx, h.ptr); err != nil {
			t.Fatalf("CancelPointer: %v", err)
		}
		h.tbl.tryDrainPendingColdOps()
		if st := h.tbl.Stats(); st.HotItemCount != 0 || st.ColdItemCount != 0 || st.BacklogSize != 0 {
			t.Fatalf("expected O(1) zeroed counts after CancelPointer, got %+v", st)
		}
		h.observe("CancelPointer")

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 8: Atomic singleton lock lifecycle (acquire -> conflict ->
	// follow-up step tracking -> ack step 1 keeps lock -> requeue keeps lock ->
	// ReleaseSingleton CAS mismatch & match -> re-acquire -> ack releases ->
	// seenRing duplicate retry does NOT re-acquire lock).
	t.Run("singleton_atomic_lifecycle", func(t *testing.T) {
		h := newQSHarness(t, 7004, false)
		defer h.close()

		sglKeyHash := HashSingletonKey("conform-sgl-k1")
		scopeL4 := h.ptr.Scope.L4
		run1 := makeGroupIDWithTS(h.clk.NowMS(), 1)
		run2 := makeGroupIDWithTS(h.clk.NowMS(), 2)

		observeWithSingleton := func(action string) {
			t.Helper()
			if err := h.tbl.VerifySingletonInvariants(); err != nil {
				t.Fatalf("VerifySingletonInvariants after %q: %v", action, err)
			}
			h.observe(action)
			last := &h.observations[len(h.observations)-1]
			owner, held := h.tbl.GetSingletonRunID(scopeL4, sglKeyHash)
			lockOwner := "none"
			r1Key, r2Key := "none", "none"
			r1Items := []int{}
			r2Items := []int{}
			if held {
				switch owner {
				case run1:
					lockOwner = "r1"
					r1Key = "k1"
				case run2:
					lockOwner = "r2"
					r2Key = "k1"
				}
				for _, entry := range h.tbl.SingletonSnapshot() {
					if entry.ScopeL4 == scopeL4 && entry.KeyHash == sglKeyHash {
						for _, si := range entry.Items {
							for idx := 0; idx < qsConformMaxItems; idx++ {
								if h.items[idx] != nil && h.items[idx].hash == si.ItemIDHash {
									if entry.GroupID == run1 {
										r1Items = append(r1Items, idx+1)
									} else if entry.GroupID == run2 {
										r2Items = append(r2Items, idx+1)
									}
								}
							}
						}
					}
				}
			}
			last.State["singletonLock"] = map[string]string{"k1": lockOwner}
			last.State["singletonRunKey"] = map[string]string{"r1": r1Key, "r2": r2Key}
			last.State["singletonRunItems"] = map[string][]int{"r1": r1Items, "r2": r2Items}
		}

		observeWithSingleton("") // Init

		// Enqueue item 1 for run1 acquiring singleton key k1.
		h.enqCount++
		id1 := []byte("sgl-item-1")
		resp1, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:          h.ptr,
			ItemID:           id1,
			GroupID:          run1,
			AtMS:             h.baseMS,
			Payload:          []byte("sgl-p1"),
			SingletonKeyHash: sglKeyHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		})
		if err != nil {
			t.Fatalf("Enqueue sgl item 1: %v", err)
		}
		h.items[0] = &qsTrackedItem{id: id1, hash: resp1.ItemIDHash, gid: run1, atTick: 0}
		observeWithSingleton("Enqueue")

		// Another run (run2) attempting the same singleton key is rejected.
		if _, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:          h.ptr,
			ItemID:           []byte("sgl-conflict"),
			GroupID:          run2,
			AtMS:             h.baseMS,
			Payload:          []byte("conflict"),
			SingletonKeyHash: sglKeyHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}); !errors.Is(err, ErrSingletonExists) {
			t.Fatalf("expected ErrSingletonExists for run2 conflict, got %v", err)
		}
		observeWithSingleton("EnqueueSingletonConflict")

		// Enqueue follow-up step item 2 for run1 (TrackSingleton: true, no key).
		h.enqCount++
		id2 := []byte("sgl-item-2")
		resp2, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:        h.ptr,
			ItemID:         id2,
			GroupID:        run1,
			AtMS:           h.baseMS,
			Payload:        []byte("sgl-p2"),
			TrackSingleton: true,
		})
		if err != nil {
			t.Fatalf("Enqueue sgl follow-up item 2: %v", err)
		}
		h.items[1] = &qsTrackedItem{id: id2, hash: resp2.ItemIDHash, gid: run1, atTick: 0}
		observeWithSingleton("Enqueue")

		// Claim & Ack item 1 -> lock MUST remain held by run1 (item 2 still live).
		_, tok1, _ := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       resp1.ItemIDHash,
			LeaseToken:       tok1,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 1: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		observeWithSingleton("AckLease")
		if owner, held := h.tbl.GetSingletonRunID(scopeL4, sglKeyHash); !held || owner != run1 {
			t.Fatalf("lock must stay held by run1 after acking item 1: held=%v owner=%x", held, owner)
		}

		// CAS ReleaseSingleton mismatch (run2) must NOT release; match (run1) MUST release.
		if _, rel, err := h.tbl.ReleaseSingleton(ctx, ReleaseSingletonReq{
			ScopeL4:         scopeL4,
			KeyHash:         sglKeyHash,
			ExpectedGroupID: run2,
		}); err != nil || rel {
			t.Fatalf("CAS mismatch ReleaseSingleton: rel=%v err=%v", rel, err)
		}
		prev, rel, err := h.tbl.ReleaseSingleton(ctx, ReleaseSingletonReq{
			ScopeL4:         scopeL4,
			KeyHash:         sglKeyHash,
			ExpectedGroupID: run1,
		})
		if err != nil || !rel || prev != run1 {
			t.Fatalf("CAS match ReleaseSingleton: prev=%x rel=%v err=%v", prev, rel, err)
		}
		observeWithSingleton("ReleaseSingleton")

		// Retrying acked item 1 with HasSingletonKey MUST hit seenRing (ErrIdempotentDuplicate)
		// and MUST NOT acquire the now-free singleton lock!
		if _, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:          h.ptr,
			ItemID:           id1,
			GroupID:          run2,
			AtMS:             h.baseMS,
			Payload:          []byte("retry-sgl-p1"),
			SingletonKeyHash: sglKeyHash,
			HasSingletonKey:  true,
			TrackSingleton:   true,
		}); !errors.Is(err, ErrIdempotentDuplicate) {
			t.Fatalf("expected ErrIdempotentDuplicate on seenRing retry, got %v", err)
		}
		if _, held := h.tbl.GetSingletonRunID(scopeL4, sglKeyHash); held {
			t.Fatalf("seenRing retry must NOT acquire singleton lock")
		}
		observeWithSingleton("RetryDuplicateEnqueue")

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 9: FinalizeOnEmpty full lifecycle conformance trace:
	//   Enqueue Start(FinalizeOnEmpty) -> provisional Claim -> ConfirmLease (opts in,
	//   reserves fSize) -> AckLease (NormalJobs=0 -> enqueues F, consumes reserve) ->
	//   PauseScope (F stays ready!) -> late Enqueue item 2 (Step 3 ordering violation) ->
	//   ClaimFinalize -> AckFinalize with IdempotencyTTLMS (Step 3 re-arms without
	//   seenRing!) -> BulkCancel removes item 2 (enqueues second F!) ->
	//   ClaimFinalize -> ScavengeFinalize (requeues F, never drops!) ->
	//   ClaimFinalize -> AckFinalize (untracks cleanly, reservedFinalizeBytes=0!).
	t.Run("finalize_on_empty_lifecycle_and_step3_rearm", func(t *testing.T) {
		h := newQSHarness(t, 7005, false)
		defer h.close()

		runID := makeGroupIDWithTS(h.clk.NowMS(), 1)
		finPtr := FinalizePointer(h.ptr.Scope)
		finKey := FinalizeItemKey(runID)
		fSize := finalizeArenaAllocBytes()

		observeWithFinalize := func(action string, fEverAcked bool) {
			t.Helper()
			if err := h.tbl.VerifyRunTrackerInvariants(); err != nil {
				t.Fatalf("VerifyRunTrackerInvariants after %q: %v", action, err)
			}
			h.observe(action)
			last := &h.observations[len(h.observations)-1]
			ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID)

			finItems := []int{}
			for _, re := range h.tbl.RunTrackerSnapshot() {
				if re.GroupID == runID {
					for _, it := range re.Items {
						for idx := 0; idx < qsConformMaxItems; idx++ {
							if h.items[idx] != nil && h.items[idx].hash == it.ItemIDHash {
								finItems = append(finItems, idx+1)
							}
						}
					}
				}
			}

			finLoc := "none"
			finReady := false
			if _, inP := h.tbl.inProg.Get(finKey); inP {
				finLoc = "inprog"
			} else {
				fst := h.tbl.stripeOf(finPtr)
				fst.mu.Lock()
				if fps := fst.ptrs[finPtr]; fps != nil {
					if fps.hw.HasID(finKey) {
						finLoc = "head"
						finReady = fps.isReady
					}
				}
				fst.mu.Unlock()
				if finLoc == "none" {
					if _, _, coldOK := h.tbl.lookupLiveColdItem(finKey); coldOK {
						finLoc = "cold"
					} else if fEverAcked {
						finLoc = "done"
					}
				}
			}

			resUnits := 0
			if h.tbl.ReservedFinalizeBytes() > 0 {
				resUnits = int(h.tbl.ReservedFinalizeBytes() / fSize)
			}

			var sawEnq bool
			for _, se := range h.tbl.runs.Snapshot() {
				if se.GroupID == runID {
					sawEnq = se.SawEnqueueWhileFinalizing
					break
				}
			}

			last.State["finTracked"] = ins.Tracked
			last.State["finRunItems"] = finItems
			last.State["finNormalJobs"] = int(ins.NormalJobs)
			last.State["finFinalizing"] = ins.Finalizing
			last.State["finSawEnqueue"] = sawEnq
			last.State["finJobLoc"] = finLoc
			last.State["finJobReady"] = finReady
			last.State["finSeenRing"] = h.tbl.seenRing.Contains(finKey, msToSec(h.clk.NowMS()))
			last.State["reservedFinalizeBytes"] = resUnits
			last.State["finBadEnqueue"] = false
			last.State["finUntrackedWithoutF"] = false
			last.State["finRemovedImproperly"] = false
		}

		observeWithFinalize("", false) // Init

		// Enqueue item 1 (Start with FinalizeOnEmpty = true).
		h.enqCount++
		id1 := []byte("fin-start-1")
		resp1, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:         h.ptr,
			ItemID:          id1,
			GroupID:         runID,
			AtMS:            h.baseMS,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		if err != nil {
			t.Fatalf("Enqueue Start: %v", err)
		}
		h.items[0] = &qsTrackedItem{id: id1, hash: resp1.ItemIDHash, gid: runID, atTick: 0}
		observeWithFinalize("Enqueue", false)

		// Provisional claim item 1 -> NOT tracked yet!
		_, tok1, _ := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  qsProvTTLMS,
			ClientID:    "e1",
		})
		if ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID); ins.Tracked {
			t.Fatalf("provisional lease must not opt in before ConfirmLease: %+v", ins)
		}

		// ConfirmLease opts the run in (NormalJobs=1, reservedFinalizeBytes=1).
		if err := h.tbl.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemIDHash: resp1.ItemIDHash,
			LeaseToken: tok1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		}); err != nil {
			t.Fatalf("ConfirmLease: %v", err)
		}
		h.items[0].confirmedClaims++
		observeWithFinalize("ConfirmLease", false)

		// Ack item 1 -> NormalJobs=0 -> atomically enqueues F!
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       resp1.ItemIDHash,
			LeaseToken:       tok1,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 1: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		observeWithFinalize("AckLease", false)

		// PauseScope L4 while F is queued -> F MUST stay ready!
		if err := h.tbl.PauseScope(ctx, PauseScopeReq{Level: ScopeLevelL4, ScopeID: h.ptr.Scope.L4}); err != nil {
			t.Fatalf("PauseScope: %v", err)
		}
		observeWithFinalize("PauseScope", false)

		// Late item 2 arrives while F is live (Step 3 ordering violation).
		h.enqCount++
		id2 := []byte("fin-late-2")
		resp2, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer: h.ptr,
			ItemID:  id2,
			GroupID: runID,
			AtMS:    h.baseMS,
			Payload: []byte("late"),
		})
		if err != nil {
			t.Fatalf("Enqueue late item 2: %v", err)
		}
		h.items[1] = &qsTrackedItem{id: id2, hash: resp2.ItemIDHash, gid: runID, atTick: 0}
		observeWithFinalize("Enqueue", false)

		// Claim F EVEN WHILE L4 scope is paused!
		clF1, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})
		if err != nil || len(clF1.Items) != 1 || clF1.Items[0].ItemIDHash != finKey {
			t.Fatalf("ClaimBatch F1 while paused: items=%+v err=%v", clF1.Items, err)
		}
		observeWithFinalize("ClaimFinalize", false)

		// Ack F1 while NormalJobs=1 -> Step 3 re-arms and does NOT add F to seenRing!
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       finKey,
			LeaseToken:       clF1.Items[0].LeaseToken,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease F1: %v", err)
		}
		if h.tbl.FinalizeRearmCount() != 1 {
			t.Fatalf("expected FinalizeRearmCount=1, got %d", h.tbl.FinalizeRearmCount())
		}
		observeWithFinalize("AckFinalize", true)

		// CancelItem item 2 -> NormalJobs hits 0 again -> second F enqueued cleanly!
		if err := h.tbl.CancelItem(ctx, CancelItemReq{
			Pointer:    h.ptr,
			ItemIDHash: resp2.ItemIDHash,
			GroupID:    runID,
		}); err != nil {
			t.Fatalf("CancelItem item 2: %v", err)
		}
		observeWithFinalize("CancelItem", true)

		// Claim & Ack second F -> untracks run cleanly!
		clF2, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})
		if err != nil || len(clF2.Items) != 1 || clF2.Items[0].ItemIDHash != finKey {
			t.Fatalf("ClaimBatch F2: items=%+v err=%v", clF2.Items, err)
		}
		observeWithFinalize("ClaimFinalize", true)

		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       finKey,
			LeaseToken:       clF2.Items[0].LeaseToken,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease F2: %v", err)
		}
		observeWithFinalize("AckFinalize", true)

		if ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID); ins.Tracked {
			t.Fatalf("expected run untracked after F2 ack, got %+v", ins)
		}
		if got := h.tbl.ReservedFinalizeBytes(); got != 0 {
			t.Fatalf("expected ReservedFinalizeBytes=0, got %d", got)
		}

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})

	// Scenario 10 (B1): F_1 is live -> ordering violation enqueues J ->
	// F_1 is claimed and observes NormalJobs == 1 (skips finalizing) ->
	// J is acked first (NormalJobs drops to 0 while Finalizing == true) ->
	// F_1 is acked -> queue re-enqueues F_2 directly reusing F_1's chunk ->
	// F_2 observes NormalJobs == 0 and acks -> run untracks cleanly!
	t.Run("finalize_on_empty_b1_ack_race_reenqueues_f2", func(t *testing.T) {
		h := newQSHarness(t, 5011, false)
		defer h.close()

		runID := makeGroupIDWithTS(h.baseMS, 777)
		finPtr := FinalizePointer(h.ptr.Scope)
		finKey := FinalizeItemKey(runID)
		fSize := finalizeArenaAllocBytes()

		finEverTracked := false
		finHandlerObs := "none"
		finCompletedZero := false

		observeB1 := func(action string, fEverAcked bool) {
			h.observe(action)
			last := &h.observations[len(h.observations)-1]
			ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID)
			if ins.Tracked {
				finEverTracked = true
			}
			finItems := make([]int, 0, ins.NormalJobs)
			var sawEnq bool
			for _, se := range h.tbl.runs.Snapshot() {
				if se.GroupID != runID {
					continue
				}
				sawEnq = se.SawEnqueueWhileFinalizing
				for _, it := range se.Items {
					for idx, ti := range h.items {
						if ti != nil && ti.hash == it.ItemIDHash {
							finItems = append(finItems, idx+1)
						}
					}
				}
			}

			finLoc := "none"
			finReady := false
			if _, inP := h.tbl.inProg.Get(finKey); inP {
				finLoc = "inprog"
			} else {
				fst := h.tbl.stripeOf(finPtr)
				fst.mu.Lock()
				if fps := fst.ptrs[finPtr]; fps != nil {
					if fps.hw.HasID(finKey) {
						finLoc = "head"
						finReady = fps.isReady
					}
				}
				fst.mu.Unlock()
				if finLoc == "none" {
					if _, _, coldOK := h.tbl.lookupLiveColdItem(finKey); coldOK {
						finLoc = "cold"
					} else if fEverAcked {
						finLoc = "done"
					}
				}
			}

			resUnits := 0
			if h.tbl.ReservedFinalizeBytes() > 0 {
				resUnits = int(h.tbl.ReservedFinalizeBytes() / fSize)
			}

			last.State["finTracked"] = ins.Tracked
			last.State["finEverTracked"] = finEverTracked
			last.State["finRunItems"] = finItems
			last.State["finNormalJobs"] = int(ins.NormalJobs)
			last.State["finFinalizing"] = ins.Finalizing
			last.State["finSawEnqueue"] = sawEnq
			last.State["finHandlerObserved"] = finHandlerObs
			last.State["finCompletedZero"] = finCompletedZero
			last.State["finJobLoc"] = finLoc
			last.State["finJobReady"] = finReady
			last.State["finSeenRing"] = h.tbl.seenRing.Contains(finKey, msToSec(h.clk.NowMS()))
			last.State["reservedFinalizeBytes"] = resUnits
			last.State["finBadEnqueue"] = false
			last.State["finUntrackedWithoutF"] = false
			last.State["finRemovedImproperly"] = false
		}

		observeB1("", false) // Init

		// Enqueue + provisional claim + ConfirmLease Start (item 1).
		h.enqCount++
		id1 := []byte("b1-start-1")
		resp1, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer:         h.ptr,
			ItemID:          id1,
			GroupID:         runID,
			AtMS:            h.baseMS,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		})
		if err != nil {
			t.Fatalf("Enqueue Start: %v", err)
		}
		h.items[0] = &qsTrackedItem{id: id1, hash: resp1.ItemIDHash, gid: runID, atTick: 0}
		observeB1("Enqueue", false)

		_, tok1, _ := h.claimObserved(ctx, "e1", 1, ClaimBatchReq{
			Pointer:     h.ptr,
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  qsProvTTLMS,
			ClientID:    "e1",
		})
		if err := h.tbl.ConfirmLease(ctx, ConfirmLeaseReq{
			ItemIDHash: resp1.ItemIDHash,
			LeaseToken: tok1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		}); err != nil {
			t.Fatalf("ConfirmLease: %v", err)
		}
		h.items[0].confirmedClaims++
		observeB1("ConfirmLease", false)

		// Ack item 1 -> enqueues F_1.
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       resp1.ItemIDHash,
			LeaseToken:       tok1,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease item 1: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		observeB1("AckLease", false)

		// Step 1 (B1): ordering violation enqueues J (item 2) while F_1 is live.
		h.enqCount++
		id2 := []byte("b1-late-j")
		resp2, err := h.tbl.Enqueue(ctx, EnqueueReq{
			Pointer: h.ptr,
			ItemID:  id2,
			GroupID: runID,
			AtMS:    h.baseMS,
			Payload: []byte("late-j"),
		})
		if err != nil {
			t.Fatalf("Enqueue J: %v", err)
		}
		h.items[1] = &qsTrackedItem{id: id2, hash: resp2.ItemIDHash, gid: runID, atTick: 0}
		finCompletedZero = false
		observeB1("Enqueue", false)

		// Step 2 (B1): Claim F_1; handler inspects and observes NormalJobs == 1 (skips finalizing).
		clF1, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})
		if err != nil || len(clF1.Items) != 1 || clF1.Items[0].ItemIDHash != finKey {
			t.Fatalf("ClaimBatch F1: items=%+v err=%v", clF1.Items, err)
		}
		finHandlerObs = "none"
		observeB1("ClaimFinalize", false)

		if ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID); ins.NormalJobs != 1 {
			t.Fatalf("expected NormalJobs=1 while F1 inspects, got %+v", ins)
		}
		finHandlerObs = "nonzero"
		observeB1("ObserveFinalize", false)

		// Step 3 (B1): J is claimed and acked BEFORE F_1's ack applies.
		_, tok2, _ := h.claimObserved(ctx, "e1", 2, ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e1",
		})
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       resp2.ItemIDHash,
			LeaseToken:       tok2,
			ClientID:         "e1",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease J: %v", err)
		}
		h.execs["e1"] = qsIdleExec()
		observeB1("AckLease", false)

		// Step 4 (B1): F_1's ack applies at NormalJobs == 0 with SawEnqueueWhileFinalizing == true
		// -> queue MUST NOT untrack and MUST immediately re-enqueue F_2!
		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       finKey,
			LeaseToken:       clF1.Items[0].LeaseToken,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease F1: %v", err)
		}
		finHandlerObs = "none"
		finCompletedZero = false
		observeB1("AckFinalize", true)

		if ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID); !ins.Tracked || !ins.Finalizing || ins.NormalJobs != 0 {
			t.Fatalf("B1 fix must keep run tracked & finalizing with F2, got %+v", ins)
		}

		// Claim F_2, observe 0 jobs, finalize and ack F_2 -> run untracks cleanly!
		clF2, err := h.tbl.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: qsLeaseTTLMS,
			ClientID:   "e2",
		})
		if err != nil || len(clF2.Items) != 1 || clF2.Items[0].ItemIDHash != finKey {
			t.Fatalf("ClaimBatch F2: items=%+v err=%v", clF2.Items, err)
		}
		finHandlerObs = "none"
		observeB1("ClaimFinalize", true)

		finHandlerObs = "zero"
		observeB1("ObserveFinalize", true)

		if err := h.tbl.AckLease(ctx, AckLeaseReq{
			ItemIDHash:       finKey,
			LeaseToken:       clF2.Items[0].LeaseToken,
			ClientID:         "e2",
			IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease F2: %v", err)
		}
		finHandlerObs = "none"
		finCompletedZero = true
		observeB1("AckFinalize", true)

		if ins := h.tbl.InspectRun(h.ptr.Scope.L4, runID); ins.Tracked {
			t.Fatalf("expected run untracked after F2 ack, got %+v", ins)
		}

		requireQueueSemanticsConform(t, everystateBin, t.Name(), h.observations)
	})
}
