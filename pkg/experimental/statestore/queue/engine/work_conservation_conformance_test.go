package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

const (
	wcConformMaxItems    = 4
	wcConformHiddenSteps = 4
	wcTickMS             = int64(1000)
)

type wcWALRec struct {
	Op             string `json:"op"`
	Item           int    `json:"item"`
	IsDelete       bool   `json:"isDelete"`
	HasAtMS        bool   `json:"hasAtMS"`
	AtMS           int    `json:"atMS"`
	ReplacePayload bool   `json:"replacePayload"`
	PayloadVer     int    `json:"payloadVer"`
	HasSnap        bool   `json:"hasSnap"`
	SnapMutLSN     int    `json:"snapMutLSN"`
	SnapPayloadVer int    `json:"snapPayloadVer"`
	SnapAttempt    int    `json:"snapAttempt"`
}

type wcItemState struct {
	Tier          string `json:"tier"`
	PayloadVer    int    `json:"payloadVer"`
	AtMS          int    `json:"atMS"`
	Attempt       int    `json:"attempt"`
	MutLSN        int    `json:"mutLSN"`
	Tombstoned    bool   `json:"tombstoned"`
	SupersededLSN int    `json:"supersededLSN"`
	InTracker     bool   `json:"inTracker"`
	InColdIdx     bool   `json:"inColdIdx"`
	ArenaHandle   string `json:"arenaHandle"`
	InTransitCold bool   `json:"inTransitCold"`
}

// specValue returns s as a partial spec record.  the "..." key lets refillArmed
// stay unconstrained, because it marks a refill call that is still running and
// the Table has no field for that.  an item in no live tier also leaves out
// payloadVer, atMS, attempt, and mutLSN, because the Table keeps no entry for it.
func (s wcItemState) specValue() map[string]any {
	v := map[string]any{
		"tier":          s.Tier,
		"tombstoned":    s.Tombstoned,
		"supersededLSN": s.SupersededLSN,
		"inTracker":     s.InTracker,
		"inColdIdx":     s.InColdIdx,
		"arenaHandle":   s.ArenaHandle,
		"inTransitCold": s.InTransitCold,
		"...":           0,
	}
	switch s.Tier {
	case "Hot", "L0", "Cold", "InProg":
		v["payloadVer"] = s.PayloadVer
		v["atMS"] = s.AtMS
		v["attempt"] = s.Attempt
		v["mutLSN"] = s.MutLSN
	}
	return v
}

type wcObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func wcEmptyItemState() wcItemState {
	return wcItemState{
		Tier:        "Absent",
		ArenaHandle: "None",
	}
}

func requireQueueWorkConservationConform(t *testing.T, everystateBin, name string, obs []wcObs) {
	t.Helper()
	tracePath := writeQueueTrace(t, name, obs)
	out, err := runQueueConform(t, everystateBin, "QueueWorkConservation.tla", "QueueWorkConservation_Conformance.cfg", tracePath, wcConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			name, err, out, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", name, len(obs), strings.TrimSpace(out))
}

type wcTrackedItem struct {
	id   []byte
	hash queue.ItemKey
	gid  [16]byte
}

// wcReplicaHarness drives a real Leader *Table and Follower *Table with
// independent ODirectFIFOWheelStore cold stores over the same committed WAL
// stream, recording real state observations for QueueWorkConservation.tla.
type wcReplicaHarness struct {
	t      *testing.T
	baseMS int64
	clk    *sim.SimClock
	ptr    queue.PointerKey

	// leaderClk is the leader Table clock.  a test sets onNowMS to run other
	// leader calls inside MutateItemByID, after its GetItem and before it
	// stages the WAL record.
	leaderClk  *hookClock
	leaderLog  *LocalLog
	leaderCold *coldqueue.ODirectFIFOWheelStore
	leader     *Table

	followerLog  *LocalLog
	followerCold *coldqueue.ODirectFIFOWheelStore
	follower     *Table

	followerAppliedLSN uint64
	items              [wcConformMaxItems]*wcTrackedItem
	observations       []wcObs
}

func newWCReplicaHarness(t *testing.T, seed uint64, maxHotDRAMBytes int64) *wcReplicaHarness {
	t.Helper()
	baseTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	mkCold := func(s uint64) *coldqueue.ODirectFIFOWheelStore {
		fs := sim.NewSimFS(sim.NewRand(s))
		fs.SetRequireAlignedIO(coldqueue.PageSize)
		c, err := coldqueue.Open(coldqueue.Options{
			FS:     fs,
			Clock:  clk,
			SyncIO: true,
		})
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		return c
	}

	lCold := mkCold(seed)
	fCold := mkCold(seed + 100)

	lClk := &hookClock{SimClock: clk}
	lLog := NewLocalLog()
	lTbl, err := NewTable(TableOptions{
		VShard:          1,
		Log:             lLog,
		Clock:           lClk,
		Cold:            lCold,
		MaxKHot:         4,
		MinKHot:         1,
		MaxHotDRAMBytes: maxHotDRAMBytes,
		ArenaMaxBytes:   maxHotDRAMBytes,
		PoisonOnFree:    true,
	})
	if err != nil {
		t.Fatalf("NewTable(leader): %v", err)
	}
	lLog.BindTable(lTbl)

	fLog := NewLocalLog()
	fTbl, err := NewTable(TableOptions{
		VShard:          1,
		Log:             fLog,
		Clock:           clk,
		Cold:            fCold,
		MaxKHot:         4,
		MinKHot:         1,
		MaxHotDRAMBytes: maxHotDRAMBytes,
		ArenaMaxBytes:   maxHotDRAMBytes,
		PoisonOnFree:    true,
	})
	if err != nil {
		t.Fatalf("NewTable(follower): %v", err)
	}
	fLog.BindTable(fTbl)

	return &wcReplicaHarness{
		t:            t,
		baseMS:       baseTime.UnixMilli(),
		clk:          clk,
		ptr:          makePtr(1, 1, 9001),
		leaderClk:    lClk,
		leaderLog:    lLog,
		leaderCold:   lCold,
		leader:       lTbl,
		followerLog:  fLog,
		followerCold: fCold,
		follower:     fTbl,
	}
}

func (h *wcReplicaHarness) close() {
	if h.leader != nil {
		_ = h.leader.Close()
	}
	if h.leaderCold != nil {
		_ = h.leaderCold.Close()
	}
	if h.follower != nil {
		_ = h.follower.Close()
	}
	if h.followerCold != nil {
		_ = h.followerCold.Close()
	}
}

func wcPayloadForVer(ver int) []byte {
	return []byte(fmt.Sprintf("v%d", ver))
}

func wcVerFromPayload(p []byte) int {
	var v int
	if _, err := fmt.Sscanf(string(p), "v%d", &v); err == nil {
		return v
	}
	return 0
}

func (h *wcReplicaHarness) atMSForSpec(specAt int) int64 {
	// specAt <= 1 is Hot (within L0ImmediateHorizonMS = 10s);
	// specAt >= 2 is L0 (> L0ImmediateHorizonMS).
	if specAt <= 1 {
		return h.baseMS + int64(specAt)*wcTickMS
	}
	return h.baseMS + L0ImmediateHorizonMS + int64(specAt-1)*wcTickMS
}

func (h *wcReplicaHarness) specAtFromMS(ms int64) int {
	if ms <= h.baseMS {
		return 0
	}
	if ms <= h.baseMS+L0ImmediateHorizonMS {
		return int((ms - h.baseMS) / wcTickMS)
	}
	return 1 + int((ms-(h.baseMS+L0ImmediateHorizonMS))/wcTickMS)
}

func (h *wcReplicaHarness) registerItem(idx int, id string) *wcTrackedItem {
	h.t.Helper()
	if idx < 1 || idx > wcConformMaxItems {
		h.t.Fatalf("item idx %d out of bounds [1..%d]", idx, wcConformMaxItems)
	}
	ti := &wcTrackedItem{
		id:   []byte(id),
		hash: queue.HashItemID([]byte(id)),
		gid:  makeGroupIDWithTS(h.clk.NowMS(), uint64(idx)),
	}
	h.items[idx-1] = ti
	return ti
}

func (h *wcReplicaHarness) replicateNextToFollower(ctx context.Context) (uint64, bool) {
	h.t.Helper()
	recs := h.leaderLog.RecordsAfter(h.followerAppliedLSN)
	if len(recs) == 0 {
		return h.followerAppliedLSN, false
	}
	rec := recs[0]
	if err := h.follower.AddReplicated(rec.LSN, rec.Payload); err != nil {
		h.t.Fatalf("follower AddReplicated(lsn=%d): %v", rec.LSN, err)
	}
	h.follower.AdvanceCommit(rec.LSN)
	h.follower.SetPersistedCommitLSN(rec.LSN)
	if err := h.follower.LastApplyError(); err != nil {
		h.t.Fatalf("follower LastApplyError after lsn=%d: %v", rec.LSN, err)
	}
	h.followerAppliedLSN = rec.LSN
	return rec.LSN, true
}

func (h *wcReplicaHarness) maintainFollowerCold(ctx context.Context) {
	h.t.Helper()
	if _, err := h.follower.MaintainCold(ctx, h.clk.NowMS(), 0, 0); err != nil {
		h.t.Fatalf("follower MaintainCold: %v", err)
	}
}

// replicateAllToFollower applies every leader WAL record the follower has not
// applied yet and records one ApplyNextWAL observation for each record.
func (h *wcReplicaHarness) replicateAllToFollower(ctx context.Context) {
	h.t.Helper()
	for {
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			return
		}
		h.observe(ctx, "ApplyNextWAL")
	}
}

func (h *wcReplicaHarness) itemIndex(hash queue.ItemKey) int {
	for i, ti := range h.items {
		if ti != nil && ti.hash == hash {
			return i + 1
		}
	}
	h.t.Fatalf("WAL record names untracked item hash %x", hash)
	return 0
}

// decodeWAL decodes every record in the leader LocalLog into the spec wal
// sequence.  each record must contain exactly one mutation that the spec models.
func (h *wcReplicaHarness) decodeWAL() []wcWALRec {
	h.t.Helper()
	recs := h.leaderLog.RecordsAfter(0)
	out := make([]wcWALRec, 0, len(recs))
	for _, r := range recs {
		muts, err := DecodeMutations(nil, r.Payload)
		if err != nil {
			h.t.Fatalf("decode WAL record %d: %v", r.LSN, err)
		}
		if len(muts) != 1 {
			h.t.Fatalf("WAL record %d contains %d mutations, want 1", r.LSN, len(muts))
		}
		m := muts[0]
		w := wcWALRec{Item: h.itemIndex(m.ItemIDHash)}
		switch m.Op {
		case OpEnqueue:
			w.Op = "Enqueue"
			w.HasAtMS = true
			w.AtMS = h.specAtFromMS(m.AtMS)
			w.PayloadVer = wcVerFromPayload(m.Payload)
		case OpClaim:
			w.Op = "Claim"
		case OpAckLease:
			w.Op = "Ack"
		case OpRequeue:
			w.Op = "Requeue"
			w.HasAtMS = true
			w.AtMS = h.specAtFromMS(m.AtMS)
			w.ReplacePayload = m.ReplacePayload
			if m.ReplacePayload {
				w.PayloadVer = wcVerFromPayload(m.Payload)
			}
		case OpMutateItemByID:
			w.Op = "Mutate"
			w.IsDelete = m.MutateDelete
			w.HasAtMS = m.MutateHasAtMS
			if m.MutateHasAtMS {
				w.AtMS = h.specAtFromMS(m.AtMS)
			}
			w.ReplacePayload = m.ReplacePayload
			w.HasSnap = m.MutateHasSnapshot
			if m.MutateHasSnapshot {
				w.SnapMutLSN = int(m.ExpectedMutLSN)
				w.SnapPayloadVer = wcVerFromPayload(m.Payload)
				w.SnapAttempt = int(m.Attempt)
			}
		default:
			h.t.Fatalf("WAL record %d has op %d, which QueueWorkConservation.tla does not model", r.LSN, m.Op)
		}
		out = append(out, w)
	}
	return out
}

// terminalTier returns the spec tier of an item that is in no live tier of the
// replica.  it reads the last record for the item in the WAL prefix that the
// replica applied, where Ack gives "Acked" and Mutate(Delete) gives "Deleted".
func terminalTier(wal []wcWALRec, appliedLSN int, item int) string {
	for lsn := min(appliedLSN, len(wal)); lsn >= 1; lsn-- {
		w := wal[lsn-1]
		if w.Item != item {
			continue
		}
		switch {
		case w.Op == "Ack":
			return "Acked"
		case w.Op == "Mutate" && w.IsDelete:
			return "Deleted"
		case w.Op == "Enqueue":
			return "Absent"
		}
	}
	return "Absent"
}

func (h *wcReplicaHarness) spillReplicaToCold(ctx context.Context, replica string, keepHot int) {
	h.t.Helper()
	tbl, cold := h.leader, h.leaderCold
	if replica == "F" {
		tbl, cold = h.follower, h.followerCold
	}
	persisted := tbl.Stats().PersistedCommitLSN
	tbl.spillPointerUpTo(h.ptr, keepHot, persisted)
	if err := cold.FlushUpTo(ctx, 1, persisted); err != nil {
		h.t.Fatalf("FlushUpTo(%s): %v", replica, err)
	}
}

func (h *wcReplicaHarness) inspectReplicaState(ctx context.Context, replica string, wal []wcWALRec) ([]wcItemState, int) {
	h.t.Helper()
	tbl := h.leader
	if replica == "F" {
		tbl = h.follower
	}
	appliedLSN := int(tbl.Stats().AppliedLSN)

	st := tbl.stripeOf(h.ptr)
	st.mu.Lock()
	ps := st.ptrs[h.ptr]
	var coldCnt int
	hotByHash := make(map[queue.ItemKey]hotEntry)
	if ps != nil {
		coldCnt = int(ps.coldCount + ps.inTransitCount)
		ps.hw.ForEach(func(e hotEntry) bool {
			hotByHash[e.ItemIDHash] = e
			return true
		})
	}
	l0ByHash := make(map[queue.ItemKey]l0Entry)
	for _, ent := range tbl.l0.PeekForPointer(h.ptr, 0, 0) {
		l0ByHash[ent.Entry.ItemIDHash] = ent
	}
	st.mu.Unlock()

	out := make([]wcItemState, wcConformMaxItems)
	for i := 1; i <= wcConformMaxItems; i++ {
		ti := h.items[i-1]
		if ti == nil {
			out[i-1] = wcEmptyItemState()
			continue
		}

		ip, inProg := tbl.inProg.Get(ti.hash)
		he, inHot := hotByHash[ti.hash]
		le, inL0 := l0ByHash[ti.hash]

		tbl.trackerMu.Lock()
		_, _, tracked := tbl.tracker.GetByItem(ti.hash)
		_, itemCanceled := tbl.tombstones.IsItemCanceled(ti.hash)
		inTransitItem, inTransit := tbl.inTransitCold[ti.hash]
		tbl.trackerMu.Unlock()

		tbl.tombstones.mu.RLock()
		supLSN, _ := tbl.tombstones.superseded.Get(ti.hash)
		tbl.tombstones.mu.RUnlock()

		var coldEnt ColdIndexEntry
		var inCold bool
		var inColdIdx bool
		if !inProg && !inHot && !inL0 && !tracked {
			if inTransit && !tbl.tombstones.IsColdItemDead(
				inTransitItem.Pointer.Scope.L4,
				inTransitItem.Pointer.PointerHash(),
				inTransitItem.Item.GroupID,
				ti.hash,
				inTransitItem.Item.EnqueueLSN,
				coldItemMutLSN(&inTransitItem.Item),
			) {
				coldEnt = ColdIndexEntry{
					AtMS:   inTransitItem.Item.AtMS,
					MutLSN: coldItemMutLSN(&inTransitItem.Item),
				}
				inCold = true
			} else if ent, _, ok := tbl.lookupLiveColdItem(ti.hash); ok {
				coldEnt = ent
				inCold = true
				inColdIdx = true
			}
		}

		s := wcEmptyItemState()
		s.InTracker = tracked
		s.InColdIdx = inColdIdx
		s.SupersededLSN = int(supLSN)
		s.Tombstoned = itemCanceled
		s.InTransitCold = inTransit

		switch {
		case inProg:
			s.Tier = "InProg"
			s.AtMS = h.specAtFromMS(ip.AtMS)
			s.Attempt = int(ip.Attempt)
			s.MutLSN = int(max(ip.EnqueueLSN, ip.LastMutLSN))
			if ip.ArenaHandle == InvalidArenaHandle {
				s.ArenaHandle = "Invalid"
			} else if _, _, pl, err := tbl.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen); err != nil {
				s.ArenaHandle = "Invalid"
			} else {
				s.ArenaHandle = "Valid"
				s.PayloadVer = wcVerFromPayload(pl)
			}
		case inHot:
			s.Tier = "Hot"
			s.AtMS = h.specAtFromMS(he.AtMS)
			s.Attempt = int(he.Attempt)
			s.MutLSN = int(max(he.EnqueueLSN, he.LastMutLSN))
			if he.ArenaHandle == InvalidArenaHandle {
				s.ArenaHandle = "Invalid"
			} else if _, _, pl, err := tbl.arena.ReadPackedItemCopy(he.ArenaHandle, he.EncodedLen); err != nil {
				s.ArenaHandle = "Invalid"
			} else {
				s.ArenaHandle = "Valid"
				s.PayloadVer = wcVerFromPayload(pl)
			}
		case inL0:
			s.Tier = "L0"
			s.AtMS = h.specAtFromMS(le.Entry.AtMS)
			s.Attempt = int(le.Entry.Attempt)
			s.MutLSN = int(max(le.Entry.EnqueueLSN, le.Entry.LastMutLSN))
			if le.Entry.ArenaHandle == InvalidArenaHandle {
				s.ArenaHandle = "Invalid"
			} else if _, _, pl, err := tbl.arena.ReadPackedItemCopy(le.Entry.ArenaHandle, le.Entry.EncodedLen); err != nil {
				s.ArenaHandle = "Invalid"
			} else {
				s.ArenaHandle = "Valid"
				s.PayloadVer = wcVerFromPayload(pl)
			}
		case inCold:
			s.Tier = "Cold"
			s.AtMS = h.specAtFromMS(coldEnt.AtMS)
			s.MutLSN = int(coldEnt.MutLSN)
			s.ArenaHandle = "None"
			if stored, err := tbl.GetItem(ctx, ti.hash); err == nil {
				s.Attempt = int(stored.Attempt)
				s.PayloadVer = wcVerFromPayload(stored.Payload)
			}
		default:
			s.Tier = terminalTier(wal, appliedLSN, i)
			s.ArenaHandle = "None"
		}
		out[i-1] = s
	}
	return out, coldCnt
}

// observe records the leader and follower Table state.  it leaves out
// pendingSnap, because that is a local variable in MutateItemByID and the
// decoded WAL record shows its effect.  it leaves out droppedCommittedMutate,
// because a dropped mutation shows as a rep value that the spec does not allow.
func (h *wcReplicaHarness) observe(ctx context.Context, action string) {
	h.t.Helper()
	wal := h.decodeWAL()
	repL, coldL := h.inspectReplicaState(ctx, "L", wal)
	repF, coldF := h.inspectReplicaState(ctx, "F", wal)
	specRep := func(states []wcItemState) []any {
		out := make([]any, len(states))
		for i, st := range states {
			out[i] = st.specValue()
		}
		return out
	}

	h.observations = append(h.observations, wcObs{
		Action: action,
		State: map[string]any{
			"wal": wal,
			"appliedLSN": map[string]int{
				"L": int(h.leader.Stats().AppliedLSN),
				"F": int(h.follower.Stats().AppliedLSN),
			},
			"rep": map[string]any{
				"L": specRep(repL),
				"F": specRep(repF),
			},
			"coldCount": map[string]int{
				"L": coldL,
				"F": coldF,
			},
		},
	})
}

// hookClock wraps *sim.SimClock so a test can deterministically interleave
// concurrent WAL commits right between MutateItemByID's pre-stage GetItem()
// and t.clock.NowMS() (with zero Table locks taken!).
type hookClock struct {
	*sim.SimClock
	onNowMS func()
}

func (c *hookClock) NowMS() int64 {
	if c.onNowMS != nil {
		c.onNowMS()
	}
	return c.SimClock.NowMS()
}

// ============================================================================
// TestQueueWorkConservationConform checks leader and follower traces against
// QueueWorkConservation.tla.
// ============================================================================

func TestQueueWorkConservationConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	var baselineObs []wcObs

	// the baseline trace runs a leader and a follower Table over one WAL.  it
	// covers Enqueue, SpillHotToCold on one replica only, MutateItemByID
	// reschedule on a Hot leader and a Cold follower, Claim, Requeue, refill,
	// Ack, and MutateItemByID(Delete) on a Hot leader and a Cold follower.
	t.Run("tier_agnostic_replication_and_refill_baseline", func(t *testing.T) {
		h := newWCReplicaHarness(t, 8101, 0)
		defer h.close()

		h.observe(ctx, "") // Init

		// LSN 1: Enqueue item 1 on Leader (atMS=0, payload="v1").
		it1 := h.registerItem(1, "wc-item-1")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: it1.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue item 1: %v", err)
		}
		h.observe(ctx, "") // Enqueue(1) + ApplyNextWAL("L") via -hidden

		// Replicate LSN 1 to Follower.
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 1 for follower")
		}
		h.observe(ctx, "ApplyNextWAL")

		// Follower spills item 1 locally to Cold while Leader keeps it in Hot!
		h.spillReplicaToCold(ctx, "F", 0)
		h.observe(ctx, "SpillHotToCold")

		// LSN 2: Leader reschedules item 1 to L0 (specAt=2) with fresh snapshot.
		if err := h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: it1.hash,
			HasAtMS:    true,
			NewAtMS:    h.atMSForSpec(2),
		}); err != nil {
			t.Fatalf("MutateItemByID(item 1 -> L0): %v", err)
		}
		h.observe(ctx, "")

		// Replicate LSN 2 to Follower (Follower applies from Cold -> L0!
		// coldCount remains 1 as upper bound until TrimDeadCold / MaintainCold).
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 2 for follower")
		}
		h.observe(ctx, "ApplyNextWAL")
		h.maintainFollowerCold(ctx)
		h.observe(ctx, "TrimDeadCold")

		// LSN 3 enqueues item 2.
		it2 := h.registerItem(2, "wc-item-2")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it2.id,
			GroupID: it2.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue item 2: %v", err)
		}
		h.observe(ctx, "")

		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 3 for follower")
		}
		h.observe(ctx, "ApplyNextWAL")

		// LSN 4: Claim item 2.
		claimResp, err := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		})
		if err != nil || len(claimResp.Items) != 1 {
			t.Fatalf("ClaimBatch item 2: items=%d err=%v", len(claimResp.Items), err)
		}
		tok := claimResp.Items[0].LeaseToken
		h.observe(ctx, "")
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 4 for follower")
		}
		h.observe(ctx, "ApplyNextWAL")

		// LSN 5: Requeue item 2 with ReplacePayload("v2").
		if err := h.leader.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     it2.hash,
			LeaseToken:     tok,
			NewAtMS:        h.atMSForSpec(0),
			ReplacePayload: true,
			Payload:        wcPayloadForVer(2),
			ClientID:       "w1",
		}); err != nil {
			t.Fatalf("Requeue item 2: %v", err)
		}
		h.observe(ctx, "")
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 5 for follower")
		}
		h.observe(ctx, "ApplyNextWAL")

		// Follower spills item 2 to Cold, then refills it back to Hot.
		h.spillReplicaToCold(ctx, "F", 0)
		h.observe(ctx, "SpillHotToCold")

		if err := h.follower.refillPointerFromCold(ctx, h.ptr, 4, 1); err != nil {
			t.Fatalf("follower refillPointerFromCold: %v", err)
		}
		h.observe(ctx, "") // BeginRefill + FinishRefill via -hidden

		// LSN 6 and 7 claim and ack item 2.  the follower has item 2 in Hot
		// after the refill.
		claimResp, err = h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		})
		if err != nil || len(claimResp.Items) != 1 || claimResp.Items[0].ItemIDHash != it2.hash {
			t.Fatalf("ClaimBatch item 2 again: items=%+v err=%v", claimResp.Items, err)
		}
		h.observe(ctx, "")
		if err := h.leader.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: it2.hash,
			LeaseToken: claimResp.Items[0].LeaseToken,
			ClientID:   "w1",
		}); err != nil {
			t.Fatalf("AckLease item 2: %v", err)
		}
		h.observe(ctx, "")
		h.replicateAllToFollower(ctx)

		// LSN 8 and 9 enqueue item 3 and delete it.  the follower spills item 3
		// first, so the leader deletes from Hot and the follower from Cold.
		it3 := h.registerItem(3, "wc-item-3")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it3.id,
			GroupID: it3.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue item 3: %v", err)
		}
		h.observe(ctx, "")
		h.replicateAllToFollower(ctx)
		h.spillReplicaToCold(ctx, "F", 0)
		h.observe(ctx, "SpillHotToCold")
		if err := h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: it3.hash,
			Delete:     true,
		}); err != nil {
			t.Fatalf("MutateItemByID(Delete) item 3: %v", err)
		}
		h.observe(ctx, "")
		h.replicateAllToFollower(ctx)
		h.maintainFollowerCold(ctx)
		h.observe(ctx, "TrimDeadCold")

		baselineObs = h.observations
		requireQueueWorkConservationConform(t, everystateBin, t.Name(), h.observations)
	})

	// Negative Controls: mutate the valid trace to inject each failure mode
	// and assert everystate conform REJECTS every single one!
	t.Run("negative_controls", func(t *testing.T) {
		if len(baselineObs) < 5 {
			t.Fatalf("expected baseline trace to be recorded, got %d obs", len(baselineObs))
		}
		cloneObs := func(src []wcObs) []wcObs {
			raw, err := json.Marshal(src)
			if err != nil {
				t.Fatalf("marshal clone: %v", err)
			}
			var out []wcObs
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatalf("unmarshal clone: %v", err)
			}
			return out
		}
		assertRejected := func(t *testing.T, name string, mutated []wcObs) {
			t.Helper()
			tracePath := writeQueueTrace(t, name, mutated)
			out, err := runQueueConform(t, everystateBin, "QueueWorkConservation.tla", "QueueWorkConservation_Conformance.cfg", tracePath, wcConformHiddenSteps)
			if err == nil {
				t.Fatalf("expected everystate conform to REJECT %s, but it succeeded:\n%s", name, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 12 && exitErr.ExitCode() != 20) {
				t.Fatalf("expected exit 12 or 20 for %s, got err=%v:\n%s", name, err, out)
			}
		}

		t.Run("replica_divergence_payload_ver", func(t *testing.T) {
			mut := cloneObs(baselineObs[:5])
			rep := mut[4].State["rep"].(map[string]any)
			repF := rep["F"].([]any)
			item1 := repF[0].(map[string]any)
			item1["payloadVer"] = 0
			mut[4].Action = ""
			assertRejected(t, "wc_mut_replica_divergence", mut)
		})

		t.Run("invalid_arena_handle_on_live_item", func(t *testing.T) {
			mut := cloneObs(baselineObs[:3])
			rep := mut[2].State["rep"].(map[string]any)
			repL := rep["L"].([]any)
			item1 := repL[0].(map[string]any)
			item1["arenaHandle"] = "Invalid"
			mut[2].Action = ""
			assertRejected(t, "wc_mut_invalid_arena_handle", mut)
		})

		t.Run("orphaned_hot_item_not_in_tracker", func(t *testing.T) {
			mut := cloneObs(baselineObs[:3])
			rep := mut[2].State["rep"].(map[string]any)
			repL := rep["L"].([]any)
			item1 := repL[0].(map[string]any)
			item1["inTracker"] = false
			mut[2].Action = ""
			assertRejected(t, "wc_mut_orphaned_hot", mut)
		})
	})

	// a Claim and a Requeue commit on the leader between the GetItem and the
	// WAL stage of MutateItemByID.  the first Mutate record carries a stale
	// ExpectedMutLSN, so both replicas must reject it, and MutateItemByID
	// stages a second record from a fresh GetItem.  the follower applies the
	// records with the item in Cold, the leader with the item in Hot.
	t.Run("hot_leader_vs_cold_follower_stale_mutate_snapshot", func(t *testing.T) {
		h := newWCReplicaHarness(t, 9101, 0)
		defer h.close()

		h.observe(ctx, "") // Init
		it1 := h.registerItem(1, "stale-item")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: it1.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		h.observe(ctx, "")

		var interleaved atomic.Bool
		h.leaderClk.onNowMS = func() {
			if !interleaved.CompareAndSwap(false, true) {
				return
			}
			h.leaderClk.onNowMS = nil
			cl, cErr := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    h.ptr,
				MaxItems:   1,
				LeaseTTLMS: 5000,
				ClientID:   "w1",
			})
			if cErr != nil || len(cl.Items) != 1 {
				t.Errorf("interleaved ClaimBatch: items=%d err=%v", len(cl.Items), cErr)
				return
			}
			h.observe(ctx, "")
			if rErr := h.leader.Requeue(ctx, queue.RequeueReq{
				ItemIDHash:     it1.hash,
				LeaseToken:     cl.Items[0].LeaseToken,
				NewAtMS:        h.atMSForSpec(0),
				ReplacePayload: true,
				Payload:        wcPayloadForVer(2),
				ClientID:       "w1",
			}); rErr != nil {
				t.Errorf("interleaved Requeue: %v", rErr)
				return
			}
			h.observe(ctx, "")
		}

		mutErr := h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: it1.hash,
			HasAtMS:    true,
			NewAtMS:    h.atMSForSpec(2),
		})
		h.leaderClk.onNowMS = nil
		if !interleaved.Load() {
			t.Fatal("expected Claim+Requeue interleave hook to fire")
		}
		if mutErr != nil {
			t.Fatalf("MutateItemByID: %v", mutErr)
		}
		h.observe(ctx, "")

		// the follower applies Enqueue, Claim, and Requeue, spills the item to
		// Cold, and then applies both Mutate records.
		for i := 0; i < 3; i++ {
			if _, ok := h.replicateNextToFollower(ctx); !ok {
				t.Fatalf("expected WAL record %d for follower", i+1)
			}
			h.observe(ctx, "ApplyNextWAL")
		}
		h.spillReplicaToCold(ctx, "F", 0)
		if st := h.follower.Stats(); st.ColdItemCount != 1 || st.HotItemCount != 0 {
			t.Fatalf("expected follower item in Cold, got %+v", st)
		}
		h.observe(ctx, "SpillHotToCold")
		h.replicateAllToFollower(ctx)
		h.maintainFollowerCold(ctx)
		h.observe(ctx, "TrimDeadCold")

		requireQueueWorkConservationConform(t, everystateBin, t.Name(), h.observations)

		lItem, err := h.leader.GetItem(ctx, it1.hash)
		if err != nil {
			t.Fatalf("leader.GetItem: %v", err)
		}
		fItem, err := h.follower.GetItem(ctx, it1.hash)
		if err != nil {
			t.Fatalf("follower.GetItem: %v", err)
		}
		if string(lItem.Payload) != string(fItem.Payload) || lItem.Attempt != fItem.Attempt || lItem.AtMS != fItem.AtMS {
			t.Fatalf("InvReplicaLogicalEquivalence violated: leader={payload=%q attempt=%d atMS=%d} follower={payload=%q attempt=%d atMS=%d}",
				string(lItem.Payload), lItem.Attempt, lItem.AtMS,
				string(fItem.Payload), fItem.Attempt, fItem.AtMS)
		}
		if string(fItem.Payload) != "v2" || fItem.Attempt != 1 {
			t.Fatalf("stale snapshot rolled back the Requeue: got payload=%q attempt=%d, want payload=\"v2\" attempt=1",
				string(fItem.Payload), fItem.Attempt)
		}
	})

	// ========================================================================
	// MutateItemByID(Delete) on a leader with the item in Hot and a follower
	// with the item in Cold gives the same tombstone and the same result for a
	// second Enqueue of the same ItemID.
	// ========================================================================
	t.Run("mutate_delete_hot_vs_cold_tombstone_divergence", func(t *testing.T) {
		h := newWCReplicaHarness(t, 8202, 0)
		defer h.close()

		it1 := h.registerItem(1, "delete-item")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: it1.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 1 for follower")
		}

		// Follower spills item 1 to Cold while Leader keeps it in Hot!
		h.spillReplicaToCold(ctx, "F", 0)

		// Delete item 1 via MutateItemByID(Delete: true) and replicate to Follower.
		if err := h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: it1.hash,
			Delete:     true,
		}); err != nil {
			t.Fatalf("MutateItemByID(Delete): %v", err)
		}
		if _, ok := h.replicateNextToFollower(ctx); !ok {
			t.Fatal("expected LSN 2 for follower")
		}

		// Check InvReplicaLogicalEquivalence on tombstone state!
		h.leader.trackerMu.Lock()
		_, lTomb := h.leader.tombstones.IsItemCanceled(it1.hash)
		h.leader.trackerMu.Unlock()

		h.follower.trackerMu.Lock()
		_, fTomb := h.follower.tombstones.IsItemCanceled(it1.hash)
		h.follower.trackerMu.Unlock()

		if lTomb != fTomb {
			t.Fatalf("InvReplicaLogicalEquivalence violated: Hot leader tombstoned=%v != Cold follower tombstoned=%v after MutateItemByID(Delete)",
				lTomb, fTomb)
		}

		// Re-enqueue the exact same ItemID on Leader and replicate to Follower:
		// BOTH replicas MUST produce the exact same liveness outcome!
		_, lReenqErr := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: makeGroupIDWithTS(h.clk.NowMS(), 99),
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(2),
		})
		if lReenqErr == nil {
			if _, ok := h.replicateNextToFollower(ctx); !ok {
				t.Fatal("expected re-enqueue LSN for follower")
			}
			_, lGetErr := h.leader.GetItem(ctx, it1.hash)
			_, fGetErr := h.follower.GetItem(ctx, it1.hash)
			if (lGetErr == nil) != (fGetErr == nil) {
				t.Fatalf("InvReplicaLogicalEquivalence violated on re-enqueue after MutateDelete: leader GetItem err=%v, follower GetItem err=%v",
					lGetErr, fGetErr)
			}
		}
	})

	// ========================================================================
	// MutateItemByID (Delete and HasAtMS) that runs at the same time as
	// refillPointerFromCold does not bring back deleted items, does not
	// decrement coldCount twice, and does not lose committed mutations.
	// ========================================================================
	t.Run("concurrent_refill_vs_mutate_delete_and_reschedule", func(t *testing.T) {
		// a MutateItemByID runs at queue.pop.after_detach, after the refill took
		// the item out of Cold and before it inserts the item into Hot.  the
		// trace records the item in transit, the mutation, and the end of the
		// refill on the leader, then the follower applies the same WAL.
		for _, tc := range []struct {
			name string
			req  func(hash queue.ItemKey) queue.MutateItemByIDReq
		}{
			{
				name: "delete",
				req: func(hash queue.ItemKey) queue.MutateItemByIDReq {
					return queue.MutateItemByIDReq{
						ItemIDHash: hash,
						Delete:     true,
					}
				},
			},
			{
				name: "reschedule",
				req: func(hash queue.ItemKey) queue.MutateItemByIDReq {
					return queue.MutateItemByIDReq{
						ItemIDHash: hash,
						HasAtMS:    true,
						NewAtMS:    time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli() + L0ImmediateHorizonMS + wcTickMS,
					}
				},
			},
		} {
			t.Run("trace_refill_vs_mutate_"+tc.name, func(t *testing.T) {
				h := newWCReplicaHarness(t, 8350, 0)
				defer h.close()

				h.observe(ctx, "") // Init
				it1 := h.registerItem(1, "refill-trace-item")
				if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
					Pointer: h.ptr,
					ItemID:  it1.id,
					GroupID: it1.gid,
					AtMS:    h.atMSForSpec(0),
					Payload: wcPayloadForVer(1),
				}); err != nil {
					t.Fatalf("Enqueue: %v", err)
				}
				h.observe(ctx, "")
				h.spillReplicaToCold(ctx, "L", 0)
				h.observe(ctx, "SpillHotToCold")

				var hookFired atomic.Bool
				var mutErr error
				sim.SetPointHook(func(point string) {
					if point != "queue.pop.after_detach" || !hookFired.CompareAndSwap(false, true) {
						return
					}
					h.observe(ctx, "BeginRefill")
					mutErr = h.leader.MutateItemByID(ctx, tc.req(it1.hash))
					h.observe(ctx, "")
				})
				err := h.leader.refillPointerFromCold(ctx, h.ptr, 4, 1)
				sim.SetPointHook(nil)
				if err != nil {
					t.Fatalf("refillPointerFromCold: %v", err)
				}
				if !hookFired.Load() {
					t.Fatal("expected queue.pop.after_detach hook to fire")
				}
				if mutErr != nil {
					t.Fatalf("MutateItemByID during refill: %v", mutErr)
				}
				h.observe(ctx, "FinishRefill")
				h.replicateAllToFollower(ctx)

				requireQueueWorkConservationConform(t, everystateBin, t.Name(), h.observations)
			})
		}

		t.Run("refill_vs_mutate_delete_no_resurrection_or_coldcount_drift", func(t *testing.T) {
			const batchN = 64
			// Large payload widens the off-trackerMu AllocPackedItemRespectingReserved
			// window inside insertBatch where concurrent MutateDelete can remove an
			// item from tracker before insertBatch inserts it into HeadWindow!
			bigPayload := make([]byte, 64<<10)
			for i := range bigPayload {
				bigPayload[i] = byte(i)
			}
			for iter := 0; iter < 15; iter++ {
				h := newWCReplicaHarness(t, uint64(8300+iter), 0)
				hashes := make([]queue.ItemKey, batchN)
				for i := 0; i < batchN; i++ {
					resp, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
						Pointer: h.ptr,
						ItemID:  []byte(fmt.Sprintf("remove-%d-%d", iter, i)),
						GroupID: makeGroupIDWithTS(h.clk.NowMS(), uint64(i+1)),
						AtMS:    h.atMSForSpec(0),
						Payload: bigPayload,
					})
					if err != nil {
						h.close()
						t.Fatalf("Enqueue %d: %v", i, err)
					}
					hashes[i] = resp.ItemIDHash
				}
				h.spillReplicaToCold(ctx, "L", 0)

				// Start concurrent MutateItemByID(Delete) goroutines synchronized
				// at queue.pop.after_detach so Deletes race right inside insertBatch!
				var wg sync.WaitGroup
				startCh := make(chan struct{})
				const workers = 8
				readyCh := make(chan struct{}, workers)
				for w := 0; w < workers; w++ {
					workerID := w
					wg.Add(1)
					go func() {
						defer wg.Done()
						readyCh <- struct{}{}
						<-startCh
						for i := workerID; i < len(hashes); i += workers {
							_ = h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash: hashes[i],
								Delete:     true,
							})
						}
					}()
				}
				for w := 0; w < workers; w++ {
					<-readyCh
				}

				var hookFired atomic.Bool
				sim.SetPointHook(func(point string) {
					if point == "queue.pop.after_detach" && hookFired.CompareAndSwap(false, true) {
						close(startCh)
					}
				})
				err := h.leader.refillPointerFromCold(ctx, h.ptr, batchN, batchN)
				sim.SetPointHook(nil)
				if !hookFired.Load() {
					close(startCh)
				}
				wg.Wait()
				if err != nil {
					h.close()
					t.Fatalf("iter %d refillPointerFromCold: %v", iter, err)
				}
				if _, mErr := h.leader.MaintainCold(ctx, h.clk.NowMS(), 0, 0); mErr != nil {
					h.close()
					t.Fatalf("iter %d MaintainCold: %v", iter, mErr)
				}

				// Verify InvNoSkippedOrOrphanedWork: every deleted item MUST be
				// absent from HeadWindow, and Hot/Cold/Backlog counters MUST be 0!
				st := h.leader.Stats()
				stripe := h.leader.stripeOf(h.ptr)
				stripe.mu.Lock()
				var hwLen int
				var ptrCold int64
				if ps := stripe.ptrs[h.ptr]; ps != nil {
					hwLen = ps.hw.Len()
					ptrCold = ps.coldCount
				}
				stripe.mu.Unlock()
				h.close()

				if hwLen != 0 || st.HotItemCount != 0 || st.ColdItemCount != 0 || ptrCold != 0 || st.BacklogSize != 0 {
					t.Fatalf("InvNoSkippedOrOrphanedWork violated on iter %d: deleted items resurrected or coldCount drifted! hwLen=%d ptrCold=%d stats=%+v",
						iter, hwLen, ptrCold, st)
				}
			}
		})

		t.Run("refill_vs_mutate_reschedule_no_dropped_mutation", func(t *testing.T) {
			const batchN = 256
			newAtMS := time.Date(2026, 6, 1, 0, 5, 0, 0, time.UTC).UnixMilli()
			for iter := 0; iter < 15; iter++ {
				h := newWCReplicaHarness(t, uint64(8400+iter), 0)
				hashes := make([]queue.ItemKey, batchN)
				for i := 0; i < batchN; i++ {
					resp, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
						Pointer: h.ptr,
						ItemID:  []byte(fmt.Sprintf("reschedule-%d-%d", iter, i)),
						GroupID: makeGroupIDWithTS(h.clk.NowMS(), uint64(i+1)),
						AtMS:    h.atMSForSpec(0),
						Payload: wcPayloadForVer(1),
					})
					if err != nil {
						h.close()
						t.Fatalf("Enqueue %d: %v", i, err)
					}
					hashes[i] = resp.ItemIDHash
				}
				h.spillReplicaToCold(ctx, "L", 0)

				var wg sync.WaitGroup
				var mutErrs sync.Map
				startCh := make(chan struct{})
				readyCh := make(chan struct{}, 2)
				for w := 0; w < 2; w++ {
					workerID := w
					wg.Add(1)
					go func() {
						defer wg.Done()
						readyCh <- struct{}{}
						<-startCh
						for i := workerID; i < len(hashes); i += 2 {
							if mErr := h.leader.MutateItemByID(ctx, queue.MutateItemByIDReq{
								ItemIDHash: hashes[i],
								HasAtMS:    true,
								NewAtMS:    newAtMS,
							}); mErr != nil {
								mutErrs.Store(i, mErr)
							}
						}
					}()
				}
				<-readyCh
				<-readyCh

				var hookFired atomic.Bool
				sim.SetPointHook(func(point string) {
					if point == "queue.pop.after_detach" && hookFired.CompareAndSwap(false, true) {
						close(startCh)
						time.Sleep(100 * time.Microsecond)
					}
				})
				err := h.leader.refillPointerFromCold(ctx, h.ptr, batchN, batchN)
				sim.SetPointHook(nil)
				if !hookFired.Load() {
					close(startCh)
				}
				wg.Wait()
				if err != nil {
					h.close()
					t.Fatalf("iter %d refillPointerFromCold: %v", iter, err)
				}
				if _, mErr := h.leader.MaintainCold(ctx, h.clk.NowMS(), 0, 0); mErr != nil {
					h.close()
					t.Fatalf("iter %d MaintainCold: %v", iter, mErr)
				}

				// EVERY item was live and mutated to newAtMS: ZERO mutations may fail
				// with ErrNotFound or be silently dropped!
				for idx, idh := range hashes {
					if v, hadErr := mutErrs.Load(idx); hadErr {
						h.close()
						t.Fatalf("InvNoDroppedWork violated on iter %d item %d: MutateItemByID failed during refill with err=%v", iter, idx, v)
					}
					got, gErr := h.leader.GetItem(ctx, idh)
					if gErr != nil {
						h.close()
						t.Fatalf("InvNoDroppedWork violated on iter %d item %d: GetItem err=%v", iter, idx, gErr)
					}
					if got.AtMS != newAtMS {
						h.close()
						t.Fatalf("InvNoDroppedWork violated on iter %d item %d: committed reschedule dropped! got AtMS=%d want %d", iter, idx, got.AtMS, newAtMS)
					}
				}
				h.close()
			}
		})
	})

	// ========================================================================
	// ClaimBatch returns no items for a pointer under a paused scope.
	// ========================================================================
	t.Run("pause_scope_forbids_claim_batch", func(t *testing.T) {
		h := newWCReplicaHarness(t, 8504, 0)
		defer h.close()

		it1 := h.registerItem(1, "paused-item")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: it1.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := h.leader.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: h.ptr.Scope.L4,
		}); err != nil {
			t.Fatalf("PauseScope: %v", err)
		}
		resp, err := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		})
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if len(resp.Items) != 0 {
			t.Fatalf("InvPausedScopeNeverClaimed violated: ClaimBatch returned %d item(s) under paused L4 scope!", len(resp.Items))
		}
	})

	// ========================================================================
	// ReplacePayload with a full arena (small MaxHotDRAMBytes) does not write
	// InvalidArenaHandle into a live item and does not stop the commit drain.
	// ========================================================================
	t.Run("replace_payload_tight_arena_preserves_live_handle", func(t *testing.T) {
		// MaxHotDRAMBytes = 1 Class-0 chunk so item 2 fills 100% of the arena.
		oneChunkBytes := int64(arenaClassSizes[0])
		h := newWCReplicaHarness(t, 8605, oneChunkBytes)
		defer h.close()

		// Enqueue item 1 (fills 100% of arena), spill to Cold, enqueue item 2
		// (fills 100% of arena so AllocatedBytes == maxBytes).
		it1 := h.registerItem(1, "replace-cold")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it1.id,
			GroupID: it1.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: wcPayloadForVer(1),
		}); err != nil {
			t.Fatalf("Enqueue item 1: %v", err)
		}
		h.spillReplicaToCold(ctx, "L", 0)

		it2 := h.registerItem(2, "replace-hot")
		if _, err := h.leader.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  it2.id,
			GroupID: it2.gid,
			AtMS:    h.atMSForSpec(0),
			Payload: []byte("initial-payload-v1"),
		}); err != nil {
			t.Fatalf("Enqueue item 2: %v", err)
		}
		if avail := h.leader.arena.AvailableBytes(); avail != 0 {
			t.Fatalf("expected 100%% full 1-chunk arena before Requeue(ReplacePayload), avail=%d", avail)
		}

		// Spawn concurrent arena contenders (modeling concurrent cold refills
		// calling AllocPackedItemRespectingReserved) that steal the freed chunk
		// if replaceArenaPayloadLocked frees oldHandle before allocating!
		stop := make(chan struct{})
		const thieves = 4
		ready := make(chan struct{}, thieves)
		var thiefWG sync.WaitGroup
		for w := 0; w < thieves; w++ {
			thiefWG.Add(1)
			go func() {
				defer thiefWG.Done()
				ready <- struct{}{}
				for {
					select {
					case <-stop:
						return
					default:
						if ah, _, aErr := h.leader.arena.AllocPackedItemRespectingReserved([]byte("thief"), nil, []byte("x")); aErr == nil {
							// Wait briefly so rollback alloc also loses the chunk, then free.
							time.Sleep(100 * time.Microsecond)
							_ = h.leader.arena.Free(ah)
						}
					}
				}
			}()
		}
		for w := 0; w < thieves; w++ {
			<-ready
		}

		var replaceErr error
		for i := 0; i < 500; i++ {
			cl, cErr := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    h.ptr,
				MaxItems:   1,
				LeaseTTLMS: 5000,
				ClientID:   "w1",
			})
			if cErr != nil || len(cl.Items) != 1 {
				replaceErr = fmt.Errorf("iter %d ClaimBatch: items=%d err=%v", i, len(cl.Items), cErr)
				break
			}
			err := h.leader.Requeue(ctx, queue.RequeueReq{
				ItemIDHash:     it2.hash,
				LeaseToken:     cl.Items[0].LeaseToken,
				NewAtMS:        h.atMSForSpec(0),
				ReplacePayload: true,
				Payload:        []byte(fmt.Sprintf("replaced-payload-%04d", i)),
				ClientID:       "w1",
			})
			if err != nil {
				replaceErr = err
				break
			}
		}
		close(stop)
		thiefWG.Wait()

		if replaceErr != nil {
			t.Fatalf("tight-arena Requeue(ReplacePayload) failed: %v (lastApplyErr=%v)", replaceErr, h.leader.LastApplyError())
		}

		// Also verify oversized ReplacePayload (> maxBytes) fails with ErrArenaFull
		// while preserving the live InProg item's original valid ArenaHandle!
		clOver, cErr := h.leader.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    h.ptr,
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		})
		if cErr != nil || len(clOver.Items) != 1 {
			t.Fatalf("oversized ClaimBatch: items=%d err=%v", len(clOver.Items), cErr)
		}
		oversized := make([]byte, 8<<10)
		if err := h.leader.Requeue(ctx, queue.RequeueReq{
			ItemIDHash:     it2.hash,
			LeaseToken:     clOver.Items[0].LeaseToken,
			NewAtMS:        h.atMSForSpec(0),
			ReplacePayload: true,
			Payload:        oversized,
			ClientID:       "w1",
		}); !errors.Is(err, queue.ErrArenaFull) {
			t.Fatalf("expected ErrArenaFull on oversized ReplacePayload, got %v", err)
		}
		gotInProg, gErr := h.leader.GetItem(ctx, it2.hash)
		if gErr != nil || !gotInProg.InProgress || string(gotInProg.Payload) != "replaced-payload-0499" {
			t.Fatalf("InvLiveArenaHandleValid violated after ErrArenaFull: item=%+v err=%v", gotInProg, gErr)
		}
		// Return item 2 cleanly to HeadWindow.
		if err := h.leader.Requeue(ctx, queue.RequeueReq{
			ItemIDHash: it2.hash,
			LeaseToken: clOver.Items[0].LeaseToken,
			NewAtMS:    h.atMSForSpec(0),
			ClientID:   "w1",
		}); err != nil {
			t.Fatalf("return item 2 to HeadWindow: %v", err)
		}

		// Check InvLiveArenaHandleValid: item 2 MUST still have a valid readable
		// ArenaHandle, and Table.LastApplyError() MUST be nil!
		stripe := h.leader.stripeOf(h.ptr)
		stripe.mu.Lock()
		var liveHandle ArenaHandle
		var foundHot bool
		if ps := stripe.ptrs[h.ptr]; ps != nil {
			if e, ok := ps.hw.GetByID(it2.hash); ok {
				liveHandle = e.ArenaHandle
				foundHot = true
			}
		}
		stripe.mu.Unlock()

		if !foundHot {
			t.Fatalf("live item 2 disappeared from HeadWindow (replaceErr=%v)", replaceErr)
		}
		if liveHandle == InvalidArenaHandle {
			t.Fatalf("InvLiveArenaHandleValid violated: ReplacePayload wrote InvalidArenaHandle into live HeadWindow entry! (replaceErr=%v, lastApplyErr=%v)",
				replaceErr, h.leader.LastApplyError())
		}
		if _, err := h.leader.GetItem(ctx, it2.hash); err != nil {
			t.Fatalf("InvLiveArenaHandleValid violated: live item 2 payload unreadable via GetItem: %v (replaceErr=%v, lastApplyErr=%v)",
				err, replaceErr, h.leader.LastApplyError())
		}
		if applyErr := h.leader.LastApplyError(); applyErr != nil {
			t.Fatalf("commit drain poisoned: LastApplyError=%v (replaceErr=%v)", applyErr, replaceErr)
		}
	})
}
