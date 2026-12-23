package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type coreSpecObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func findCoreSpecEverystate(t testing.TB) string {
	t.Helper()
	if p, err := exec.LookPath("everystate"); err == nil && p != "" {
		return p
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if _, err := os.Stat(brewPath); err == nil {
		return brewPath
	}
	if os.Getenv("CI") != "" || os.Getenv("REQUIRE_EVERYSTATE") != "" {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set)")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set REQUIRE_EVERYSTATE=1")
	return ""
}

func coreSpecDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "spec")
}

func writeCoreSpecTrace(t testing.TB, name string, obs []coreSpecObs) string {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatalf("marshal trace obs (%s): %v", name, err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	p := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write trace (%s): %v", name, err)
	}
	return p
}

// runCoreSpecConform invokes everystate conform with ZERO -stutter and explicit
// -hidden budget matching the spec's internal action granularity.
func runCoreSpecConform(t testing.TB, bin, specFile, cfgFile, tracePath string, hidden int) (string, error) {
	t.Helper()
	specDir := coreSpecDir(t)
	cmd := exec.Command(
		bin,
		"conform",
		"-hidden", strconv.Itoa(hidden),
		"-limit", "250000",
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, specFile),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireCoreSpecConform(t *testing.T, bin, name, specFile, cfgFile string, hidden int, obs []coreSpecObs) {
	t.Helper()
	tracePath := writeCoreSpecTrace(t, name, obs)
	out, err := runCoreSpecConform(t, bin, specFile, cfgFile, tracePath, hidden)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (-hidden %d, zero -stutter) failed for %s (%v):\n%s\ntrace:\n%s",
			hidden, name, err, out, string(raw))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d observations, -hidden %d, zero -stutter): %s", name, len(obs), hidden, summary)
}

// CommitLeaseAtomicity.tla conformance harness (-hidden 0, zero -stutter).

const v2CLAMaxArena = 2

type v2CLAHarness struct {
	t   *testing.T
	ctx context.Context
	clk *sim.SimClock
	rep *testReplica
	ptr queue.PointerKey
	gid [16]byte

	pID, s1ID, s2ID       []byte
	pHash, s1Hash, s2Hash queue.ItemKey
	otherHashes           []queue.ItemKey

	pToken        int
	pRealToken    queue.LogicalLeaseToken
	staged        string
	stagedToken   int
	s2PreEnqueued bool
	obs           []coreSpecObs
}

func newV2CLAHarness(t *testing.T, seed int64) *v2CLAHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rep := newTestReplica(t, seed, clk, 61, 1, RolePrimary, func(c *Config) {
		c.DefaultLeaseTTLMS = 1000
	})
	ptr := makePtr(8, 1, 8001)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	pID := []byte("v2-cla-parent-P")
	s1ID := []byte("v2-cla-succ-S1")
	s2ID := []byte("v2-cla-succ-S2")

	if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  pID,
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("p-payload"),
	}); err != nil {
		t.Fatalf("Enqueue P: %v", err)
	}
	clm, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 1000,
		ClientID:   "w1",
	})
	if err != nil || len(clm.Items) != 1 {
		t.Fatalf("Claim P: %+v err=%v", clm, err)
	}

	return &v2CLAHarness{
		t:          t,
		ctx:        ctx,
		clk:        clk,
		rep:        rep,
		ptr:        ptr,
		gid:        gid,
		pID:        pID,
		s1ID:       s1ID,
		s2ID:       s2ID,
		pHash:      queue.HashItemID(pID),
		s1Hash:     queue.HashItemID(s1ID),
		s2Hash:     queue.HashItemID(s2ID),
		pToken:     1,
		pRealToken: clm.Items[0].Token,
		staged:     "none",
	}
}

func (h *v2CLAHarness) isQueuedHot(key queue.ItemKey) bool {
	st := &h.rep.part.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	defer st.mu.Unlock()
	dh, _, ok := st.store.LookupByPointer(h.ptr)
	if !ok {
		return false
	}
	found, _ := st.store.HasID(dh, key)
	return found
}

func (h *v2CLAHarness) commitLeaseOps(tok queue.LogicalLeaseToken) []WALOp {
	now := h.clk.NowMS()
	return []WALOp{{
		Kind:     OpCommitLease,
		NowMS:    now,
		Pointer:  h.ptr,
		ItemKey:  h.pHash,
		GroupID:  h.gid,
		HasToken: true,
		Token:    tok,
		ClientID: "w-commit",
		Items: []WALOp{
			{
				Kind:    OpEnqueue,
				NowMS:   now,
				Pointer: h.ptr,
				ItemID:  h.s1ID,
				ItemKey: h.s1Hash,
				GroupID: h.gid,
				AtMS:    now,
				Payload: []byte("s1-payload"),
			},
			{
				Kind:    OpEnqueue,
				NowMS:   now,
				Pointer: h.ptr,
				ItemID:  h.s2ID,
				ItemKey: h.s2Hash,
				GroupID: h.gid,
				AtMS:    now,
				Payload: []byte("s2-payload"),
			},
		},
	}}
}

func (h *v2CLAHarness) observe(action string) {
	h.t.Helper()
	_, pInProg := h.rep.part.GetInProg(h.pHash)
	pQueued := h.isQueuedHot(h.pHash)
	s1Queued := h.isQueuedHot(h.s1Hash)
	s2Queued := h.isQueuedHot(h.s2Hash)
	s1Canceled := h.rep.part.tracker.hasItemCancel(h.s1Hash)
	s2Canceled := h.rep.part.tracker.hasItemCancel(h.s2Hash)

	arenaUsedOther := 0
	for _, oh := range h.otherHashes {
		if h.isQueuedHot(oh) {
			arenaUsedOther++
		}
	}

	pState := "done"
	switch {
	case pInProg:
		pState = "inprog"
	case pQueued:
		pState = "requeued"
	}

	s1State := "none"
	switch {
	case s1Canceled:
		s1State = "canceled"
	case s1Queued:
		s1State = "queued"
	}

	s2State := "none"
	switch {
	case s2Queued:
		if h.s2PreEnqueued {
			s2State = "duplicate"
		} else {
			s2State = "queued"
		}
	case s2Canceled:
		s2State = "canceled"
	}

	// Derive arenaFree directly from real Arena.Stats().LiveItems so any leaked
	// Arena slot on an aborted CommitLease immediately violates ExactArenaAccounting.
	pSlots := 1
	if pState == "done" {
		pSlots = 0
	}
	dupS2Slots := 0
	if s2State == "duplicate" {
		dupS2Slots = 1
	}
	liveItems := int(h.rep.part.Arena().Stats().LiveItems)
	arenaFree := v2CLAMaxArena - (liveItems - pSlots - dupS2Slots)

	h.obs = append(h.obs, coreSpecObs{
		Action: action,
		State: map[string]any{
			"pState":         pState,
			"pToken":         h.pToken,
			"s1State":        s1State,
			"s2State":        s2State,
			"arenaFree":      arenaFree,
			"arenaUsedOther": arenaUsedOther,
			"staged":         h.staged,
			"stagedToken":    h.stagedToken,
			"pAckedByCommit": pState == "done",
			"s1ByCommit":     s1State == "queued",
			"s2ByCommit":     s2State == "queued",
		},
	})
}

// QueueSemantics.tla conformance harness (-hidden 4, zero -stutter).

const (
	v2QSMaxItems   = 6
	v2QSTickMS     = int64(1000)
	v2QSProvTTLMS  = 1 * v2QSTickMS
	v2QSLeaseTTLMS = 2 * v2QSTickMS
	v2QSMaxParkMS  = 2 * v2QSTickMS
)

type v2QSSpecItem struct {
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

type v2QSSpecExec struct {
	Item   int  `json:"item"`
	Token  int  `json:"token"`
	Paused bool `json:"paused"`
}

type v2QSTrackedItem struct {
	id                 []byte
	hash               queue.ItemKey
	gid                [16]byte
	atTick             int
	enqSeq             uint64
	confirmedClaims    int
	confirmedScavenges int
}

type v2QSHarness struct {
	t          *testing.T
	ctx        context.Context
	sequential bool
	baseMS     int64
	clk        *sim.SimClock
	rep        *testReplica
	ptr        queue.PointerKey
	items      [v2QSMaxItems]*v2QSTrackedItem
	enqCount   int
	execs      map[string]v2QSSpecExec
	parkStart  int

	staleMutated            bool
	renewedLeaseEvicted     bool
	claimedWhileParked      bool
	prematureUnparkOccurred bool
	pendingUnpark           bool
	claimedWhilePaused      bool
	dupEnqSucceeded         bool

	goTokToSpec     map[uint64]int
	nextSpecTok     int
	term            int
	termBaseSpecTok int
	obs             []coreSpecObs
}

func newV2QSHarness(t *testing.T, seed int64, sequential bool) *v2QSHarness {
	t.Helper()
	baseTime := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	rep := newTestReplica(t, seed, clk, 62, 1, RolePrimary, func(c *Config) {
		c.MaxParkTTLMS = v2QSMaxParkMS
		c.DefaultProvisionalTTLMS = v2QSProvTTLMS
		c.DefaultLeaseTTLMS = v2QSLeaseTTLMS
		c.HotHeadMaxItems = 4
	})
	return &v2QSHarness{
		t:               t,
		ctx:             context.Background(),
		sequential:      sequential,
		baseMS:          baseTime.UnixMilli(),
		clk:             clk,
		rep:             rep,
		ptr:             makePtr(2, 1, 2002),
		execs:           map[string]v2QSSpecExec{"e1": {Item: 0, Token: 0}, "e2": {Item: 0, Token: 0}},
		goTokToSpec:     make(map[uint64]int),
		nextSpecTok:     1,
		term:            1,
		termBaseSpecTok: 1,
	}
}

func (h *v2QSHarness) nowTick() int {
	return int((h.clk.NowMS() - h.baseMS) / v2QSTickMS)
}

func (h *v2QSHarness) toTick(ms int64) int {
	if ms <= 0 {
		return 0
	}
	return int((ms - h.baseMS) / v2QSTickMS)
}

func (h *v2QSHarness) mapToken(tok queue.LogicalLeaseToken) int {
	h.t.Helper()
	raw := tok.Token
	if raw == 0 {
		return 0
	}
	if spec, ok := h.goTokToSpec[raw]; ok {
		return spec
	}
	var spec int
	if queue.IsLocalVolatileToken(raw) {
		localSeq := h.nextSpecTok - h.termBaseSpecTok + 1
		// Matches QueueSemantics.tla AllocVolatileToken with MaxToken=10 (base=11).
		spec = h.term*11 + localSeq
	} else {
		spec = h.nextSpecTok
	}
	h.nextSpecTok++
	h.goTokToSpec[raw] = spec
	return spec
}

func (h *v2QSHarness) enqueue(atTick int) int {
	h.t.Helper()
	h.enqCount++
	idx := h.enqCount
	id := []byte(fmt.Sprintf("v2-sem-item-%d", idx))
	gid := makeGroupID(h.clk.NowMS(), uint64(idx))
	var ptrFlags uint16
	if h.sequential {
		ptrFlags = queue.PointerFlagSequential
	}
	resp, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer:      h.ptr,
		ItemID:       id,
		GroupID:      gid,
		AtMS:         h.baseMS + int64(atTick)*v2QSTickMS,
		PointerFlags: ptrFlags,
		Payload:      []byte(fmt.Sprintf("v2-payload-%d", idx)),
	})
	if err != nil {
		h.t.Fatalf("Enqueue item %d: %v", idx, err)
	}
	h.items[idx-1] = &v2QSTrackedItem{
		id:     id,
		hash:   resp.ItemKey,
		gid:    gid,
		atTick: atTick,
		enqSeq: uint64(resp.Seq),
	}
	return idx
}

func (h *v2QSHarness) observe(action string) {
	h.t.Helper()
	nowMS := h.clk.NowMS()
	p := h.rep.part

	var (
		seq            = h.sequential
		parked         bool
		parkedUntil    int
		pointerReady   bool
		provLeaseCount int
		ptrBacklog     int64
		qid            uint64
		hasQID         bool
	)
	hotByHash := make(map[queue.ItemKey]desc.HotItem)
	st := &p.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	if dh, d, ok := st.store.LookupByPointer(h.ptr); ok {
		hasQID = true
		qid = d.QueueID()
		seq = d.Flags()&desc.FlagSequential != 0
		parked = d.Flags()&desc.FlagParked != 0
		if parked {
			if ps, ok := st.store.GetParkSide(dh); ok {
				parkedUntil = h.toTick(ps.WakeAtMS)
			}
		}
		provLeaseCount = int(d.ProvisionalCount())
		ptrBacklog = int64(d.HotLen()) + int64(d.ColdCount())
		var minUnreserved int64
		hasUnreserved := false
		_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
			hotByHash[hi.ItemKey] = hi
			if !p.prov.IsReserved(hi.ItemKey) {
				if !hasUnreserved || hi.AtMS < minUnreserved {
					minUnreserved = hi.AtMS
					hasUnreserved = true
				}
			}
			return true
		})
		if d.ColdCount() > 0 {
			if cm, _, ok := st.store.ColdMeta(dh); ok {
				if !hasUnreserved || cm < minUnreserved {
					minUnreserved = cm
					hasUnreserved = true
				}
			}
		}
		if hasUnreserved && !parked && !p.tracker.isPointerPaused(h.ptr) && minUnreserved <= nowMS {
			if !(seq && (p.inProg.CountByPointer(h.ptr) > 0 || provLeaseCount > 0)) {
				pointerReady = true
			}
		}
	}
	st.mu.Unlock()

	if !parked {
		h.parkStart = 0
	}

	activePointerListed := false
	for _, sum := range p.ListPointers(queue.ScopePath{}, 0) {
		if sum.Pointer == h.ptr {
			activePointerListed = true
			break
		}
	}

	specItems := make([]any, v2QSMaxItems)
	seenRingIDs := make([]int, 0)
	nowSec := msToSec(nowMS)
	for i := 0; i < v2QSMaxItems; i++ {
		ti := h.items[i]
		if ti == nil {
			specItems[i] = v2QSSpecItem{Loc: "none", Owner: "none"}
			continue
		}
		if p.seen.Contains(ti.hash, nowSec) {
			seenRingIDs = append(seenRingIDs, i+1)
		}

		ip, inProg := p.inProg.Get(ti.hash)
		hi, inHot := hotByHash[ti.hash]
		itemCanceled := p.tracker.hasItemCancel(ti.hash)

		var inCold bool
		var coldAt int64
		if !inProg && !inHot && !itemCanceled && hasQID {
			if ci, ok, err := p.cold.LookupExactItem(h.ctx, qid, ti.hash, ti.enqSeq); err == nil && ok {
				inCold = true
				coldAt = ci.AtMS
			}
		}

		it := v2QSSpecItem{
			Loc:             "none",
			Owner:           "none",
			At:              ti.atTick,
			ConfirmedClaims: ti.confirmedClaims,
		}
		switch {
		case inProg:
			it.Loc = "inprog"
			if ip.ScavengeCount > 0 {
				it.At = ti.atTick
			} else {
				it.At = h.toTick(ip.AtMS)
			}
			it.Token = h.mapToken(ip.Token)
			it.ExpiresAt = h.toTick(ip.LeaseExpiresAtMS)
			it.Owner = ip.ClientID
			it.ConfirmedScavenges = int(ip.ScavengeCount)
			ti.confirmedScavenges = int(ip.ScavengeCount)
			it.Attempt = int(ip.Attempt)
			specItems[i] = it
		case inHot:
			it.Loc = "head"
			if hi.ScavengeCount > 0 {
				if hi.AtMS > nowMS {
					h.t.Fatalf("scavenged item %d has future AtMS=%d > nowMS=%d", i+1, hi.AtMS, nowMS)
				}
				it.At = ti.atTick
			} else {
				it.At = h.toTick(hi.AtMS)
			}
			it.ConfirmedScavenges = int(hi.ScavengeCount)
			ti.confirmedScavenges = int(hi.ScavengeCount)
			it.Attempt = int(hi.Attempt)
			if pe, isProv := p.prov.Lookup(ti.hash); isProv {
				it.Provisional = true
				it.Token = h.mapToken(pe.Token)
				it.ExpiresAt = h.toTick(pe.LeaseExpiresAtMS)
				it.Owner = pe.ClientID
			}
			specItems[i] = it
		case inCold:
			it.Loc = "cold"
			it.At = h.toTick(coldAt)
			it.InColdSeg = true
			specItems[i] = it
		case itemCanceled:
			it.Loc = "canceled"
			it.Tombstoned = true
			specItems[i] = it
		default:
			it.Loc = "done"
			it.ConfirmedScavenges = ti.confirmedScavenges
			specItems[i] = it
		}
	}

	h.obs = append(h.obs, coreSpecObs{
		Action: action,
		State: map[string]any{
			"sequential":              seq,
			"now":                     h.nowTick(),
			"term":                    h.term,
			"termBaseToken":           h.termBaseSpecTok,
			"nextToken":               h.nextSpecTok,
			"nextEnq":                 h.enqCount + 1,
			"item":                    specItems,
			"execLease":               map[string]v2QSSpecExec{"e1": h.execs["e1"], "e2": h.execs["e2"]},
			"backlogSize":             int(ptrBacklog),
			"parked":                  parked,
			"parkStart":               h.parkStart,
			"parkedUntil":             parkedUntil,
			"pointerReady":            pointerReady,
			"pendingScavenge":         map[string]any{"active": false, "item": 0, "token": 0},
			"pendingClaim":            map[string]any{"active": false, "exec": "none", "item": 0, "provisional": false},
			"pendingUnpark":           h.pendingUnpark,
			"staleMutationOccurred":   h.staleMutated,
			"renewedLeaseEvicted":     h.renewedLeaseEvicted,
			"claimedWhileParked":      h.claimedWhileParked,
			"prematureUnparkOccurred": h.prematureUnparkOccurred,
			"scopePaused":             p.tracker.isPointerPaused(h.ptr),
			"claimedWhilePaused":      h.claimedWhilePaused,
			"seenRing":                seenRingIDs,
			"dupEnqSucceeded":         h.dupEnqSucceeded,
			"provLeaseCount":          provLeaseCount,
			"activePointerListed":     activePointerListed,
		},
	})
}

// QueueWorkConservation.tla conformance harness (-hidden 2, zero -stutter).

const (
	v2WCMaxItems = 4
	v2WCTickMS   = int64(1000)
)

type v2WCWALRec struct {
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

type v2WCTrackedItem struct {
	id   []byte
	hash queue.ItemKey
	gid  [16]byte
}

type v2WCHarness struct {
	t      *testing.T
	ctx    context.Context
	baseMS int64
	clk    *sim.SimClock
	ptr    queue.PointerKey

	leader   *testReplica
	follower *testReplica

	envelopes []partition.MutationEnvelope
	walRecs   []v2WCWALRec
	fApplied  int
	items     [v2WCMaxItems]*v2WCTrackedItem
	obs       []coreSpecObs
}

func newV2WCHarness(t *testing.T, seed int64) *v2WCHarness {
	t.Helper()
	baseTime := time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	h := &v2WCHarness{
		t:      t,
		ctx:    context.Background(),
		baseMS: baseTime.UnixMilli(),
		clk:    clk,
		ptr:    makePtr(1, 1, 9001),
	}
	h.leader = newTestReplica(t, seed, clk, 63, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			h.envelopes = append(h.envelopes, env)
			return nil
		}
	})
	h.follower = newTestReplica(t, seed+100, clk, 63, 1, RoleFollower, nil)
	return h
}

func v2WCPayload(ver int) []byte { return []byte(fmt.Sprintf("v%d", ver)) }

func v2WCVerFromPayload(p []byte) int {
	var v int
	if _, err := fmt.Sscanf(string(p), "v%d", &v); err == nil {
		return v
	}
	return 0
}

func (h *v2WCHarness) registerItem(idx int, id string) *v2WCTrackedItem {
	ti := &v2WCTrackedItem{
		id:   []byte(id),
		hash: queue.HashItemID([]byte(id)),
		gid:  makeGroupID(h.clk.NowMS(), uint64(idx)),
	}
	h.items[idx-1] = ti
	return ti
}

func (h *v2WCHarness) atMSForSpec(specAt int) int64 {
	return h.baseMS + int64(specAt)*v2WCTickMS
}

func (h *v2WCHarness) specAtFromMS(ms int64) int {
	if ms <= h.baseMS {
		return 0
	}
	return int((ms - h.baseMS) / v2WCTickMS)
}

func (h *v2WCHarness) replicateNextToFollower() {
	h.t.Helper()
	if h.fApplied >= len(h.envelopes) {
		h.t.Fatal("no pending envelope for follower")
	}
	env := h.envelopes[h.fApplied]
	h.follower.fsSpy.trackFollower.Store(true)
	h.follower.idxSpy.trackFollower.Store(true)
	err := h.follower.part.ApplyEnvelope(h.ctx, env)
	h.follower.idxSpy.trackFollower.Store(false)
	h.follower.fsSpy.trackFollower.Store(false)
	if err != nil {
		h.t.Fatalf("follower ApplyEnvelope(seq=%d): %v", env.FirstSeq, err)
	}
	if h.follower.part.FollowerColdPayloadReads() != 0 || h.follower.part.FollowerExactIndexProbes() != 0 ||
		h.follower.fsSpy.segPreads.Load() != 0 || h.follower.idxSpy.exactProbes.Load() != 0 {
		h.t.Fatalf("follower hydrated during WorkConservation replay at seq=%d", env.FirstSeq)
	}
	h.fApplied++
}

func (h *v2WCHarness) terminalTier(appliedLSN, item int) string {
	for lsn := min(appliedLSN, len(h.walRecs)); lsn >= 1; lsn-- {
		w := h.walRecs[lsn-1]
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

func (h *v2WCHarness) inspectReplica(rep *testReplica, isFollower bool) ([]any, int) {
	h.t.Helper()
	p := rep.part
	appliedLSN := int(p.AppliedSeq())

	var (
		coldCnt int
		qid     uint64
		hasQID  bool
	)
	hotByHash := make(map[queue.ItemKey]desc.HotItem)
	st := &p.stripes[h.ptr.StripeIndex()]
	st.mu.Lock()
	if dh, d, ok := st.store.LookupByPointer(h.ptr); ok {
		hasQID = true
		qid = d.QueueID()
		coldCnt = int(d.ColdCount())
		_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
			hotByHash[hi.ItemKey] = hi
			return true
		})
	}
	st.mu.Unlock()

	out := make([]any, v2WCMaxItems)
	for i := 1; i <= v2WCMaxItems; i++ {
		ti := h.items[i-1]
		if ti == nil {
			out[i-1] = map[string]any{
				"tier":          "Absent",
				"tombstoned":    false,
				"inTracker":     false,
				"inColdIdx":     false,
				"arenaHandle":   "None",
				"inTransitCold": false,
				"...":           0,
			}
			continue
		}

		ip, inProg := p.inProg.Get(ti.hash)
		hi, inHot := hotByHash[ti.hash]
		tombstoned := p.tracker.hasItemCancel(ti.hash)

		var inCold bool
		var coldAt int64
		var coldEnqSeq uint64
		var coldAttempt int
		var coldPayloadVer int
		if !inProg && !inHot && !tombstoned && hasQID {
			if ci, ok, err := p.cold.LookupByItemKey(h.ctx, qid, ti.hash); err == nil && ok {
				inCold = true
				coldAt = ci.AtMS
				coldEnqSeq = ci.EnqueueSeq
				coldAttempt = int(ci.Attempt)
				// Read payload version directly from coldstore for verification (off follower replay).
				if lease, rerr := p.cold.ReadPayloadBatch(h.ctx, 1, []coldlog.PayloadRef{ci.Ref}); rerr == nil {
					if raw := lease.Payload(0); len(raw) > 0 {
						if body, derr := decodeItemBody(raw); derr == nil {
							coldPayloadVer = v2WCVerFromPayload(body.Payload)
							coldAttempt = int(body.Attempt)
						}
					}
					lease.Release()
				}
			}
		}

		rec := map[string]any{
			"tombstoned":    tombstoned,
			"inTransitCold": false,
			"...":           0,
		}
		switch {
		case inProg:
			rec["tier"] = "InProg"
			rec["atMS"] = h.specAtFromMS(ip.AtMS)
			rec["attempt"] = int(ip.Attempt)
			rec["mutLSN"] = int(max(ip.EnqueueSeq, ip.LastMutSeq))
			rec["inTracker"] = true
			rec["inColdIdx"] = false
			if ip.IsCold {
				rec["arenaHandle"] = "Valid"
				if hasQID {
					if ref, ok, err := p.cold.ResolveExactItem(h.ctx, qid, ti.hash, ip.EnqueueSeq); err == nil && ok {
						if lease, rerr := p.cold.ReadPayloadBatch(h.ctx, 1, []coldlog.PayloadRef{ref}); rerr == nil {
							if raw := lease.Payload(0); len(raw) > 0 {
								if body, derr := decodeItemBody(raw); derr == nil {
									rec["payloadVer"] = v2WCVerFromPayload(body.Payload)
								}
							}
							lease.Release()
						}
					}
				}
			} else if raw, ok := p.arena.BytesCopy(ip.HotHandle); ok {
				rec["arenaHandle"] = "Valid"
				if body, derr := decodeItemBody(raw); derr == nil {
					rec["payloadVer"] = v2WCVerFromPayload(body.Payload)
				}
			} else {
				rec["arenaHandle"] = "Invalid"
			}
		case inHot:
			rec["tier"] = "Hot"
			rec["atMS"] = h.specAtFromMS(hi.AtMS)
			rec["attempt"] = int(hi.Attempt)
			rec["mutLSN"] = int(max(hi.EnqueueSeq, hi.LastMutSeq))
			rec["inTracker"] = true
			rec["inColdIdx"] = false
			if raw, ok := p.arena.BytesCopy(ArenaHandle(hi.PayloadRef)); ok {
				rec["arenaHandle"] = "Valid"
				if body, derr := decodeItemBody(raw); derr == nil {
					rec["payloadVer"] = v2WCVerFromPayload(body.Payload)
				}
			} else {
				rec["arenaHandle"] = "Invalid"
			}
		case inCold:
			rec["tier"] = "Cold"
			rec["atMS"] = h.specAtFromMS(coldAt)
			rec["attempt"] = coldAttempt
			// coldstore stores the item's latest EnqueueSeq/MutSeq.
			rec["mutLSN"] = int(coldEnqSeq)
			rec["payloadVer"] = coldPayloadVer
			rec["inTracker"] = false
			rec["inColdIdx"] = true
			rec["arenaHandle"] = "None"
		default:
			_ = isFollower
			rec["tier"] = h.terminalTier(appliedLSN, i)
			rec["inTracker"] = false
			rec["inColdIdx"] = false
			rec["arenaHandle"] = "None"
		}
		out[i-1] = rec
	}
	return out, coldCnt
}

func (h *v2WCHarness) observe(action string) {
	h.t.Helper()
	repL, coldL := h.inspectReplica(h.leader, false)
	repF, coldF := h.inspectReplica(h.follower, true)
	walCopy := make([]v2WCWALRec, len(h.walRecs))
	copy(walCopy, h.walRecs)
	h.obs = append(h.obs, coreSpecObs{
		Action: action,
		State: map[string]any{
			"wal": walCopy,
			"appliedLSN": map[string]int{
				"L": int(h.leader.part.AppliedSeq()),
				"F": int(h.follower.part.AppliedSeq()),
			},
			"rep": map[string]any{
				"L": repL,
				"F": repF,
			},
			"coldCount": map[string]int{
				"L": coldL,
				"F": coldF,
			},
		},
	})
}

// TestQueueCoreSpecsEverystateConform validates real queue/engine.Partition
// execution traces against QueueSemantics.tla, CommitLeaseAtomicity.tla, and
// QueueWorkConservation.tla using everystate conform with zero -stutter.
func TestQueueCoreSpecsEverystateConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// 1. CommitLeaseAtomicity.tla (-hidden 0, zero -stutter)
	t.Run("CommitLeaseAtomicity_StaleScavengeAndAtomicSuccess", func(t *testing.T) {
		h := newV2CLAHarness(t, 6101)
		h.observe("")

		// Stage CommitLease(P, tok1, [S1, S2]) in DeferEngineApply? Here we capture
		// the stale token BEFORE Scavenge+Reclaim, then submit real CommitLease with
		// stale tok1 to prove atomic rejection with zero orphan successors.
		staleTok := h.pRealToken
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		// Expire and Scavenge P -> bumps pToken.
		h.clk.Advance(1500 * time.Millisecond)
		scav, err := h.rep.part.Scavenge(h.ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || scav.ConfirmedRequeued != 1 {
			t.Fatalf("Scavenge P: %+v err=%v", scav, err)
		}
		h.pToken++
		h.observe("StageScavengeP")

		// Another worker reclaims P under the bumped token.
		cl2, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: 2000, ClientID: "w2",
		})
		if err != nil || len(cl2.Items) != 1 {
			t.Fatalf("Reclaim P: %+v err=%v", cl2, err)
		}
		h.pRealToken = cl2.Items[0].Token
		h.observe("ReclaimP")

		// Stale CommitLease with staleTok must be rejected atomically with ErrInvalidLease.
		_, err = h.rep.part.CommitLease(h.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h.pHash, Token: staleTok, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{Pointer: h.ptr, ItemID: h.s1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s1")},
				{Pointer: h.ptr, ItemID: h.s2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s2")},
			},
		})
		if !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("expected stale CommitLease ErrInvalidLease, got %v", err)
		}
		h.staged = "aborted"
		h.observe("ApplyStaleCommitLease")

		// Now stage and apply a fresh CommitLease with current pRealToken -> all-or-nothing success!
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		resps, err := h.rep.part.CommitLease(h.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h.pHash, Token: h.pRealToken, ClientID: "w2"},
			Next: []queue.EnqueueReq{
				{Pointer: h.ptr, ItemID: h.s1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s1")},
				{Pointer: h.ptr, ItemID: h.s2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s2")},
			},
		})
		if err != nil || len(resps) != 2 {
			t.Fatalf("fresh CommitLease: resps=%+v err=%v", resps, err)
		}
		h.staged = "committed"
		h.observe("ApplyCommitLease")

		requireCoreSpecConform(t, bin, "QueueV2_CommitLeaseAtomicity_StaleAndSuccess",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_Conformance.cfg", 0, h.obs)
	})

	t.Run("CommitLeaseAtomicity_ArenaFlowAndCanceledCommitAndDupAbort", func(t *testing.T) {
		// Part A: ArenaConsume/ArenaRelease + a cancel of S2 that does not block the commit.
		h := newV2CLAHarness(t, 6102)
		h.observe("")

		o1ID := []byte("v2-other-1")
		o1Key := queue.HashItemID(o1ID)
		h.otherHashes = append(h.otherHashes, o1Key)
		if _, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: o1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("o1"),
		}); err != nil {
			t.Fatalf("Enqueue O1: %v", err)
		}
		h.observe("ArenaConsume")

		o2ID := []byte("v2-other-2")
		o2Key := queue.HashItemID(o2ID)
		h.otherHashes = append(h.otherHashes, o2Key)
		if _, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: o2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("o2"),
		}); err != nil {
			t.Fatalf("Enqueue O2: %v", err)
		}
		h.observe("ArenaConsume")

		if err := h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{Pointer: h.ptr, ItemIDHash: o2Key, GroupID: h.gid}); err != nil {
			t.Fatalf("Cancel O2: %v", err)
		}
		h.observe("ArenaRelease")

		if err := h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{Pointer: h.ptr, ItemIDHash: o1Key, GroupID: h.gid}); err != nil {
			t.Fatalf("Cancel O1: %v", err)
		}
		h.observe("ArenaRelease")

		// a cancel of S2 before the CommitLease removes nothing and blocks nothing.
		if err := h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{Pointer: h.ptr, ItemIDHash: h.s2Hash, GroupID: h.gid}); err != nil {
			t.Fatalf("Cancel S2: %v", err)
		}
		h.observe("StageCancelS2")

		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		if _, err := h.rep.part.CommitLease(h.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h.pHash, Token: h.pRealToken, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{Pointer: h.ptr, ItemID: h.s1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s1")},
				{Pointer: h.ptr, ItemID: h.s2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s2")},
			},
		}); err != nil {
			t.Fatalf("CommitLease after the cancel of S2: %v", err)
		}
		h.staged = "committed"
		h.observe("ApplyCommitLease")

		requireCoreSpecConform(t, bin, "QueueV2_CommitLeaseAtomicity_CanceledS2Commit",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_PointInTimeCancel.cfg", 0, h.obs)

		// Part B: Pre-inserted duplicate S2 atomic abort (also testing apply-time envelope replay!).
		h2 := newV2CLAHarness(t, 6103)
		h2.observe("")

		if _, err := h2.rep.part.Enqueue(h2.ctx, queue.EnqueueReq{
			Pointer: h2.ptr, ItemID: h2.s2ID, GroupID: h2.gid, AtMS: h2.clk.NowMS(), Payload: []byte("dup-s2"),
		}); err != nil {
			t.Fatalf("pre-enqueue S2: %v", err)
		}
		h2.s2PreEnqueued = true
		h2.observe("StageDupS2")

		h2.staged = "pending"
		h2.stagedToken = h2.pToken
		h2.observe("StageCommitLease")

		if _, err := h2.rep.part.CommitLease(h2.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h2.pHash, Token: h2.pRealToken, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{Pointer: h2.ptr, ItemID: h2.s1ID, GroupID: h2.gid, AtMS: h2.clk.NowMS(), Payload: []byte("s1")},
				{Pointer: h2.ptr, ItemID: h2.s2ID, GroupID: h2.gid, AtMS: h2.clk.NowMS(), Payload: []byte("s2")},
			},
		}); !errors.Is(err, queue.ErrDuplicateItem) {
			t.Fatalf("expected CommitLease ErrDuplicateItem for dup S2, got %v", err)
		}
		// Also verify apply-time envelope execution aborts atomically with zero partial mutation.
		env, err := EncodeEnvelope(61, 1, h2.rep.part.AppliedSeq()+1, h2.commitLeaseOps(h2.pRealToken))
		if err != nil {
			t.Fatalf("EncodeEnvelope CommitLease: %v", err)
		}
		if err := h2.rep.part.ApplyEnvelope(h2.ctx, env); err != nil {
			t.Fatalf("ApplyEnvelope CommitLease: %v", err)
		}
		h2.staged = "aborted"
		h2.observe("ApplyCommitLease")

		requireCoreSpecConform(t, bin, "QueueV2_CommitLeaseAtomicity_DupS2Abort",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_Conformance.cfg", 0, h2.obs)
	})

	// 2. QueueSemantics.tla (-hidden 4, zero -stutter)
	t.Run("QueueSemantics_SequentialProvisionalDeathZombieAndColdSpill", func(t *testing.T) {
		h := newV2QSHarness(t, 6201, true)
		// HotHeadMaxItems=1 keeps item 1 in Hot while tail item 2 spills to Cold.
		h.rep.part.cfg.HotHeadMaxItems = 1
		h.observe("")

		h.enqueue(0)
		h.observe("Enqueue")
		h.enqueue(1)
		if st := h.rep.part.Stats(); st.HotItems != 1 || st.ColdItems != 1 {
			t.Fatalf("expected 1 hot + 1 cold after tail spill, got %+v", st)
		}
		h.observe("SpillHeadToCold")

		// Provisional claim item 1 by e1 (TTL = 1 tick).
		cl1, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 2, Provisional: true, LeaseTTLMS: v2QSProvTTLMS, ClientID: "e1",
		})
		if err != nil || len(cl1.Items) != 1 || !cl1.Items[0].Provisional {
			t.Fatalf("provisional ClaimBatch: %+v err=%v", cl1, err)
		}
		tok1 := cl1.Items[0].Token
		specTok1 := h.mapToken(tok1)
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: specTok1, Paused: false}
		h.observe("VolatileProvisionalClaim")

		// Sequential mutual exclusion: second claim must return 0 items.
		overlap, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e2",
		})
		if err != nil || len(overlap.Items) != 0 {
			t.Fatalf("sequential overlap must be blocked: %+v err=%v", overlap, err)
		}

		// e1 dies, clock advances 1 tick, VolatileScavenge reclaims item 1 (0 attempts burned).
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: specTok1, Paused: true}
		h.observe("ExecutorDieOrPause")

		h.clk.Advance(time.Duration(v2QSProvTTLMS) * time.Millisecond)
		h.observe("AdvanceTime")

		scav, err := h.rep.part.Scavenge(h.ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || scav.ProvisionalRequeued != 1 || scav.ConfirmedRequeued != 0 {
			t.Fatalf("VolatileScavenge: %+v err=%v", scav, err)
		}
		h.observe("VolatileScavenge")

		// Confirmed claim item 1 by e2 (TTL = 2 ticks).
		cl2, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 2, Provisional: false, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e2",
		})
		if err != nil || len(cl2.Items) != 1 || cl2.Items[0].ProvisionalExpiries != 1 || cl2.Items[0].ScavengeCount != 0 {
			t.Fatalf("confirmed ClaimBatch: %+v err=%v", cl2, err)
		}
		tok2 := cl2.Items[0].Token
		specTok2 := h.mapToken(tok2)
		h.items[0].confirmedClaims++
		h.execs["e2"] = v2QSSpecExec{Item: 1, Token: specTok2, Paused: false}
		h.observe("ApplyClaim")

		// Zombie e1 ExtendLease and AckLease with stale tok1 must be rejected.
		if err := h.rep.part.ExtendLease(h.ctx, ExtendLeaseReq{
			ItemKey: h.items[0].hash, Token: tok1, NewLeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1",
		}); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("zombie ExtendLease expected ErrInvalidLease, got %v", err)
		}
		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[0].hash, Token: tok1, ClientID: "e1",
		}); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("zombie AckLease expected ErrInvalidLease, got %v", err)
		}
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("StaleZombieAck")

		// e2 acks item 1, unblocking sequential item 2 in coldstore.
		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[0].hash, Token: tok2, ClientID: "e2", IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("Ack item 1: %v", err)
		}
		h.execs["e2"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")

		// Claim cold item 2 by e2, then ack it.
		cl3, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e2",
		})
		if err != nil || len(cl3.Items) != 1 || cl3.Items[0].ItemKey != h.items[1].hash {
			t.Fatalf("claim cold item 2: %+v err=%v", cl3, err)
		}
		tok3 := cl3.Items[0].Token
		specTok3 := h.mapToken(tok3)
		h.items[1].confirmedClaims++
		h.execs["e2"] = v2QSSpecExec{Item: 2, Token: specTok3}
		h.observe("ApplyClaim")

		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[1].hash, Token: tok3, ClientID: "e2", IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("Ack item 2: %v", err)
		}
		h.execs["e2"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")

		requireCoreSpecConform(t, bin, "QueueV2_QueueSemantics_SequentialColdZombie",
			"QueueSemantics.tla", "QueueSemantics_Conformance.cfg", 4, h.obs)
	})

	t.Run("QueueSemantics_ConfirmUnclaimParkScavengeRenewAndCancel", func(t *testing.T) {
		h := newV2QSHarness(t, 6202, false)
		h.observe("")

		h.enqueue(0)
		h.observe("Enqueue")
		h.enqueue(1)
		h.observe("Enqueue")

		// Provisional claim item 1 -> ConfirmLease -> UnclaimAndPark (bounded TTL).
		cl1, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: v2QSProvTTLMS, ClientID: "e1",
		})
		if err != nil || len(cl1.Items) != 1 || cl1.Items[0].ItemKey != h.items[0].hash {
			t.Fatalf("prov claim 1: %+v err=%v", cl1, err)
		}
		provTok1 := cl1.Items[0].Token
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: h.mapToken(provTok1)}
		h.observe("VolatileProvisionalClaim")

		conf1, err := h.rep.part.ConfirmLease(h.ctx, ConfirmLeaseReq{
			ItemKey: h.items[0].hash, Token: provTok1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1",
		})
		if err != nil {
			t.Fatalf("ConfirmLease 1: %v", err)
		}
		h.items[0].confirmedClaims++
		// QueueSemantics.tla preserves the provisional token across ConfirmLease.
		h.goTokToSpec[conf1.Token.Token] = h.execs["e1"].Token
		h.observe("ConfirmLease")

		// UnclaimAndPark with TTL > MaxParkTTL -> clamped to MaxParkTTL (2 ticks).
		if err := h.rep.part.UnclaimAndPark(h.ctx, queue.UnclaimAndParkReq{
			Pointer:   h.ptr,
			Items:     []queue.AckLeaseReq{{ItemIDHash: h.items[0].hash, LeaseToken: conf1.Token.Token, ClientID: "e1"}},
			ParkTTLMS: 10 * v2QSTickMS,
			ClientID:  "e1",
		}); err != nil {
			t.Fatalf("UnclaimAndPark: %v", err)
		}
		h.parkStart = h.nowTick()
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("UnclaimAndPark")

		// Claim while parked must return 0 items and Parked=true.
		parkedRes, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 2, ClientID: "e2"})
		if err != nil || len(parkedRes.Items) != 0 || !parkedRes.Parked {
			t.Fatalf("expected parked empty claim, got %+v err=%v", parkedRes, err)
		}

		// Advance 1 tick so now=1 (item 2 due, and item 3 can be enqueued at now+1=2).
		h.clk.Advance(time.Duration(v2QSTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		h.enqueue(2)
		h.observe("Enqueue")

		if err := h.rep.part.WakeGroup(h.ctx, queue.WakeGroupReq{GroupScope: h.ptr.Scope.L4}); err != nil {
			t.Fatalf("WakeGroup: %v", err)
		}
		h.observe("WakePointer")

		// Confirmed claims: e1 claims item 1, e2 claims item 2.
		c1, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1"})
		if err != nil || len(c1.Items) != 1 {
			t.Fatalf("claim item 1: %+v err=%v", c1, err)
		}
		tok1 := c1.Items[0].Token
		h.items[0].confirmedClaims++
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: h.mapToken(tok1)}
		h.observe("ApplyClaim")

		c2, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e2"})
		if err != nil || len(c2.Items) != 1 {
			t.Fatalf("claim item 2: %+v err=%v", c2, err)
		}
		tok2 := c2.Items[0].Token
		specTok2 := h.mapToken(tok2)
		h.items[1].confirmedClaims++
		h.execs["e2"] = v2QSSpecExec{Item: 2, Token: specTok2}
		h.observe("ApplyClaim")

		// Advance 1 tick: e1 renews lease (ExtendLease), e2 dies.
		h.clk.Advance(time.Duration(v2QSTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		if err := h.rep.part.ExtendLease(h.ctx, ExtendLeaseReq{
			ItemKey: h.items[0].hash, Token: tok1, NewLeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1",
		}); err != nil {
			t.Fatalf("ExtendLease item 1: %v", err)
		}
		h.observe("ExtendLease")

		h.execs["e2"] = v2QSSpecExec{Item: 2, Token: specTok2, Paused: true}
		h.observe("ExecutorDieOrPause")

		// Advance 1 tick (now=2): e2's lease expires while e1's renewed lease (expiresAt=3) stays live!
		h.clk.Advance(time.Duration(v2QSTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		scav, err := h.rep.part.Scavenge(h.ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || scav.ConfirmedRequeued != 1 {
			t.Fatalf("Confirmed Scavenge: %+v err=%v", scav, err)
		}
		h.observe("ApplyScavenge")

		// Cancel item 3 while queued.
		if err := h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{
			Pointer: h.ptr, ItemIDHash: h.items[2].hash, GroupID: h.items[2].gid,
		}); err != nil {
			t.Fatalf("CancelItem 3: %v", err)
		}
		h.observe("CancelItem")

		// Ack item 1; reclaim and ack item 2.
		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[0].hash, Token: tok1, ClientID: "e1", IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("Ack item 1: %v", err)
		}
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")

		c2b, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 2, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1"})
		if err != nil || len(c2b.Items) != 1 || c2b.Items[0].ItemKey != h.items[1].hash {
			t.Fatalf("reclaim item 2: %+v err=%v", c2b, err)
		}
		tok2b := c2b.Items[0].Token
		h.items[1].confirmedClaims++
		h.execs["e1"] = v2QSSpecExec{Item: 2, Token: h.mapToken(tok2b)}
		h.observe("ApplyClaim")

		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[1].hash, Token: tok2b, ClientID: "e1", IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("Ack item 2: %v", err)
		}
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")

		requireCoreSpecConform(t, bin, "QueueV2_QueueSemantics_ConfirmParkScavengeCancel",
			"QueueSemantics.tla", "QueueSemantics_Conformance.cfg", 4, h.obs)
	})

	t.Run("QueueSemantics_ConditionalUnparkAndFreshParkRace", func(t *testing.T) {
		h := newV2QSHarness(t, 6204, false)
		h.observe("")

		// 1. Enqueue item 1, park for 1 tick, advance clock, observe expired park,
		// and apply conditional unpark (ObserveExpiredPark -> ApplyConditionalUnpark).
		h.enqueue(0)
		h.observe("Enqueue")

		if err := h.rep.part.ParkBucket(h.ctx, queue.ParkBucketReq{
			Pointer: h.ptr, TTLMS: v2QSTickMS,
		}); err != nil {
			t.Fatalf("ParkBucket #1: %v", err)
		}
		h.parkStart = h.nowTick()
		h.observe("ParkPointer")

		h.clk.Advance(time.Duration(v2QSTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		now1 := h.clk.NowMS()
		h.rep.part.commitMu.Lock()
		exp1, _ := h.rep.part.parked.CollectExpired(now1, 1)
		h.rep.part.commitMu.Unlock()
		if len(exp1) != 1 || exp1[0] != h.ptr {
			t.Fatalf("CollectExpired #1 = %v, want [%v]", exp1, h.ptr)
		}
		h.pendingUnpark = true
		h.observe("ObserveExpiredPark")

		// Non-crash retry: simulate a transient failure/abort between CollectExpired
		// and apply (FailConditionalUnpark), confirming parked state and heap remain
		// intact for a clean subsequent ObserveExpiredPark -> ApplyConditionalUnpark.
		h.pendingUnpark = false
		h.observe("FailConditionalUnpark")

		h.rep.part.commitMu.Lock()
		exp1b, _ := h.rep.part.parked.CollectExpired(now1, 1)
		h.rep.part.commitMu.Unlock()
		if len(exp1b) != 1 || exp1b[0] != h.ptr {
			t.Fatalf("CollectExpired #1b after retry = %v, want [%v]", exp1b, h.ptr)
		}
		h.pendingUnpark = true
		h.observe("ObserveExpiredPark")

		unp1, hasMore1, err := h.rep.part.UnparkExpiredLimit(h.ctx, now1, 10)
		if err != nil || unp1 != 1 || hasMore1 {
			t.Fatalf("UnparkExpiredLimit #1: unp=%d more=%v err=%v", unp1, hasMore1, err)
		}
		h.pendingUnpark = false
		h.observe("ApplyConditionalUnpark")

		// 2. Race: park for 1 tick, advance 1 tick, observe expired park, then a
		// fresh ParkBucket moves parkedUntil into the future BEFORE the stale
		// conditional wake applies (ObserveExpiredPark -> ParkPointer -> ApplyConditionalUnpark).
		if err := h.rep.part.ParkBucket(h.ctx, queue.ParkBucketReq{
			Pointer: h.ptr, TTLMS: v2QSTickMS,
		}); err != nil {
			t.Fatalf("ParkBucket #2: %v", err)
		}
		h.parkStart = h.nowTick()
		h.observe("ParkPointer")

		h.clk.Advance(time.Duration(v2QSTickMS) * time.Millisecond)
		h.observe("AdvanceTime")

		staleNow := h.clk.NowMS()
		h.rep.part.commitMu.Lock()
		exp2, _ := h.rep.part.parked.CollectExpired(staleNow, 1)
		h.rep.part.commitMu.Unlock()
		if len(exp2) != 1 || exp2[0] != h.ptr {
			t.Fatalf("CollectExpired #2 = %v, want [%v]", exp2, h.ptr)
		}
		h.pendingUnpark = true
		h.observe("ObserveExpiredPark")

		// Fresh park with TTL = 2 ticks supersedes the in-flight conditional wake.
		if err := h.rep.part.ParkBucket(h.ctx, queue.ParkBucketReq{
			Pointer: h.ptr, TTLMS: 2 * v2QSTickMS,
		}); err != nil {
			t.Fatalf("fresh ParkBucket: %v", err)
		}
		h.parkStart = h.nowTick()
		h.observe("ParkPointer")

		// Apply the stale conditional OpWakeGroup carrying staleNow: must be a
		// clean no-op that preserves the fresh park (prematureUnparkOccurred=false).
		out, err := h.rep.part.submitPrimaryOps(h.ctx, []WALOp{{
			Kind:                OpWakeGroup,
			NowMS:               staleNow,
			ScopeID:             h.ptr.Scope.L4,
			HasWakePointer:      true,
			WakePointer:         h.ptr,
			ConditionalOnExpiry: true,
		}})
		if err != nil || out.unparkedCount != 0 {
			t.Fatalf("stale conditional wake: out=%+v err=%v", out, err)
		}
		h.pendingUnpark = false
		h.observe("ApplyConditionalUnpark")

		requireCoreSpecConform(t, bin, "QueueV2_QueueSemantics_ConditionalUnparkAndFreshParkRace",
			"QueueSemantics.tla", "QueueSemantics_Conformance.cfg", 4, h.obs)
	})

	t.Run("QueueSemantics_ScopePauseCheckpointRestartIdempotency", func(t *testing.T) {
		h := newV2QSHarness(t, 6203, false)
		h.observe("")

		h.enqueue(0)
		h.observe("Enqueue")

		if err := h.rep.part.PauseScope(h.ctx, queue.PauseScopeReq{
			Level: 4, ScopeID: h.ptr.Scope.L4,
		}); err != nil {
			t.Fatalf("PauseScope: %v", err)
		}
		h.observe("PauseScope")

		pausedCl, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, ClientID: "e1"})
		if err != nil || len(pausedCl.Items) != 0 {
			t.Fatalf("expected 0 claims while scope paused, got %+v err=%v", pausedCl, err)
		}

		if err := h.rep.part.UnpauseScope(h.ctx, queue.PauseScopeReq{
			Level: 4, ScopeID: h.ptr.Scope.L4,
		}); err != nil {
			t.Fatalf("UnpauseScope: %v", err)
		}
		h.observe("UnpauseScope")

		cl, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("claim item 1: %+v err=%v", cl, err)
		}
		tok := cl.Items[0].Token
		h.items[0].confirmedClaims++
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: h.mapToken(tok)}
		h.observe("ApplyClaim")

		if err := h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[0].hash, Token: tok, ClientID: "e1", IdempotencyTTLMS: 60_000,
		}); err != nil {
			t.Fatalf("AckLease with IdempotencyTTLMS: %v", err)
		}
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")

		if _, err := h.rep.part.Checkpoint(h.ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		h.observe("TakeCheckpoint")

		// Real crash + reopen from checkpoint; verify seenRing survived and rejects duplicate Enqueue.
		h.rep.crashAndReopen(t, 62, 1, RolePrimary, func(c *Config) {
			c.MaxParkTTLMS = v2QSMaxParkMS
			c.DefaultProvisionalTTLMS = v2QSProvTTLMS
			c.DefaultLeaseTTLMS = v2QSLeaseTTLMS
			c.HotHeadMaxItems = 4
		})
		h.observe("CrashRestart")

		_, err = h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr,
			ItemID:  h.items[0].id,
			GroupID: makeGroupID(h.clk.NowMS(), 99),
			AtMS:    h.baseMS,
			Payload: []byte("dup-after-restart"),
		})
		if !errors.Is(err, queue.ErrIdempotentDuplicate) {
			h.dupEnqSucceeded = err == nil
			t.Fatalf("expected ErrIdempotentDuplicate after restart, got %v", err)
		}
		h.observe("RetryDuplicateEnqueue")

		requireCoreSpecConform(t, bin, "QueueV2_QueueSemantics_ScopePauseAndIdempotency",
			"QueueSemantics.tla", "QueueSemantics_Conformance.cfg", 4, h.obs)
	})

	// 3. QueueWorkConservation.tla (-hidden 2, zero -stutter)
	t.Run("QueueWorkConservation_HotColdReplicaDivergenceAndConservation", func(t *testing.T) {
		h := newV2WCHarness(t, 6301)
		h.observe("")

		// LSN 1: Enqueue item 1 (atMS=0, payload="v1").
		it1 := h.registerItem(1, "v2-wc-item-1")
		if _, err := h.leader.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: it1.id, GroupID: it1.gid, AtMS: h.atMSForSpec(0), Payload: v2WCPayload(1),
		}); err != nil {
			t.Fatalf("Enqueue item 1: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Enqueue", Item: 1, HasAtMS: true, AtMS: 0, PayloadVer: 1})
		h.observe("")

		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		// Follower spills item 1 locally to Cold while Leader keeps it in Hot!
		if freed := h.follower.part.TryReclaimBytes(1); freed == 0 {
			t.Fatal("expected Follower TryReclaimBytes to spill item 1 to Cold")
		}
		h.observe("SpillHotToCold")

		// LSN 2: MutateItemByID(HasAtMS: true, NewAtMS: 1) while Leader is Hot and Follower is Cold!
		if err := h.leader.part.MutateItemByID(h.ctx, queue.MutateItemByIDReq{
			ItemIDHash: it1.hash,
			HasAtMS:    true,
			NewAtMS:    h.atMSForSpec(1),
		}); err != nil {
			t.Fatalf("MutateItemByID reschedule item 1: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{
			Op: "Mutate", Item: 1, HasAtMS: true, AtMS: 1,
			HasSnap: true, SnapMutLSN: 1, SnapPayloadVer: 1, SnapAttempt: 0,
		})
		h.observe("")

		h.replicateNextToFollower()
		h.observe("")

		// Advance clock so rescheduled item 1 (atMS=1) is due for Claim.
		h.clk.Advance(time.Duration(v2WCTickMS) * time.Millisecond)

		// LSN 3: Claim item 1 on Leader -> Follower applies.
		cl1, err := h.leader.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1",
		})
		if err != nil || len(cl1.Items) != 1 || string(cl1.Items[0].Payload) != "v1" {
			t.Fatalf("Claim item 1: %+v err=%v", cl1, err)
		}
		tok1 := cl1.Items[0].Token
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Claim", Item: 1})
		h.observe("")

		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		// LSN 4: Requeue item 1 with ReplacePayload("v2") (bumps attempt to 1).
		if err := h.leader.part.Requeue(h.ctx, RequeueReq{
			ItemKey:        it1.hash,
			Token:          tok1,
			NewAtMS:        h.atMSForSpec(0),
			ReplacePayload: true,
			Payload:        v2WCPayload(2),
			ClientID:       "w1",
		}); err != nil {
			t.Fatalf("Requeue item 1: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{
			Op: "Requeue", Item: 1, HasAtMS: true, AtMS: 0, ReplacePayload: true, PayloadVer: 2,
		})
		h.observe("")

		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		// LSN 5 + 6: Claim + Ack item 1.
		cl1b, err := h.leader.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: 5000, ClientID: "w1",
		})
		if err != nil || len(cl1b.Items) != 1 || string(cl1b.Items[0].Payload) != "v2" || cl1b.Items[0].Attempt != 1 {
			t.Fatalf("Re-claim item 1: %+v err=%v", cl1b, err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Claim", Item: 1})
		h.observe("")
		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		if err := h.leader.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: it1.hash, Token: cl1b.Items[0].Token, ClientID: "w1",
		}); err != nil {
			t.Fatalf("Ack item 1: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Ack", Item: 1})
		h.observe("")
		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		// LSN 7: Enqueue item 2 -> Follower spills to Cold -> Leader MutateItemByID(Delete: true)!
		it2 := h.registerItem(2, "v2-wc-item-2")
		if _, err := h.leader.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: it2.id, GroupID: it2.gid, AtMS: h.atMSForSpec(0), Payload: v2WCPayload(1),
		}); err != nil {
			t.Fatalf("Enqueue item 2: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Enqueue", Item: 2, HasAtMS: true, AtMS: 0, PayloadVer: 1})
		h.observe("")
		h.replicateNextToFollower()
		h.observe("ApplyNextWAL")

		if freed := h.follower.part.TryReclaimBytes(1); freed == 0 {
			t.Fatal("expected Follower TryReclaimBytes to spill item 2 to Cold")
		}
		h.observe("SpillHotToCold")

		// LSN 8: MutateItemByID(Delete: true) across Hot Leader and Cold Follower!
		if err := h.leader.part.MutateItemByID(h.ctx, queue.MutateItemByIDReq{
			ItemIDHash: it2.hash,
			Delete:     true,
		}); err != nil {
			t.Fatalf("MutateItemByID(Delete) item 2: %v", err)
		}
		h.walRecs = append(h.walRecs, v2WCWALRec{Op: "Mutate", Item: 2, IsDelete: true})
		h.observe("")
		h.replicateNextToFollower()
		h.observe("")

		requireCoreSpecConform(t, bin, "QueueV2_QueueWorkConservation_HotColdReplicaDivergence",
			"QueueWorkConservation.tla", "QueueWorkConservation_Conformance.cfg", 2, h.obs)
	})
}
