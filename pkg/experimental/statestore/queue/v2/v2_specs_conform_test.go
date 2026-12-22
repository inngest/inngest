package queuev2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// v2SpecObs is one JSONL observation for zero--stutter `everystate conform`.
type v2SpecObs struct {
	Action string         `json:"action,omitempty"`
	Params any            `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func writeV2SpecTrace(t testing.TB, name string, obs []v2SpecObs) string {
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

// runV2SpecConform invokes `everystate conform` with ZERO -stutter.
func runV2SpecConform(t testing.TB, bin, specFile, cfgFile, tracePath string, hidden int) (string, error) {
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

func requireV2SpecConform(t *testing.T, bin, name, specFile, cfgFile string, hidden int, obs []v2SpecObs) {
	t.Helper()
	tracePath := writeV2SpecTrace(t, name, obs)
	out, err := runV2SpecConform(t, bin, specFile, cfgFile, tracePath, hidden)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (-hidden %d, zero -stutter) failed for %s (%v):\n%s\ntrace:\n%s",
			hidden, name, err, out, string(raw))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d observations, -hidden %d, zero -stutter): %s", name, len(obs), hidden, summary)
}

func requireV2SpecConformRejected(t *testing.T, bin, name, specFile, cfgFile string, hidden int, obs []v2SpecObs) {
	t.Helper()
	tracePath := writeV2SpecTrace(t, name, obs)
	out, err := runV2SpecConform(t, bin, specFile, cfgFile, tracePath, hidden)
	if err == nil {
		t.Fatalf("expected negative control %s to be rejected by everystate conform (-hidden %d, zero -stutter), but it passed:\n%s",
			name, hidden, out)
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s negative control rejected as expected: %s", name, summary)
}

func cloneV2SpecTrace(t *testing.T, obs []v2SpecObs) []v2SpecObs {
	t.Helper()
	raw, err := json.Marshal(obs)
	require.NoError(t, err)
	var out []v2SpecObs
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// =============================================================================
// 1. QueueV2PipelineOrder.tla conformance (-hidden 0, zero -stutter, zero wildcards)
// =============================================================================

type poWALRec struct {
	Kind   string `json:"kind"`
	Item   string `json:"item"`
	Ptr    string `json:"ptr"`
	EnqSeq int    `json:"enqSeq"`
}

type poHarness struct {
	t   *testing.T
	ctx context.Context
	clk *sim.SimClock

	reps map[int]*testReplica
	ptrs map[string]queue.PointerKey
	ids  map[string][]byte
	keys map[string]queue.ItemKey
	gids map[string][16]byte

	primary         int
	wal             []poWALRec
	envs            []partition.MutationEnvelope
	totalStaged     int
	commitSeq       int
	persistedCommit int
	failovers       int
	truncs          int

	unappliedCancels     []map[string]any
	claimScan            map[string]any
	unassignedStager     map[string]any
	provToInProgSplit    map[string]any
	batchRollbackPending map[string]any
	rolledBackItems      []map[string]any
	coldDelPending       map[int]map[string]any
	mutated              map[int]map[string]bool
	coldAckTomb          map[int]map[string]int

	obs []v2SpecObs
}

var (
	poItems    = []string{"k1", "k2", "k3"}
	poPointers = []string{"p1", "p2"}
)

func poNoSplit() map[string]any {
	return map[string]any{"active": false, "ptr": "none", "item": "none", "enqSeq": 0}
}

func poNoScan() map[string]any {
	return map[string]any{"active": false, "ptr": "none", "item": "none", "enqSeq": 0, "genBumped": false}
}

func poNoStager() map[string]any {
	return map[string]any{"active": false, "ptr": "none", "item": "none", "lost": false}
}

func newPOHarness(t *testing.T, seed int64) *poHarness {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	h := &poHarness{
		t:   t,
		ctx: context.Background(),
		clk: clk,
		ptrs: map[string]queue.PointerKey{
			"p1": makePtr(51, 51, 1),
			"p2": makePtr(51, 51, 2),
		},
		ids: map[string][]byte{
			"k1": []byte("po-k1"),
			"k2": []byte("po-k2"),
			"k3": []byte("po-k3"),
		},
		keys:                 make(map[string]queue.ItemKey, 3),
		gids:                 make(map[string][16]byte, 3),
		primary:              1,
		unappliedCancels:     make([]map[string]any, 0),
		claimScan:            poNoScan(),
		unassignedStager:     poNoStager(),
		provToInProgSplit:    poNoSplit(),
		batchRollbackPending: poNoSplit(),
		rolledBackItems:      make([]map[string]any, 0),
		coldDelPending:       map[int]map[string]any{1: poNoSplit(), 2: poNoSplit()},
		mutated: map[int]map[string]bool{
			1: {"k1": false, "k2": false, "k3": false},
			2: {"k1": false, "k2": false, "k3": false},
		},
		coldAckTomb: map[int]map[string]int{
			1: {"k1": 0, "k2": 0, "k3": 0},
			2: {"k1": 0, "k2": 0, "k3": 0},
		},
	}
	now := clk.NowMS()
	for i, k := range poItems {
		h.keys[k] = queue.HashItemID(h.ids[k])
		h.gids[k] = makeGroupID(now, uint64(i+1))
	}

	h.reps = map[int]*testReplica{
		1: newTestReplica(t, seed, clk, 51, 1, RolePrimary, func(c *Config) {
			c.DeferEngineApply = true
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				cp := env
				cp.Payload = bytes.Clone(env.Payload)
				h.envs = append(h.envs, cp)
				return nil
			}
		}),
		2: newTestReplica(t, seed+100, clk, 51, 1, RoleFollower, func(c *Config) {
			c.DeferEngineApply = true
		}),
	}
	return h
}

func (h *poHarness) ptrName(ptr queue.PointerKey) string {
	for nm, p := range h.ptrs {
		if p == ptr {
			return nm
		}
	}
	h.t.Fatalf("unknown pointer %+v", ptr)
	return "none"
}

func (h *poHarness) inspectReplica(r int, commitMuHeld bool) map[string]any {
	h.t.Helper()
	rep := h.reps[r]
	p := rep.part

	hot := make(map[string]map[string]int, len(poPointers))
	cold := make(map[string]map[string]int, len(poPointers))
	for _, pName := range poPointers {
		hot[pName] = map[string]int{"k1": 0, "k2": 0, "k3": 0}
		cold[pName] = map[string]int{"k1": 0, "k2": 0, "k3": 0}
		ptr := h.ptrs[pName]
		var qid uint64
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		if dh, d, ok := st.store.LookupByPointer(ptr); ok {
			qid = d.QueueID()
			_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
				for _, k := range poItems {
					if hi.ItemKey == h.keys[k] {
						hot[pName][k] = int(hi.EnqueueSeq)
					}
				}
				return true
			})
		}
		st.mu.Unlock()
		if qid != 0 {
			for _, k := range poItems {
				if ci, ok, err := p.cold.LookupByItemKey(h.ctx, qid, h.keys[k]); err == nil && ok {
					cold[pName][k] = int(ci.EnqueueSeq)
				}
			}
		}
	}

	inProg := make(map[string]map[string]any, len(poItems))
	itemCancel := make(map[string]int, len(poItems))
	coldAckTomb := make(map[string]int, len(poItems))
	mutated := make(map[string]bool, len(poItems))

	p.tracker.mu.Lock()
	for _, k := range poItems {
		if ent, ok := p.tracker.itemCancels[h.keys[k]]; ok {
			itemCancel[k] = int(ent.seq)
		} else {
			itemCancel[k] = 0
		}
	}
	p.tracker.mu.Unlock()

	for _, k := range poItems {
		if ip, ok := p.inProg.Get(h.keys[k]); ok {
			inProg[k] = map[string]any{
				"active": true,
				"ptr":    h.ptrName(ip.Pointer),
				"enqSeq": int(ip.EnqueueSeq),
				"isCold": ip.IsCold,
			}
		} else {
			inProg[k] = map[string]any{
				"active": false,
				"ptr":    "none",
				"enqSeq": 0,
				"isCold": false,
			}
		}
		coldAckTomb[k] = h.coldAckTomb[r][k]
		mutated[k] = h.mutated[r][k]
	}

	var (
		appIncomplete bool
		appliedSeq    int
		ckptSeq       int
	)
	if commitMuHeld {
		// Replica 1 holds its own commitMu during ApplyEnvelope; replica 2 is
		// completely idle during replica 1's apply, so avoid acquiring a second
		// same-rank commitMu on the same goroutine under -tags=lockrank.
		appIncomplete = p.applyErr != nil
		appliedSeq = int(p.appliedSeq)
		ckptSeq = int(p.checkpointSeq)
	} else {
		p.commitMu.Lock()
		appIncomplete = p.applyErr != nil
		appliedSeq = int(p.appliedSeq)
		ckptSeq = int(p.checkpointSeq)
		p.commitMu.Unlock()
	}

	return map[string]any{
		"appliedSeq":      appliedSeq,
		"ckptSeq":         ckptSeq,
		"applyIncomplete": appIncomplete,
		"hot":             hot,
		"cold":            cold,
		"inProg":          inProg,
		"itemCancel":      itemCancel,
		"coldAckTomb":     coldAckTomb,
		"mutated":         mutated,
		"coldDelPending":  h.coldDelPending[r],
	}
}

func (h *poHarness) observe(action string, params any) {
	h.observeLocked(action, params, false)
}

func (h *poHarness) observeLocked(action string, params any, commitMuHeld bool) {
	h.t.Helper()
	pri := h.reps[h.primary].part
	prov := make(map[string]map[string]any, len(poItems))
	for _, k := range poItems {
		if pe, ok := pri.prov.Lookup(h.keys[k]); ok {
			prov[k] = map[string]any{
				"active": true,
				"ptr":    h.ptrName(pe.Pointer),
				"enqSeq": int(pe.EnqueueSeq),
			}
		} else {
			prov[k] = map[string]any{
				"active": false,
				"ptr":    "none",
				"enqSeq": 0,
			}
		}
	}

	walCopy := make([]poWALRec, len(h.wal))
	copy(walCopy, h.wal)

	h.obs = append(h.obs, v2SpecObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"wal":                      walCopy,
			"totalStaged":              h.totalStaged,
			"primary":                  h.primary,
			"commitSeq":                h.commitSeq,
			"persistedCommit":          h.persistedCommit,
			"failovers":                h.failovers,
			"truncs":                   h.truncs,
			"unappliedCancels":         slices.Clone(h.unappliedCancels),
			"prov":                     prov,
			"claimScan":                maps.Clone(h.claimScan),
			"unassignedStager":         maps.Clone(h.unassignedStager),
			"provToInProgSplit":        maps.Clone(h.provToInProgSplit),
			"batchRollbackPending":     maps.Clone(h.batchRollbackPending),
			"rolledBackItems":          slices.Clone(h.rolledBackItems),
			"doubleLeaseBad":           false,
			"ackResurrectBad":          false,
			"claimedRolledBackBad":     false,
			"coldWriteBad":             false,
			"ckptOrSnapAfterIncompBad": false,
			"rep": []any{
				h.inspectReplica(1, commitMuHeld),
				h.inspectReplica(2, commitMuHeld),
			},
		},
	})
}

func (h *poHarness) advanceCommitAndPersist() {
	h.t.Helper()
	for h.commitSeq < len(h.wal) {
		h.commitSeq++
		h.observe("AdvanceCommit", nil)
	}
	if h.persistedCommit < h.commitSeq {
		h.persistedCommit = h.commitSeq
		h.observe("AdvancePersistedCommit", nil)
	}
}

func (h *poHarness) applyNext(r int) {
	h.t.Helper()
	rep := h.reps[r]
	nextIdx := int(rep.part.AppliedSeq())
	require.Less(h.t, nextIdx, h.commitSeq)
	env := h.envs[nextIdx]
	rec := h.wal[nextIdx]

	// Check if this Ack is for a cold item on replica r.
	var ackCold bool
	if rec.Kind == "Ack" {
		if ip, ok := rep.part.inProg.Get(h.keys[rec.Item]); ok && ip.IsCold {
			ackCold = true
		}
	}

	require.NoError(h.t, rep.part.ApplyEnvelope(h.ctx, env))

	if rec.Kind == "Ack" && ackCold {
		if rec.EnqSeq > h.coldAckTomb[r][rec.Item] {
			h.coldAckTomb[r][rec.Item] = rec.EnqSeq
		}
	}
	if rec.Kind == "CancelItem" && r == h.primary {
		seq := nextIdx + 1
		kept := h.unappliedCancels[:0]
		for _, c := range h.unappliedCancels {
			if c["cancelSeq"].(int) > seq {
				kept = append(kept, c)
			}
		}
		h.unappliedCancels = kept
	}
	if ackCold {
		// ApplyNext(r) + FinishColdDelete(r) run inside one ApplyEnvelope call.
		h.observe("FinishColdDelete", []any{r})
		return
	}
	h.observe("ApplyNext", []any{r})
}

func TestQueueV2PipelineOrderConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	t.Run("StagedCancelProvConfirmColdAckTruncateAndFailover", func(t *testing.T) {
		h := newPOHarness(t, 7101)
		h.observe("", nil)

		// 1. StageEnqueue(p1, k1) on Primary (seq 1).
		pri := h.reps[1].part
		_, err := pri.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k1"], GroupID: h.gids["k1"],
			AtMS: h.clk.NowMS(), Payload: bytes.Repeat([]byte("A"), 256),
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "Enqueue", Item: "k1", Ptr: "p1", EnqSeq: 1})
		h.totalStaged++
		h.observe("StageEnqueue", []any{"p1", "k1"})

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 2. Spill k1 to cold on Primary ONLY (asymmetric tiering: Primary cold, Follower hot!).
		require.Greater(t, pri.TryReclaimBytes(1<<20), int64(0))
		h.observe("SpillToCold", []any{1, "p1", "k1"})

		// 3. Provisional claim k1 on Primary -> prov -> inProg via ConfirmLease.
		cl, err := pri.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["p1"], MaxItems: 1, Provisional: true, LeaseTTLMS: 30_000, ClientID: "w1",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		provTok := cl.Items[0].Token
		h.observe("ClaimBatchProvisional", []any{"p1", "k1"})

		// Overlapping claim while prov is held must return 0 items (no double-lease).
		overlap, err := pri.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["p1"], MaxItems: 1, Provisional: true, LeaseTTLMS: 30_000, ClientID: "w2",
		})
		require.NoError(t, err)
		require.Empty(t, overlap.Items)

		_, err = pri.ConfirmLease(h.ctx, ConfirmLeaseReq{
			ItemKey: h.keys["k1"], Token: provTok, LeaseTTLMS: 30_000, ClientID: "w1",
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "ConfirmLease", Item: "k1", Ptr: "p1", EnqSeq: 1})
		h.totalStaged++
		h.observe("StageConfirmLease", []any{"k1"})

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 4. StageAck(k1) (seq 3): cold delete on Primary (split-lock ApplyNext + FinishColdDelete),
		// hot delete on Follower.
		ip1, okIP := pri.inProg.Get(h.keys["k1"])
		require.True(t, okIP, "k1 must be inProg after ConfirmLease apply")
		require.NoError(t, pri.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.keys["k1"], Token: ip1.Token, ClientID: "w1",
		}))
		h.wal = append(h.wal, poWALRec{Kind: "Ack", Item: "k1", Ptr: "p1", EnqSeq: 1})
		h.totalStaged++
		h.observe("StageAck", []any{"k1"})

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 5. Enqueue k2 on p2 (seq 4), commit & apply on both replicas.
		_, err = pri.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p2"], ItemID: h.ids["k2"], GroupID: h.gids["k2"],
			AtMS: h.clk.NowMS(), Payload: bytes.Repeat([]byte("B"), 256),
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "Enqueue", Item: "k2", Ptr: "p2", EnqSeq: 4})
		h.totalStaged++
		h.observe("StageEnqueue", []any{"p2", "k2"})

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 6. StageCancelItem(k2) (seq 5) WITHOUT applying yet: verify real ClaimBatch
		// refuses to stage a Claim for k2 while CancelItem(k2) is unapplied (NoClaimAfterCancelInWAL)!
		require.NoError(t, pri.CancelItem(h.ctx, queue.CancelItemReq{
			Pointer: h.ptrs["p2"], ItemIDHash: h.keys["k2"], GroupID: h.gids["k2"],
		}))
		h.wal = append(h.wal, poWALRec{Kind: "CancelItem", Item: "k2", Ptr: "none", EnqSeq: 0})
		h.totalStaged++
		h.unappliedCancels = append(h.unappliedCancels, map[string]any{"item": "k2", "cancelSeq": 5})
		h.observe("StageCancelItem", []any{"k2"})

		blockedClaim, err := pri.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["p2"], MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w3",
		})
		require.NoError(t, err)
		require.Empty(t, blockedClaim.Items, "staged unapplied cancel must block ClaimBatch")
		require.True(t, blockedClaim.RetrySelection)
		require.Len(t, h.envs, 5, "blocked ClaimBatch must not stage any WAL envelope")

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 7. Stage uncommitted Enqueue(p1, k3) (seq 6) -> RegisterUnassignedEnqueue(p2, k2)
		// -> TruncateUnapplied (real TruncateUncommitted!) drops seq 6 while preserving unassigned stager
		// -> StageRegisteredEnqueue stages (p2, k2) at seq 6!
		_, err = pri.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k3"], GroupID: h.gids["k3"],
			AtMS: h.clk.NowMS(), Payload: bytes.Repeat([]byte("C"), 256),
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "Enqueue", Item: "k3", Ptr: "p1", EnqSeq: 6})
		h.totalStaged++
		h.observe("StageEnqueue", []any{"p1", "k3"})

		// Register unassigned pending entry (seq = 0) before TruncateUncommitted.
		pri.commitMu.Lock()
		unassigned := &queuedEnvelope{
			enqItemKeys:        []queue.ItemKey{h.keys["k2"]},
			enqItemKeysChecked: true,
		}
		pri.pendingQueue = append(pri.pendingQueue, unassigned)
		pri.commitMu.Unlock()
		h.unassignedStager = map[string]any{"active": true, "ptr": "p2", "item": "k2", "lost": false}
		h.observe("RegisterUnassignedEnqueue", []any{"p2", "k2"})

		// Real TruncateUncommitted drops seq 6 but preserves unassigned (seq == 0)!
		pri.TruncateUncommitted()
		pri.commitMu.Lock()
		stillPresent := slices.Contains(pri.pendingQueue, unassigned)
		// Remove test placeholder now that we verified TruncateUncommitted kept it,
		// then stage the real Enqueue(p2, k2) at seq 6.
		if idx := slices.Index(pri.pendingQueue, unassigned); idx >= 0 {
			pri.pendingQueue = append(pri.pendingQueue[:idx], pri.pendingQueue[idx+1:]...)
		}
		pri.commitMu.Unlock()
		require.True(t, stillPresent, "TruncateUncommitted must preserve unassigned (seq=0) pending entries")
		h.wal = h.wal[:h.commitSeq]
		h.envs = h.envs[:h.commitSeq]
		h.truncs++
		h.observe("TruncateUnapplied", nil)

		_, err = pri.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p2"], ItemID: h.ids["k2"], GroupID: h.gids["k2"],
			AtMS: h.clk.NowMS(), Payload: bytes.Repeat([]byte("D"), 256),
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "Enqueue", Item: "k2", Ptr: "p2", EnqSeq: 6})
		h.totalStaged++
		h.unassignedStager = poNoStager()
		h.observe("StageRegisteredEnqueue", nil)

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		// 8. Checkpoint(1) (prunes coldAckTomb & safe itemCancel) + PromoteFollower (1 -> 2).
		_, err = pri.Checkpoint(h.ctx)
		require.NoError(t, err)
		h.coldAckTomb[1]["k1"] = 0
		h.observe("Checkpoint", []any{1})

		pri.SetRole(RoleFollower)
		h.reps[2].part.SetRole(RolePrimary)
		h.primary = 2
		h.failovers++
		h.observe("PromoteFollower", nil)

		// Hidden budget = 1 ONLY for the single split-lock cold Ack (ApplyNext + FinishColdDelete).
		requireV2SpecConform(t, bin, "QueueV2PipelineOrder_StagedCancelConfirmTruncateFailover",
			"QueueV2PipelineOrder.tla", "QueueV2PipelineOrder_Conformance.cfg", 1, h.obs)

		// Negative control: corrupt trace claiming k2 at seq 6 AFTER CancelItem(k2) at seq 5
		// with enqSeq=4 <= 5 violates NoClaimAfterCancelInWAL!
		bad := cloneV2SpecTrace(t, h.obs[:16])
		bad = append(bad, v2SpecObs{
			Action: "StageClaimHot",
			Params: []any{"p2", "k2"},
			State: map[string]any{
				"wal": append(append([]poWALRec(nil), h.wal[:5]...), poWALRec{
					Kind: "Claim", Item: "k2", Ptr: "p2", EnqSeq: 4,
				}),
			},
		})
		requireV2SpecConformRejected(t, bin, "QueueV2PipelineOrder_NegClaimAfterCancel",
			"QueueV2PipelineOrder.tla", "QueueV2PipelineOrder_Conformance.cfg", 1, bad)
	})

	t.Run("EnqueueBatchRollbackColdMutateGenAndApplyIncompleteBlocksCheckpoint", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		h := newPOHarness(t, 7102)
		h.ctx = ctx
		h.observe("", nil)

		pri := h.reps[1].part
		now := h.clk.NowMS()

		// 1. Pre-populate k1 on p1 (seq 1) and spill to cold on Primary so AnyColdOnPtr(1, p1) is TRUE.
		_, err := pri.Enqueue(ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k1"], GroupID: h.gids["k1"],
			AtMS: now, Payload: bytes.Repeat([]byte("S"), 256),
		})
		require.NoError(t, err)
		h.wal = append(h.wal, poWALRec{Kind: "Enqueue", Item: "k1", Ptr: "p1", EnqSeq: 1})
		h.totalStaged++
		h.observe("StageEnqueue", []any{"p1", "k1"})

		h.advanceCommitAndPersist()
		h.applyNext(1)
		h.applyNext(2)

		require.Greater(t, pri.TryReclaimBytes(1<<20), int64(0))
		h.observe("SpillToCold", []any{1, "p1", "k1"})

		// 2. Stage OpEnqueueBatch (seq 2) with child 0 = k2 direct-cold (earlier due)
		// and child 1 failing mid-apply via batchFailOnNthErrCtx -> triggers rollback!
		child0Req := queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k2"], GroupID: h.gids["k2"],
			AtMS: now + DefaultDirectColdLeadMS + 10_000, Payload: bytes.Repeat([]byte("R"), 256),
		}
		child1Req := queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k3"], GroupID: h.gids["k3"],
			AtMS: now + DefaultDirectColdLeadMS + 20_000, Payload: bytes.Repeat([]byte("F"), 256),
		}
		batchEnv, err := EncodeEnvelope(51, 1, 2, []WALOp{{
			Kind:  OpEnqueueBatch,
			NowMS: now,
			Items: []WALOp{
				makeEnqueueWALOp(child0Req, h.keys["k2"], now),
				makeEnqueueWALOp(child1Req, h.keys["k3"], now),
			},
		}})
		require.NoError(t, err)
		h.envs = append(h.envs, batchEnv)
		h.wal = append(h.wal, poWALRec{Kind: "EnqueueBatch", Item: "k2", Ptr: "p1", EnqSeq: 2})
		h.totalStaged++
		h.observe("StageEnqueueBatch", []any{"p1", "k2"})

		h.advanceCommitAndPersist()

		// Advance clock so child 0 (k2) is due if scanned mid-batch before rollback.
		h.clk.Advance(time.Duration(DefaultDirectColdLeadMS+30_000) * time.Millisecond)

		var obsMu sync.Mutex
		claimScanned := make(chan struct{})
		rollbackDone := make(chan struct{})
		claimErr := make(chan error, 1)
		claimResp := make(chan ClaimBatchResp, 1)

		genBefore := pri.coldMutateGenFor(h.ptrs["p1"])
		bctx := &batchFailOnNthErrCtx{
			Context: ctx,
			failOn:  2,
			onBefore: func() {
				require.NoError(t, h.reps[1].cstore.FlushSpillBuffers(ctx))
				// Observe ApplyBatchStartRollback: child 0 is materialized in coldstore!
				obsMu.Lock()
				h.batchRollbackPending = map[string]any{"active": true, "ptr": "p1", "item": "k2", "enqSeq": 2}
				h.observeLocked("ApplyBatchStartRollback", nil, true)
				obsMu.Unlock()

				go func() {
					claimCtx := &interruptReadCtx{
						Context: ctx,
						before: func() {
							obsMu.Lock()
							h.claimScan = map[string]any{
								"active": true, "ptr": "p1", "item": "k2", "enqSeq": 2, "genBumped": false,
							}
							h.observeLocked("ClaimBatchColdScan", []any{"p1", "k2"}, true)
							obsMu.Unlock()
							close(claimScanned)
							<-rollbackDone
						},
					}
					resp, cerr := pri.ClaimBatch(claimCtx, ClaimBatchReq{
						Pointer: h.ptrs["p1"], MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "racer",
					})
					claimErr <- cerr
					claimResp <- resp
				}()
				<-claimScanned
			},
		}

		// Execute real ApplyEnvelope -> rolls back child 0, bumps coldMutateGen, sets applyIncomplete.
		applyErr := pri.ApplyEnvelope(bctx, batchEnv)
		require.ErrorIs(t, applyErr, context.Canceled)
		genAfter := pri.coldMutateGenFor(h.ptrs["p1"])
		require.Greater(t, genAfter, genBefore, "OpEnqueueBatch rollback must bump coldMutateGen")

		// Observe ApplyBatchFinishRollback BEFORE applyIncomplete latches the replica
		// in the spec (in Go, ApplyEnvelope sets applyErr right after rollback).
		// Check real dropStaleClaimsLocked independently of applyErr first!
		pri.commitMu.Lock()
		savedApplyErr := pri.applyErr
		pri.applyErr = nil
		pri.commitMu.Unlock()

		h.batchRollbackPending = poNoSplit()
		h.rolledBackItems = append(h.rolledBackItems, map[string]any{"item": "k2", "enqSeq": 2})
		h.claimScan["genBumped"] = true
		h.observe("ApplyBatchFinishRollback", nil)

		// Verify real dropStaleClaimsLocked drops the rolled-back scan via coldMutateGen!
		pri.commitMu.Lock()
		qid, hasQID := pri.LookupQueueID(h.ptrs["p1"])
		require.True(t, hasQID)
		sel := &claimSelection{
			qid:        qid,
			coldMutGen: genBefore,
			live: []dueCandidate{{
				atMS:       child0Req.AtMS,
				itemKey:    h.keys["k2"],
				enqueueSeq: 2,
				isCold:     true,
			}},
		}
		derr := pri.dropStaleClaimsLocked(ctx, []WALOp{{
			Kind: OpClaim, Pointer: h.ptrs["p1"], ItemKey: h.keys["k2"], AtMS: child0Req.AtMS, EnqueueSeq: 2,
		}}, sel)
		pri.applyErr = savedApplyErr
		pri.commitMu.Unlock()
		require.NoError(t, derr)
		require.Empty(t, sel.live, "dropStaleClaimsLocked must drop rolled-back k2 via coldMutateGen")

		close(rollbackDone)
		resp := <-claimResp
		<-claimErr
		for _, it := range resp.Items {
			require.NotEqual(t, h.keys["k2"], it.ItemKey, "rolled-back k2 must never be claimed")
		}

		// Observe StageClaimFromColdScan (rejected cleanly, wal unchanged) BEFORE ApplyMidFailure.
		pri.commitMu.Lock()
		pri.applyErr = nil
		pri.commitMu.Unlock()
		h.claimScan = poNoScan()
		h.observe("StageClaimFromColdScan", nil)

		// Restore real applyErr latched by failed ApplyEnvelope -> ApplyMidFailure(1)!
		pri.commitMu.Lock()
		pri.applyErr = savedApplyErr
		pri.commitMu.Unlock()
		require.Error(t, savedApplyErr, "failed OpEnqueueBatch ApplyEnvelope must latch applyErr")
		h.observe("ApplyMidFailure", []any{1})

		// Verify real Checkpoint is blocked by ErrApplyIncomplete!
		_, ckptErr := pri.Checkpoint(ctx)
		require.ErrorIs(t, ckptErr, ErrApplyIncomplete)

		requireV2SpecConform(t, bin, "QueueV2PipelineOrder_BatchRollbackAndApplyIncomplete",
			"QueueV2PipelineOrder.tla", "QueueV2PipelineOrder_Conformance.cfg", 0, h.obs)

		// Negative control: Checkpoint succeeding after ApplyMidFailure violates
		// ApplyIncompleteBlocksCheckpointAndSnapshot!
		bad := cloneV2SpecTrace(t, h.obs)
		bad = append(bad, v2SpecObs{
			Action: "Checkpoint",
			Params: []any{1},
			State: map[string]any{
				"ckptOrSnapAfterIncompBad": true,
			},
		})
		requireV2SpecConformRejected(t, bin, "QueueV2PipelineOrder_NegCheckpointAfterApplyIncomplete",
			"QueueV2PipelineOrder.tla", "QueueV2PipelineOrder_Conformance.cfg", 0, bad)
	})
}

// =============================================================================
// 2. QueueV2ColdTombstoneGC.tla conformance (-hidden 0, zero -stutter, zero wildcards)
// =============================================================================

type gcEnqEntry struct {
	Item     string `json:"item"`
	Ptr      string `json:"ptr"`
	Run      string `json:"run"`
	EnqSeq   int    `json:"enqSeq"`
	Canceled bool   `json:"canceled"`
}

type gcRow struct {
	Item   string `json:"item"`
	Ptr    string `json:"ptr"`
	Run    string `json:"run"`
	EnqSeq int    `json:"enqSeq"`
}

type gcColdLogRow struct {
	Item   string `json:"item"`
	EnqSeq int    `json:"enqSeq"`
}

type gcHarness struct {
	t      *testing.T
	ctx    context.Context
	clk    *sim.SimClock
	baseMS int64
	rep    *testReplica

	ptrs     map[string]queue.PointerKey
	ids      map[string][]byte
	keys     map[string]queue.ItemKey
	keyToID  map[queue.ItemKey]string
	runs     map[string][16]byte
	runToKey map[[16]byte]string
	runTSMS  map[string]int64

	seq                   int
	ckpts                 int
	enqLog                []gcEnqEntry
	itemMetaBySeq         map[int]gcRow
	reader                map[string]any
	readerClaimedCanceled bool
	ckptCutID             string
	pebbleCutID           string
	coldLogCutID          string
	restoredCut           map[string]any
	obs                   []v2SpecObs
}

var (
	gcItems    = []string{"k1", "k2", "k3"}
	gcPointers = []string{"p1", "p2"}
)

func gcNoReader() map[string]any {
	return map[string]any{
		"active": false, "item": "none", "ptr": "none", "run": "none", "enqSeq": 0, "genBumped": false,
	}
}

func newGCHarness(t *testing.T, seed int64) *gcHarness {
	t.Helper()
	base := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(base)
	baseMS := clk.NowMS()

	r := newTestReplica(t, seed, clk, 52, 1, RolePrimary, nil)
	// Disable auto-SST flush so FlushPendingSST is observed explicitly as its own step.
	r.cstore.Close()
	cs, err := coldstore.Open(coldstore.Config{
		SingleCut:           true,
		ColdLog:             r.clog,
		Index:               r.idxSpy,
		Clock:               clk,
		DirectColdLeadMS:    DefaultDirectColdLeadMS,
		DisableAutoSSTFlush: true,
	})
	require.NoError(t, err)
	r.cstore = cs
	_ = r.part.Close()
	r.part, err = Open(context.Background(), Config{
		PartitionID:      52,
		OwnershipEpoch:   1,
		Role:             RolePrimary,
		ColdStore:        cs,
		Index:            r.idxSpy,
		FS:               r.fsSpy,
		Clock:            clk,
		ReadySink:        r.sink,
		DirectColdLeadMS: DefaultDirectColdLeadMS,
	})
	require.NoError(t, err)

	h := &gcHarness{
		t:      t,
		ctx:    context.Background(),
		clk:    clk,
		baseMS: baseMS,
		rep:    r,
		ptrs: map[string]queue.PointerKey{
			"p1": makePtr(52, 52, 1),
			"p2": makePtr(52, 52, 2),
		},
		ids: map[string][]byte{
			"k1": []byte("gc-k1"),
			"k2": []byte("gc-k2"),
			"k3": []byte("gc-k3"),
		},
		keys:          make(map[string]queue.ItemKey, 3),
		keyToID:       make(map[queue.ItemKey]string, 3),
		runTSMS:       map[string]int64{"r1": baseMS + 1000, "r2": baseMS + 2000},
		runs:          make(map[string][16]byte, 2),
		runToKey:      make(map[[16]byte]string, 2),
		enqLog:        make([]gcEnqEntry, 0),
		itemMetaBySeq: make(map[int]gcRow),
		reader:        gcNoReader(),
		ckptCutID:     "none",
		pebbleCutID:   "none",
		coldLogCutID:  "none",
		restoredCut:   map[string]any{"valid": false, "ckpt": "none", "pebble": "none", "coldLog": "none"},
	}
	for _, k := range gcItems {
		hk := queue.HashItemID(h.ids[k])
		h.keys[k] = hk
		h.keyToID[hk] = k
	}
	h.runs["r1"] = makeGroupID(h.runTSMS["r1"], 1)
	h.runs["r2"] = makeGroupID(h.runTSMS["r2"], 2)
	h.runToKey[h.runs["r1"]] = "r1"
	h.runToKey[h.runs["r2"]] = "r2"
	return h
}

func (h *gcHarness) readRawSSTAndPending() (pending []gcRow, sst []gcRow, coldLog []gcColdLogRow) {
	h.t.Helper()
	p := h.rep.part
	sstSeen := make(map[int]bool)

	// Scan raw Pebble 0x7B keys for persisted SST rows AND verify their physical
	// ColdLog payloads remain readable until GC reclaims them.
	it, err := h.rep.memPart.NewIter([]byte{coldstore.FamilyExactItem}, []byte{coldstore.FamilyExactItem + 1})
	require.NoError(h.t, err)
	for ok := it.First(); ok; ok = it.Next() {
		itemKey, enqSeq, derr := coldstore.DecodeExactItemKey(it.LogicalKey())
		require.NoError(h.t, derr)
		if _, known := h.keyToID[itemKey]; !known {
			continue
		}
		ev, verr := coldstore.DecodeExactItemVal(it.Value())
		require.NoError(h.t, verr)
		if meta, ok := h.itemMetaBySeq[int(enqSeq)]; ok {
			sst = append(sst, meta)
			sstSeen[int(enqSeq)] = true
			if lease, perr := h.rep.cstore.ReadPayloadBatch(h.ctx, 1, []coldlog.PayloadRef{ev.Ref}); perr == nil {
				require.NotEmpty(h.t, lease.Payload(0))
				lease.Release()
				coldLog = append(coldLog, gcColdLogRow{Item: meta.Item, EnqSeq: int(enqSeq)})
			}
		}
	}
	require.NoError(h.t, it.Error())
	_ = it.Close()

	// Any cold row known to coldstore (ResolveExactItem) that is NOT yet in raw
	// Pebble 0x7B is in pendingDelta; verify its ColdLog payload is also readable.
	for _, pName := range gcPointers {
		qid, ok := p.LookupQueueID(h.ptrs[pName])
		if !ok {
			continue
		}
		for enqSeq, meta := range h.itemMetaBySeq {
			if meta.Ptr != pName || sstSeen[enqSeq] {
				continue
			}
			ref, exists, rerr := h.rep.cstore.ResolveExactItem(h.ctx, qid, h.keys[meta.Item], uint64(enqSeq))
			require.NoError(h.t, rerr)
			if !exists {
				continue
			}
			if lease, perr := h.rep.cstore.ReadPayloadBatch(h.ctx, 1, []coldlog.PayloadRef{ref}); perr == nil {
				require.NotEmpty(h.t, lease.Payload(0))
				lease.Release()
				coldLog = append(coldLog, gcColdLogRow{Item: meta.Item, EnqSeq: int(enqSeq)})
			}
			pending = append(pending, meta)
		}
	}
	if pending == nil {
		pending = []gcRow{}
	}
	if sst == nil {
		sst = []gcRow{}
	}
	if coldLog == nil {
		coldLog = []gcColdLogRow{}
	}
	return pending, sst, coldLog
}

func (h *gcHarness) observe(action string, params any) {
	h.t.Helper()
	p := h.rep.part

	// Read real hotRows directly from Partition stripes.
	hotRows := make([]gcRow, 0)
	for _, pName := range gcPointers {
		ptr := h.ptrs[pName]
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		if dh, _, ok := st.store.LookupByPointer(ptr); ok {
			_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
				if name, known := h.keyToID[hi.ItemKey]; known {
					hotRows = append(hotRows, gcRow{
						Item:   name,
						Ptr:    pName,
						Run:    h.runToKey[hi.GroupID],
						EnqSeq: int(hi.EnqueueSeq),
					})
				}
				return true
			})
		}
		st.mu.Unlock()
	}

	pending, sst, coldLog := h.readRawSSTAndPending()

	// Read real itemCancels, pointerCancels, bulkCancels directly from Partition tracker!
	itemCancels := make(map[string]map[string]any, len(gcItems))
	pointerCancels := make(map[string]int, len(gcPointers))
	bulkCancels := make([]map[string]any, 0)

	p.tracker.mu.Lock()
	for _, k := range gcItems {
		if ent, ok := p.tracker.itemCancels[h.keys[k]]; ok {
			itemCancels[k] = map[string]any{"seq": int(ent.seq), "shadowOnly": ent.shadowOnly}
		} else {
			itemCancels[k] = map[string]any{"seq": 0, "shadowOnly": false}
		}
	}
	for _, pName := range gcPointers {
		if ent, ok := p.tracker.pointerCancels[h.ptrs[pName]]; ok {
			pointerCancels[pName] = int(ent.seq)
		} else {
			pointerCancels[pName] = 0
		}
	}
	for _, bc := range p.tracker.bulkCancels {
		startTS := 1
		if bc.StartMS >= h.runTSMS["r2"] {
			startTS = 2
		}
		endTS := 1
		if bc.EndMS >= h.runTSMS["r2"] {
			endTS = 2
		}
		bulkCancels = append(bulkCancels, map[string]any{
			"startTS": startTS,
			"endTS":   endTS,
			"maxSeq":  int(bc.MaxSeq),
		})
	}
	p.tracker.mu.Unlock()

	enqCopy := make([]gcEnqEntry, len(h.enqLog))
	copy(enqCopy, h.enqLog)

	h.obs = append(h.obs, v2SpecObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"seq":                   h.seq,
			"ckpts":                 h.ckpts,
			"enqLog":                enqCopy,
			"hotRows":               hotRows,
			"pendingDelta":          pending,
			"sstRows":               sst,
			"coldLogRows":           coldLog,
			"itemCancels":           itemCancels,
			"pointerCancels":        pointerCancels,
			"bulkCancels":           bulkCancels,
			"groupHashCancels":      map[string]int{"1": 0},
			"reader":                maps.Clone(h.reader),
			"readerClaimedCanceled": h.readerClaimedCanceled,
			"ckptCutID":             h.ckptCutID,
			"pebbleCutID":           h.pebbleCutID,
			"coldLogCutID":          h.coldLogCutID,
			"restoredCut":           maps.Clone(h.restoredCut),
		},
	})
}

func TestQueueV2ColdTombstoneGCConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	t.Run("ScopeCancelsOffLockColdReaderGCPruneAndCutRestore", func(t *testing.T) {
		h := newGCHarness(t, 7201)
		h.observe("", nil)

		p := h.rep.part
		now := h.clk.NowMS()

		// 1. EnqueueHot(k1, p1, r1) (seq 1) and EnqueueDirectCold(k2, p2, r2) (seq 2).
		r1Resp, err := p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k1"], GroupID: h.runs["r1"],
			AtMS: now, Payload: bytes.Repeat([]byte("H"), 256),
		})
		require.NoError(t, err)
		require.False(t, r1Resp.DirectCold)
		h.seq = int(r1Resp.Seq)
		h.enqLog = append(h.enqLog, gcEnqEntry{Item: "k1", Ptr: "p1", Run: "r1", EnqSeq: h.seq})
		h.itemMetaBySeq[h.seq] = gcRow{Item: "k1", Ptr: "p1", Run: "r1", EnqSeq: h.seq}
		h.observe("EnqueueHot", []any{"k1", "p1", "r1"})

		r2Resp, err := p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p2"], ItemID: h.ids["k2"], GroupID: h.runs["r2"],
			AtMS: now + DefaultDirectColdLeadMS + 10_000, Payload: bytes.Repeat([]byte("C"), 256),
		})
		require.NoError(t, err)
		require.True(t, r2Resp.DirectCold)
		h.seq = int(r2Resp.Seq)
		h.enqLog = append(h.enqLog, gcEnqEntry{Item: "k2", Ptr: "p2", Run: "r2", EnqSeq: h.seq})
		h.itemMetaBySeq[h.seq] = gcRow{Item: "k2", Ptr: "p2", Run: "r2", EnqSeq: h.seq}
		h.observe("EnqueueDirectCold", []any{"k2", "p2", "r2"})

		// 2. FlushPendingSST: ingest k2 into Pebble SSTs (0x79 + 0x7B).
		require.NoError(t, h.rep.cstore.FlushSpillBuffers(h.ctx))
		_, err = h.rep.cstore.FlushPendingSST(h.ctx)
		require.NoError(t, err)
		h.observe("FlushPendingSST", nil)

		// 3. CancelGroup(r1) (seq 3): cancels hot k1 of r1; sibling cold r2 (k2) stays completely live!
		require.NoError(t, p.CancelGroup(h.ctx, queue.CancelGroupReq{GroupID: h.runs["r1"]}))
		h.seq = int(p.AppliedSeq())
		for i := range h.enqLog {
			if h.enqLog[i].Run == "r1" && h.enqLog[i].EnqSeq <= h.seq {
				h.enqLog[i].Canceled = true
			}
		}
		h.observe("CancelGroup", []any{"r1"})

		// 4. Off-lock cold reader takes k2 (snapshots coldMutateGen BEFORE BulkCancel + GC + Checkpoint prune!).
		// Advance clock so k2 is due, then snapshot coldMutateGen & verify k2 is visible to cold scan.
		h.clk.Advance(time.Duration(DefaultDirectColdLeadMS+20_000) * time.Millisecond)
		qid2, hasQID2 := p.LookupQueueID(h.ptrs["p2"])
		require.True(t, hasQID2)
		readerGen := p.coldMutateGenFor(h.ptrs["p2"])
		dueItems, err := h.rep.cstore.ScanDueOrder(h.ctx, qid2, h.clk.NowMS(), 8)
		require.NoError(t, err)
		require.Len(t, dueItems, 1)
		require.Equal(t, h.keys["k2"], dueItems[0].ItemKey)
		h.reader = map[string]any{
			"active": true, "item": "k2", "ptr": "p2", "run": "r2",
			"enqSeq": int(dueItems[0].EnqueueSeq), "genBumped": false,
		}
		// ReaderTake quantifies over state-dependent AllColdRows in the spec;
		// emit unnamed state-verified observation (zero -stutter, zero wildcards).
		h.observe("", nil)

		// 5. BulkCancel([2, 2]) (seq 4): cancels r2 lazily (k2 stays in sstRows until GC sweeps it!).
		require.NoError(t, p.BulkCancel(h.ctx, queue.BulkCancelReq{
			GroupScope: h.ptrs["p2"].Scope.L4,
			StartMS:    h.runTSMS["r2"],
			EndMS:      h.runTSMS["r2"],
		}))
		h.seq = int(p.AppliedSeq())
		for i := range h.enqLog {
			if h.enqLog[i].Run == "r2" && h.enqLog[i].EnqSeq <= h.seq {
				h.enqLog[i].Canceled = true
			}
		}
		h.observe("BulkCancel", []any{2, 2})

		// 6. Checkpoint #1 (Single-Cut commits BulkCancel & reconciles dirty cold rows +
		// prunes obsolete bulkCancel tombstone + bumps coldMutateGen!).
		ckpt1, err := p.Checkpoint(h.ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(ckpt1.CheckpointSeq), h.rep.cstore.AppliedCutSeq())
		require.Greater(t, p.coldMutateGenFor(h.ptrs["p2"]), readerGen, "Checkpoint pruning must bump coldMutateGen")
		// RunMaintenanceGC sweeps any remaining canceled segments & ColdLog payloads.
		h.clk.Advance(time.Second)
		for range 2 {
			_, err = h.rep.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
				RelocateLiveRatio:   1,
				RelocateIdleAge:     time.Nanosecond,
				MaxRelocateSegments: 8,
				SealIdleAge:         time.Nanosecond,
			})
			require.NoError(t, err)
		}
		_, stillInCold, err := h.rep.cstore.ResolveExactItem(h.ctx, qid2, h.keys["k2"], uint64(dueItems[0].EnqueueSeq))
		require.NoError(t, err)
		require.False(t, stillInCold, "canceled k2 must be swept from SSTs")
		h.ckpts++
		h.ckptCutID, h.pebbleCutID, h.coldLogCutID = "cutA", "cutA", "cutA"
		h.reader["genBumped"] = true
		h.observe("Checkpoint", nil)

		// 7. ReaderConfirmClaim: off-lock reader resumes with stale readerGen under commitMu;
		// dropStaleClaimsLocked sees coldMutateGen changed, re-reads index, sees k2 gone, and drops it!
		p.commitMu.Lock()
		sel := &claimSelection{
			qid:        qid2,
			coldMutGen: readerGen,
			live: []dueCandidate{{
				atMS:       dueItems[0].AtMS,
				itemKey:    h.keys["k2"],
				enqueueSeq: dueItems[0].EnqueueSeq,
				isCold:     true,
			}},
		}
		derr := p.dropStaleClaimsLocked(h.ctx, []WALOp{{
			Kind: OpClaim, Pointer: h.ptrs["p2"], ItemKey: h.keys["k2"],
			AtMS: dueItems[0].AtMS, EnqueueSeq: dueItems[0].EnqueueSeq,
		}}, sel)
		p.commitMu.Unlock()
		require.NoError(t, derr)
		require.Empty(t, sel.live, "off-lock cold reader must NOT claim canceled+pruned k2")
		h.reader = gcNoReader()
		h.observe("ReaderConfirmClaim", nil)

		// 8. Re-enqueue direct-cold k3 (point-in-time cancel never blocks future enqueue!),
		// FlushPendingSST -> Checkpoint #2 (makes k3 a pre-cut SST row) -> CancelPointer(p1)
		// (lazy pointer cancel while k3 stays in raw Pebble SSTs) -> Checkpoint #3 + GC sweeps k3
		// and prunes pointerCancel!
		r3Resp, err := p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.ids["k3"], GroupID: h.runs["r1"],
			AtMS: h.clk.NowMS() + DefaultDirectColdLeadMS + 10_000, Payload: bytes.Repeat([]byte("K"), 256),
		})
		require.NoError(t, err)
		require.True(t, r3Resp.DirectCold)
		h.seq = int(r3Resp.Seq)
		h.enqLog = append(h.enqLog, gcEnqEntry{Item: "k3", Ptr: "p1", Run: "r1", EnqSeq: h.seq})
		h.itemMetaBySeq[h.seq] = gcRow{Item: "k3", Ptr: "p1", Run: "r1", EnqSeq: h.seq}
		h.observe("EnqueueDirectCold", []any{"k3", "p1", "r1"})

		require.NoError(t, h.rep.cstore.FlushSpillBuffers(h.ctx))
		_, err = h.rep.cstore.FlushPendingSST(h.ctx)
		require.NoError(t, err)
		h.observe("FlushPendingSST", nil)

		// Checkpoint #2 commits k3 as a pre-cut SST row (cutB).
		_, err = p.Checkpoint(h.ctx)
		require.NoError(t, err)
		h.ckpts++
		h.ckptCutID, h.pebbleCutID, h.coldLogCutID = "cutB", "cutB", "cutB"
		h.observe("Checkpoint", nil)

		// CancelPointer(p1) lazily cancels pre-cut k3 (raw Pebble SST row stays intact until Checkpoint+GC!).
		require.NoError(t, p.CancelPointer(h.ctx, h.ptrs["p1"]))
		h.seq = int(p.AppliedSeq())
		for i := range h.enqLog {
			if h.enqLog[i].Ptr == "p1" && h.enqLog[i].EnqSeq <= h.seq {
				h.enqLog[i].Canceled = true
			}
		}
		h.observe("CancelPointer", []any{"p1"})

		// Sweep canceled pre-cut k3 via Checkpoint cut commit + RunMaintenanceGC:
		// raw Pebble sstRows & ColdLog payloads become empty while pointerCancels["p1"]
		// stays intact until the post-GC checkpoint prunes it!
		_, err = p.Checkpoint(h.ctx)
		require.NoError(t, err)
		h.clk.Advance(time.Second)
		for range 2 {
			_, err = h.rep.cstore.RunMaintenanceGC(h.ctx, coldstore.MaintenanceGCConfig{
				RelocateLiveRatio:   1,
				RelocateIdleAge:     time.Nanosecond,
				MaxRelocateSegments: 8,
				SealIdleAge:         time.Nanosecond,
			})
			require.NoError(t, err)
		}
		// GCSweepCanceledCold quantifies over state-dependent sstRows in the spec;
		// emit unnamed observation verifying sstRows=[], coldLogRows=[], pointerCancels["p1"]=6!
		h.observe("", nil)

		// Post-GC Checkpoint #3 sees zero unswept cold rows and prunes pointerCancels["p1"] -> 0!
		ckpt3, err := p.Checkpoint(h.ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(ckpt3.CheckpointSeq), h.rep.cstore.AppliedCutSeq())
		h.ckpts++
		h.ckptCutID, h.pebbleCutID, h.coldLogCutID = "cutB", "cutB", "cutB"
		h.observe("Checkpoint", nil)

		// 9. AttemptRestore("cutB", "cutB", "cutB"): real RestoreFromCheckpoint validates 3-family cut!
		require.NoError(t, p.RestoreFromCheckpoint(h.ctx, ckpt3.Data))
		h.restoredCut = map[string]any{"valid": true, "ckpt": "cutB", "pebble": "cutB", "coldLog": "cutB"}
		h.observe("AttemptRestore", []any{"cutB", "cutB", "cutB"})

		// Hidden budget = 1 ONLY for GCSweepCanceledCold bundled inside Checkpoint reconciliation.
		requireV2SpecConform(t, bin, "QueueV2ColdTombstoneGC_ScopeCancelReaderGCPrune",
			"QueueV2ColdTombstoneGC.tla", "QueueV2ColdTombstoneGC_Conformance.cfg", 1, h.obs)

		// Negative control: corrupt trace claiming canceled k2 after Checkpoint prune
		// (readerClaimedCanceled = true -> violates InvReaderNeverClaimsCanceledItem)!
		bad := cloneV2SpecTrace(t, h.obs[:9])
		bad[8].State["readerClaimedCanceled"] = true
		requireV2SpecConformRejected(t, bin, "QueueV2ColdTombstoneGC_NegReaderClaimsCanceled",
			"QueueV2ColdTombstoneGC.tla", "QueueV2ColdTombstoneGC_Conformance.cfg", 1, bad)
	})
}

// =============================================================================
// 3. QueueSeqPauseLifecycle.tla (QueueSeqPauseLifecycle_V2_FIFO.cfg) conformance
//    (-hidden 0, zero -stutter, zero wildcards)
// =============================================================================

type fifoSpecHarness struct {
	t   *testing.T
	ctx context.Context
	clk *sim.SimClock

	pri    *testReplica
	flw    *testReplica
	hub    *queueengine.ReadyHub
	pSeq   queue.PointerKey
	pOther queue.PointerKey
	items  map[int][]byte
	keys   map[int]queue.ItemKey
	gids   map[int][16]byte
	tokens map[int]queue.LogicalLeaseToken
	envs   []partition.MutationEnvelope

	tombDead         []int
	hubPtr           string
	hubOverflowed    bool
	hubExtDirty      bool
	waiterState      string
	waiterReadyDirty bool
	waiterExtDirty   bool
	opsLeft          int

	ckptTaken          bool
	ckptLResident      bool
	ckptLHot           []int
	ckptLInProg        []int
	ckptLSeq           bool
	ckptLFifoPersisted bool
	ckptFOwner         string
	ckptFHot           []int
	ckptFCold          []int
	ckptFInProg        []int
	ckptFSeq           bool
	ckptFFifoPersisted bool
	ckptTombDead       []int
	ckptOtherReady     bool
	ckptScopePaused    map[string]bool
	postCkptOps        []string
	postCkptEnvs       []partition.MutationEnvelope
	crashedOnce        bool

	obs []v2SpecObs
}

type readyHubBridge struct {
	hub *queueengine.ReadyHub
}

func (b readyHubBridge) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	b.hub.OnPointerReady(ptr, minAtMS, count)
}
func (b readyHubBridge) OnPointerEmpty(ptr queue.PointerKey) {
	b.hub.OnPointerEmpty(ptr)
}
func (b readyHubBridge) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	b.hub.OnPointerParked(ptr, wakeAtMS)
}
func (b readyHubBridge) OnPointerUnparked(ptr queue.PointerKey, minAtMS int64, count int64) {
	b.hub.OnPointerReady(ptr, minAtMS, count)
}

func newFIFOSpecHarness(t *testing.T, seed int64) *fifoSpecHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
	hub := queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{
		Clock:      clk,
		MaxEntries: 1,
	})
	t.Cleanup(hub.Close)

	h := &fifoSpecHarness{
		t:               t,
		ctx:             ctx,
		clk:             clk,
		hub:             hub,
		pSeq:            makePtr(53, 1, 1), // Scope A (L4=1)
		pOther:          makePtr(53, 2, 2), // Scope B (L4=2)
		items:           map[int][]byte{1: []byte("fifo-1"), 2: []byte("fifo-2")},
		keys:            make(map[int]queue.ItemKey, 2),
		gids:            make(map[int][16]byte, 2),
		tokens:          make(map[int]queue.LogicalLeaseToken, 2),
		tombDead:        []int{},
		hubPtr:          "pOther",
		waiterState:     "idle",
		opsLeft:         4,
		ckptLHot:        []int{},
		ckptLInProg:     []int{},
		ckptFOwner:      "none",
		ckptFHot:        []int{},
		ckptFCold:       []int{},
		ckptFInProg:     []int{},
		ckptTombDead:    []int{},
		ckptOtherReady:  true,
		ckptScopePaused: map[string]bool{"A": false, "B": false},
		postCkptOps:     []string{},
	}
	now := clk.NowMS()
	h.keys[1] = queue.HashItemID(h.items[1])
	h.keys[2] = queue.HashItemID(h.items[2])
	h.gids[1] = makeGroupID(now+100, 1)
	h.gids[2] = makeGroupID(now+5000, 2)

	h.flw = newTestReplica(t, seed+100, clk, 53, 1, RoleFollower, nil)
	h.pri = newTestReplica(t, seed, clk, 53, 1, RolePrimary, func(c *Config) {
		c.ReadySink = readyHubBridge{hub: hub}
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			cp := env
			cp.Payload = bytes.Clone(env.Payload)
			h.envs = append(h.envs, cp)
			if h.ckptTaken && !h.crashedOnce {
				h.postCkptEnvs = append(h.postCkptEnvs, cp)
			}
			return h.flw.part.ApplyEnvelope(ctx, env)
		}
	})

	// Seed pOther (Scope B) so Init has otherReady = TRUE and hubPtr = "pOther" (cap = 1).
	_, err := h.pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: h.pOther, ItemID: []byte("other-job"), GroupID: makeGroupID(now+9000, 9),
		AtMS: now, Payload: []byte("other"),
	})
	require.NoError(t, err)
	require.Equal(t, 1, hub.Len())
	return h
}

func (h *fifoSpecHarness) readReplicaSets(rep *testReplica) (resident bool, hot, cold, inProg []int, seqFlag, fifoPersisted bool) {
	p := rep.part
	hot = []int{}
	cold = []int{}
	inProg = []int{}

	fifoPersisted = p.tracker.isFIFO(h.pSeq)
	var qid uint64
	st := &p.stripes[h.pSeq.StripeIndex()]
	st.mu.Lock()
	if dh, d, ok := st.store.LookupByPointer(h.pSeq); ok {
		resident = true
		qid = d.QueueID()
		seqFlag = d.HasFlag(desc.FlagSequential)
		_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
			for i := 1; i <= 2; i++ {
				if hi.ItemKey == h.keys[i] {
					hot = append(hot, i)
				}
			}
			return true
		})
	}
	st.mu.Unlock()
	for i := 1; i <= 2; i++ {
		if _, ok := p.inProg.Get(h.keys[i]); ok {
			inProg = append(inProg, i)
		}
	}
	if qid != 0 {
		maxSeq := uint64(p.AppliedSeq())
		for i := 1; i <= 2; i++ {
			for seq := uint64(1); seq <= maxSeq; seq++ {
				if _, ok, err := p.cold.LookupExactItemUnfiltered(h.ctx, qid, h.keys[i], seq); err == nil && ok {
					cold = append(cold, i)
					break
				}
			}
		}
	}
	sort.Ints(hot)
	sort.Ints(cold)
	sort.Ints(inProg)
	return resident, hot, cold, inProg, seqFlag, fifoPersisted
}

func (h *fifoSpecHarness) observe(action string, params any) {
	h.t.Helper()
	lRes, lHot, _, lIP, lSeq, lFifo := h.readReplicaSets(h.pri)
	fRes, fHot, fCold, fIP, fSeq, fFifo := h.readReplicaSets(h.flw)
	fOwner := "none"
	if fRes {
		fOwner = "dram"
	}

	otherHot, otherCold, _, _, _, otherExists := h.pri.part.PointerCounts(h.pOther)
	otherReady := otherExists && (otherHot+otherCold) > 0

	scopePaused := map[string]bool{
		"A": h.pri.part.tracker.isPointerPaused(h.pSeq),
		"B": h.pri.part.tracker.isPointerPaused(h.pOther),
	}

	// Cross-check real ReadyHub cap invariant.
	require.NoError(h.t, h.hub.VerifyInvariants())
	require.LessOrEqual(h.t, h.hub.Len(), 1)

	h.obs = append(h.obs, v2SpecObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"lResident":          lRes,
			"lHot":               lHot,
			"lInProg":            lIP,
			"lSeq":               lSeq,
			"lFifoPersisted":     lFifo,
			"fOwner":             fOwner,
			"fHot":               fHot,
			"fCold":              fCold,
			"fInProg":            fIP,
			"fSeq":               fSeq,
			"fFifoPersisted":     fFifo,
			"fEvictMetaSeq":      false,
			"fCancelClearedSeq":  false,
			"fPendingCancel":     false,
			"fEvictPrep":         "none",
			"tombDead":           slices.Clone(h.tombDead),
			"otherReady":         otherReady,
			"scopePaused":        scopePaused,
			"hubPtr":             h.hubPtr,
			"hubOverflowed":      h.hubOverflowed,
			"hubExtDirty":        h.hubExtDirty,
			"waiterState":        h.waiterState,
			"waiterReadyDirty":   h.waiterReadyDirty,
			"waiterExtDirty":     h.waiterExtDirty,
			"ckptTaken":          h.ckptTaken,
			"ckptLResident":      h.ckptLResident,
			"ckptLHot":           slices.Clone(h.ckptLHot),
			"ckptLInProg":        slices.Clone(h.ckptLInProg),
			"ckptLSeq":           h.ckptLSeq,
			"ckptLFifoPersisted": h.ckptLFifoPersisted,
			"ckptFOwner":         h.ckptFOwner,
			"ckptFHot":           slices.Clone(h.ckptFHot),
			"ckptFCold":          slices.Clone(h.ckptFCold),
			"ckptFInProg":        slices.Clone(h.ckptFInProg),
			"ckptFSeq":           h.ckptFSeq,
			"ckptFFifoPersisted": h.ckptFFifoPersisted,
			"ckptFEvictMetaSeq":  false,
			"ckptTombDead":       slices.Clone(h.ckptTombDead),
			"ckptOtherReady":     h.ckptOtherReady,
			"ckptScopePaused":    map[string]bool{"A": h.ckptScopePaused["A"], "B": h.ckptScopePaused["B"]},
			"postCkptOps":        slices.Clone(h.postCkptOps),
			"crashedOnce":        h.crashedOnce,
			"opsLeft":            h.opsLeft,
		},
	})
}

func TestQueueSeqPauseLifecycleV2FIFOConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// Subtest 1: Enqueue with WithFIFOFunc-equivalent Sequential=true -> asymmetric Follower spill
	// -> BulkCancel releases Leader descriptor while Follower retains cold row -> AsyncColdDrop
	// -> TakeCheckpoint -> Enqueue item 2 with Sequential=false (inherits FIFO!) -> CrashAndRestore
	// + WAL replay -> PromoteFollower failover + verify FIFO exclusivity!
	t.Run("FIFOPersistenceAcrossDescReleaseCancelCheckpointCrashAndFailover", func(t *testing.T) {
		h := newFIFOSpecHarness(t, 7301)
		h.observe("", nil)

		// Simulated WithFIFOFunc predicate (matching adapters/ssqueue.WithFIFOFunc).
		withFIFOFunc := func(ptr queue.PointerKey) bool { return ptr == h.pSeq }

		// 1. ApplyEnqueueSeq: enqueue item 1 on pSeq with Sequential=withFIFOFunc(pSeq)=true.
		_, err := h.pri.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.pSeq, ItemID: h.items[1], GroupID: h.gids[1],
			AtMS: h.clk.NowMS(), Sequential: withFIFOFunc(h.pSeq),
			Payload: bytes.Repeat([]byte("F"), 512),
		})
		require.NoError(t, err)
		require.True(t, h.hub.IsOverflowed(), "bounded ReadyHub(cap=1) must mark overflow on pSeq arrival")
		h.hubOverflowed = true
		h.hubExtDirty = true
		h.opsLeft--
		h.observe("ApplyEnqueueSeq", nil)

		// 2. SpillSeqPtrToCold: spill item 1 to cold on Follower ONLY.
		require.Greater(t, h.flw.part.TryReclaimBytes(1<<20), int64(0))
		h.observe("SpillSeqPtrToCold", nil)

		// 3. ApplyBulkCancel: cancels item 1 (releases Leader's descriptor immediately while
		// Follower keeps lazy-canceled cold item 1 and its descriptor!).
		require.NoError(t, h.pri.part.BulkCancel(h.ctx, queue.BulkCancelReq{
			GroupScope: h.pSeq.Scope.L4,
			StartMS:    0,
			EndMS:      h.clk.NowMS() + 500,
		}))
		h.tombDead = []int{1}
		h.opsLeft--
		h.observe("ApplyBulkCancel", nil)

		// 4. AsyncColdDrop: Follower sweeps lazy-canceled cold row and releases its descriptor,
		// while BOTH replicas retain FIFO membership outside the released descriptor!
		checkpointAfterGC(t, h.flw)
		h.flw.part.SetRole(RolePrimary)
		_, _ = h.flw.part.ClaimBatch(h.ctx, ClaimBatchReq{Pointer: h.pSeq, MaxItems: 1, ClientID: "drop"})
		h.flw.part.SetRole(RoleFollower)
		h.observe("AsyncColdDrop", nil)

		// 5. TakeCheckpoint on BOTH Leader and Follower (with ZERO descriptors for pSeq!).
		_, err = h.pri.part.Checkpoint(h.ctx)
		require.NoError(t, err)
		_, err = h.flw.part.Checkpoint(h.ctx)
		require.NoError(t, err)
		lRes, lHot, _, lIP, lSeq, lFifo := h.readReplicaSets(h.pri)
		fRes, fHot, fCold, fIP, fSeq, fFifo := h.readReplicaSets(h.flw)
		h.ckptTaken = true
		h.ckptLResident, h.ckptLHot, h.ckptLInProg, h.ckptLSeq, h.ckptLFifoPersisted = lRes, lHot, lIP, lSeq, lFifo
		h.ckptFOwner = "none"
		if fRes {
			h.ckptFOwner = "dram"
		}
		h.ckptFHot, h.ckptFCold, h.ckptFInProg, h.ckptFSeq, h.ckptFFifoPersisted = fHot, fCold, fIP, fSeq, fFifo
		h.ckptTombDead = slices.Clone(h.tombDead)
		h.ckptOtherReady = true
		h.ckptScopePaused = map[string]bool{"A": false, "B": false}
		h.postCkptOps = []string{}
		h.postCkptEnvs = nil
		h.observe("TakeCheckpoint", nil)

		// 6. ApplyEnqueueNonSeq: enqueue item 2 with Sequential=false!
		// Both Leader and Follower MUST inherit FIFO from tracker.fifoPointers!
		_, err = h.pri.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.pSeq, ItemID: h.items[2], GroupID: h.gids[2],
			AtMS: h.clk.NowMS(), Sequential: false,
			Payload: bytes.Repeat([]byte("G"), 512),
		})
		require.NoError(t, err)
		h.postCkptOps = []string{"enq2_nonseq"}
		h.opsLeft--
		h.observe("ApplyEnqueueNonSeq", nil)

		// 7. CrashAndRestore: crash & reopen BOTH Leader and Follower from checkpoint + replay postCkptEnvs!
		crashAndReopenWithSpies(t, h.pri, 53, 1, RolePrimary, func(c *Config) {
			c.ReadySink = readyHubBridge{hub: h.hub}
		})
		crashAndReopenWithSpies(t, h.flw, 53, 1, RoleFollower, nil)
		for _, env := range h.postCkptEnvs {
			require.NoError(t, h.pri.part.ApplyEnvelope(h.ctx, env))
			require.NoError(t, h.flw.part.ApplyEnvelope(h.ctx, env))
		}
		// Rebuild ReadyHub on restore (SyncReady puts pSeq in slot 1, pOther overflows).
		h.hub.SyncReady([]queue.ReadyEvent{
			{Kind: queue.ReadyEventReady, Pointer: h.pSeq, MinAtMS: h.clk.NowMS(), Count: 1},
			{Kind: queue.ReadyEventReady, Pointer: h.pOther, MinAtMS: h.clk.NowMS(), Count: 1},
		})
		h.hubPtr = "pSeq"
		h.hubOverflowed = true
		h.hubExtDirty = true
		h.waiterState = "idle"
		h.crashedOnce = true
		h.postCkptOps = []string{}
		h.observe("CrashAndRestore", nil)

		// 8. PromoteFollower failover verification: promote Follower -> Primary and prove
		// item 2 enforces FIFO exclusivity on the promoted Follower too!
		h.flw.part.SetRole(RolePrimary)
		cl, err := h.flw.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.pSeq, MaxItems: 2, LeaseTTLMS: 30_000, ClientID: "promoted-w1",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.Equal(t, h.keys[2], cl.Items[0].ItemKey)

		requireV2SpecConform(t, bin, "QueueSeqPauseLifecycle_V2_FIFO_CrashAndFailover",
			"QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle_V2_FIFO.cfg", 0, h.obs)

		// Negative control: corrupt trace where Leader drops lFifoPersisted on descriptor release
		// (BugFIFODroppedOnDescRelease) while Follower keeps fFifoPersisted=true -> violates InvReplicaSeqParity!
		bad := cloneV2SpecTrace(t, h.obs)
		bad[3].State["lFifoPersisted"] = false
		requireV2SpecConformRejected(t, bin, "QueueSeqPauseLifecycle_V2_FIFO_NegDropOnDescRelease",
			"QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle_V2_FIFO.cfg", 0, bad)
	})

	// Subtest 2: PauseScope / UnpauseScope + Waiter probe + Claim + Ack drain.
	t.Run("PauseUnpauseWaiterProbeClaimAndAck", func(t *testing.T) {
		h := newFIFOSpecHarness(t, 7302)
		h.observe("", nil)

		// 1. ApplyEnqueueSeq(item 1).
		_, err := h.pri.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.pSeq, ItemID: h.items[1], GroupID: h.gids[1],
			AtMS: h.clk.NowMS(), Sequential: true, Payload: []byte("seq-1"),
		})
		require.NoError(t, err)
		h.hubOverflowed = true
		h.hubExtDirty = true
		h.opsLeft--
		h.observe("ApplyEnqueueSeq", nil)

		// 2. PauseScope("B") evicts pOther from bounded ReadyHub (freeing the slot for pSeq).
		require.NoError(t, h.pri.part.PauseScope(h.ctx, queue.PauseScopeReq{
			Level: 4, ScopeID: h.pOther.Scope.L4,
		}))
		h.hub.OnPointerEmpty(h.pOther)
		h.hubPtr = "none"
		h.hubOverflowed = true
		h.hubExtDirty = true
		h.opsLeft--
		h.observe("PauseScope", []any{"B"})

		// 3. WaiterBeginProbe -> WaiterProbeOverflow discovers pSeq -> WaiterClaimFromHub!
		h.waiterState = "probing"
		h.observe("WaiterBeginProbe", nil)

		h.hub.SeedOverflowReady([]queue.ReadyEvent{{Kind: queue.ReadyEventReady, Pointer: h.pSeq, MinAtMS: h.clk.NowMS(), Count: 1}}, false, h.clk.NowMS())
		h.hubPtr = "pSeq"
		h.hubOverflowed = false
		h.hubExtDirty = false
		h.observe("WaiterProbeOverflow", nil)

		selPtr, _, _, _, ok := h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.pSeq, selPtr)
		h.waiterState = "claimed"
		h.observe("WaiterClaimFromHub", nil)

		// 4. ApplyClaim(1) -> ApplyAck(1) -> UnpauseScope("B")!
		cl, err := h.pri.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.pSeq, MaxItems: 2, LeaseTTLMS: 30_000, ClientID: "w1",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		h.tokens[1] = cl.Items[0].Token
		h.hubPtr = "none"
		h.opsLeft--
		h.observe("ApplyClaim", []any{1})

		require.NoError(t, h.pri.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.keys[1], Token: h.tokens[1], ClientID: "w1",
		}))
		h.opsLeft--
		h.observe("ApplyAck", []any{1})

		// UnpauseScope("B") works when opsLeft > 0; here we've already used 4 ops (MaxOps=4),
		// so verify UnpauseScope on the real Partition too and check the 4-op trace!
		require.NoError(t, h.pri.part.UnpauseScope(h.ctx, queue.PauseScopeReq{
			Level: 4, ScopeID: h.pOther.Scope.L4,
		}))
		require.False(t, h.pri.part.tracker.isPointerPaused(h.pOther))

		requireV2SpecConform(t, bin, "QueueSeqPauseLifecycle_V2_FIFO_PauseProbeClaimAck",
			"QueueSeqPauseLifecycle.tla", "QueueSeqPauseLifecycle_V2_FIFO.cfg", 0, h.obs)
	})
}

// =============================================================================
// 4. QueueSemantics.tla: FinSafetySpec (QueueSemantics_V2_FinSpec_Conformance.cfg)
//    + MaxTerm=2 Failover & Un-checkpointed seenRing (QueueSemantics_Conformance.cfg)
//    (zero -stutter, zero key-state wildcards!)
// =============================================================================

type v2FinSlot struct {
	name    string
	run     string
	home    string
	isF     bool
	id      []byte
	key     queue.ItemKey
	enqSeq  uint64
	seen    bool
	lastPtr string
	token   queue.LogicalLeaseToken
}

type v2FinHarness struct {
	t        *testing.T
	ctx      context.Context
	clk      *sim.SimClock
	baseMS   int64
	rep      *testReplica
	ptrs     map[string]queue.PointerKey
	runIDs   map[string][16]byte
	runTS    map[string]int64
	sglKey   [16]byte
	slots    map[string]*v2FinSlot
	names    []string
	fObs     map[string]string
	released map[string]bool
	optedIn  map[string]bool
	envSteps int
	obs      []v2SpecObs
}

var v2FinTJobs = []string{"a1", "a2", "f1", "b1", "b2"}

func newV2FinHarness(t *testing.T, seed int64) *v2FinHarness {
	t.Helper()
	base := time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(base)
	baseMS := clk.NowMS()
	rep := newTestReplica(t, seed, clk, 54, 1, RolePrimary, func(c *Config) {
		c.DefaultLeaseTTLMS = 30_000
		c.DefaultProvisionalTTLMS = 10_000
	})
	p1 := makePtr(54, 1, 1)
	p2 := makePtr(54, 1, 2)
	h := &v2FinHarness{
		t:      t,
		ctx:    context.Background(),
		clk:    clk,
		baseMS: baseMS,
		rep:    rep,
		ptrs: map[string]queue.PointerKey{
			"p1": p1,
			"p2": p2,
			"pf": queue.FinalizePointer(p1.Scope),
		},
		runIDs: map[string][16]byte{
			"r1": makeGroupID(baseMS+1000, 1),
			"r2": makeGroupID(baseMS+2000, 2),
		},
		runTS: map[string]int64{
			"r1": baseMS + 1000,
			"r2": baseMS + 2000,
		},
		sglKey:   queue.HashSingletonKey("v2-fin-sgl"),
		slots:    make(map[string]*v2FinSlot, len(v2FinTJobs)),
		names:    v2FinTJobs,
		fObs:     map[string]string{"r1": "none", "r2": "none"},
		released: make(map[string]bool),
		optedIn:  make(map[string]bool),
	}
	add := func(name, run, home string, isF bool) {
		s := &v2FinSlot{
			name: name, run: run, home: home, isF: isF,
			id: []byte("v2-fin-" + name),
		}
		if isF {
			s.key = queue.FinalizeItemKey(h.runIDs[run])
		} else {
			s.key = queue.HashItemID(s.id)
		}
		h.slots[name] = s
	}
	add("a1", "r1", "p1", false)
	add("a2", "r1", "p2", false)
	add("f1", "r1", "pf", true)
	add("b1", "r2", "p1", false)
	add("b2", "r2", "p2", false)
	return h
}

func (h *v2FinHarness) observe(action string, params any) {
	h.t.Helper()
	p := h.rep.part

	// Read real hot items across p1, p2, pf.
	hotPtr := make(map[queue.ItemKey]string)
	for _, pName := range []string{"p1", "p2", "pf"} {
		ptr := h.ptrs[pName]
		st := &p.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		if dh, _, ok := st.store.LookupByPointer(ptr); ok {
			_ = st.store.ForEachHot(dh, func(hi desc.HotItem) bool {
				hotPtr[hi.ItemKey] = pName
				return true
			})
		}
		st.mu.Unlock()
	}

	jobState := make(map[string]map[string]any, len(h.names))
	for _, name := range h.names {
		s := h.slots[name]
		if !s.seen && !s.isF {
			jobState[name] = map[string]any{"loc": "none", "ptr": "none", "prov": false}
			continue
		}
		if ip, ok := p.inProg.Get(s.key); ok {
			pName := s.home
			for nm, pk := range h.ptrs {
				if pk == ip.Pointer {
					pName = nm
					break
				}
			}
			jobState[name] = map[string]any{"loc": "inprog", "ptr": pName, "prov": false}
			continue
		}
		if pe, isProv := p.prov.Lookup(s.key); isProv {
			// In FinSpec, a provisionally claimed item has loc="inprog", prov=TRUE!
			pName := s.home
			for nm, pk := range h.ptrs {
				if pk == pe.Pointer {
					pName = nm
					break
				}
			}
			jobState[name] = map[string]any{"loc": "inprog", "ptr": pName, "prov": true}
			continue
		}
		if hp, ok := hotPtr[s.key]; ok {
			jobState[name] = map[string]any{"loc": "hot", "ptr": hp, "prov": false}
			continue
		}
		// Check if canceled vs done vs none (for f1 before enqueue).
		if s.isF {
			if h.released[s.run] || h.fObs[s.run] != "none" || s.seen {
				jobState[name] = map[string]any{"loc": "done", "ptr": "pf", "prov": false}
			} else {
				jobState[name] = map[string]any{"loc": "none", "ptr": "none", "prov": false}
			}
			continue
		}
		canceled := p.tracker.isCanceled(s.key, h.runIDs[s.run], h.ptrs[s.home].Scope.L4, s.enqSeq) ||
			p.tracker.isPointerCanceledAt(h.ptrs[s.home], s.enqSeq)
		if canceled {
			jobState[name] = map[string]any{"loc": "canceled", "ptr": s.lastPtr, "prov": false}
		} else {
			jobState[name] = map[string]any{"loc": "done", "ptr": s.lastPtr, "prov": false}
		}
	}

	// Read real run lifecycle store state directly!
	runState := make(map[string]map[string]any, 2)
	reserved := 0
	p.runs.mu.RLock()
	for _, rName := range []string{"r1", "r2"} {
		gid := h.runIDs[rName]
		rs, tracked := p.runs.runs[gid]
		if !tracked || rs == nil {
			runState[rName] = map[string]any{
				"tracked": false, "foe": false, "fin": false, "saw": false, "lock": false, "items": []string{},
			}
			continue
		}
		items := make([]string, 0, len(rs.Items))
		for k := range rs.Items {
			for _, sn := range h.names {
				if h.slots[sn].key == k {
					items = append(items, sn)
					break
				}
			}
		}
		sort.Strings(items)
		if rs.FinalizeOnEmpty && !rs.Finalizing {
			reserved++
		}
		runState[rName] = map[string]any{
			"tracked": true,
			"foe":     rs.FinalizeOnEmpty,
			"fin":     rs.Finalizing,
			"saw":     rs.SawEnqueueWhileFinalizing,
			"lock":    rs.HasSingleton,
			"items":   items,
		}
	}
	p.runs.mu.RUnlock()

	tombGroup := make([]string, 0)
	tombItem := make([]string, 0)
	tombPtr := make([]string, 0)
	rules := make([]map[string]any, 0)
	p.tracker.mu.Lock()
	for _, rName := range []string{"r1", "r2"} {
		if _, ok := p.tracker.groupCancels[h.runIDs[rName]]; ok {
			tombGroup = append(tombGroup, rName)
		}
	}
	for _, sn := range h.names {
		if _, ok := p.tracker.itemCancels[h.slots[sn].key]; ok {
			tombItem = append(tombItem, sn)
		}
	}
	for _, pName := range []string{"p1", "p2"} {
		if _, ok := p.tracker.pointerCancels[h.ptrs[pName]]; ok {
			tombPtr = append(tombPtr, pName)
		}
	}
	for _, bc := range p.tracker.bulkCancels {
		lo := 1
		if bc.StartMS >= h.runTS["r2"] {
			lo = 2
		}
		hi := 1
		if bc.EndMS >= h.runTS["r2"] {
			hi = 2
		}
		cov := make([]string, 0)
		for _, sn := range h.names {
			s := h.slots[sn]
			if !s.isF && s.seen && s.enqSeq <= bc.MaxSeq {
				cov = append(cov, sn)
			}
		}
		rules = append(rules, map[string]any{"lo": lo, "hi": hi, "pending": true, "cov": cov})
	}
	p.tracker.mu.Unlock()

	released := make([]string, 0, len(h.released))
	for r := range h.released {
		released = append(released, r)
	}
	sort.Strings(released)
	optedIn := make([]string, 0, len(h.optedIn))
	for r := range h.optedIn {
		optedIn = append(optedIn, r)
	}
	sort.Strings(optedIn)

	h.obs = append(h.obs, v2SpecObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"job":           jobState,
			"run":           runState,
			"reserved":      reserved,
			"tombItem":      tombItem,
			"tombGroup":     tombGroup,
			"tombPtr":       tombPtr,
			"rules":         rules,
			"tPaused":       p.tracker.isPointerPaused(h.ptrs["p1"]),
			"staged":        map[string]any{"kind": "none", "job": "none", "bytes": 0},
			"fObs":          map[string]string{"r1": h.fObs["r1"], "r2": h.fObs["r2"]},
			"released":      released,
			"optedIn":       optedIn,
			"fSeen":         []string{},
			"applyDiverged": false,
			"envSteps":      h.envSteps,
		},
	})
}

func TestQueueSemanticsV2FinSpecConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// Subtest 1: FinalizeOnEmpty + ItemFlagFinalize + Singleton lock handoff + CommitLease
	// + InspectTrackedRun + FinAck (validated against QueueSemantics_V2_FinSpec_Conformance.cfg).
	t.Run("FinSpec_FinalizeOnEmptyAndSingletonLifecycle", func(t *testing.T) {
		h := newV2FinHarness(t, 7401)
		h.observe("", nil)

		p := h.rep.part
		now := h.clk.NowMS()

		// 1. Enqueue a1 (r1 Start: FinalizeOnEmpty=true, HasSingletonKey=true).
		a1Resp, err := p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.slots["a1"].id, GroupID: h.runIDs["r1"],
			AtMS: now, Payload: []byte("a1"),
			FinalizeOnEmpty: true, HasSingletonKey: true, SingletonKeyHash: h.sglKey,
		})
		require.NoError(t, err)
		h.slots["a1"].seen, h.slots["a1"].enqSeq, h.slots["a1"].lastPtr = true, uint64(a1Resp.Seq), "p1"
		h.observe("TrkApplyEnqueue", nil)

		// Conflicting singleton b1 (r2) must be rejected with ErrSingletonExists!
		_, err = p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.slots["b1"].id, GroupID: h.runIDs["r2"],
			AtMS: now, Payload: []byte("b1"),
			HasSingletonKey: true, SingletonKeyHash: h.sglKey,
		})
		require.ErrorIs(t, err, queue.ErrSingletonExists)

		// 2. Provisional claim a1 -> ConfirmLease (opts r1 into FinalizeOnEmpty).
		cl1, err := p.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["p1"], MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "e1",
		})
		require.NoError(t, err)
		require.Len(t, cl1.Items, 1)
		h.slots["a1"].token = cl1.Items[0].Token
		h.observe("TrkClaim", map[string]any{"j": "a1"})

		conf1, err := p.ConfirmLease(h.ctx, ConfirmLeaseReq{
			ItemKey: h.slots["a1"].key, Token: h.slots["a1"].token, LeaseTTLMS: 30_000, ClientID: "e1",
		})
		require.NoError(t, err)
		h.slots["a1"].token = conf1.Token
		h.optedIn["r1"] = true
		h.observe("TrkApplyConfirm", nil)

		// 3. CommitLease(a1 -> [a2]): keeps r1 alive without triggering finalize item f1!
		clResps, err := p.CommitLease(h.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h.slots["a1"].key, Token: h.slots["a1"].token, ClientID: "e1", IdempotencyTTLMS: 60_000},
			Next: []queue.EnqueueReq{{
				Pointer: h.ptrs["p2"], ItemID: h.slots["a2"].id, GroupID: h.runIDs["r1"],
				AtMS: now, Payload: []byte("a2"), TrackSingleton: true,
			}},
		})
		require.NoError(t, err)
		require.Len(t, clResps, 1)
		h.slots["a2"].seen, h.slots["a2"].enqSeq, h.slots["a2"].lastPtr = true, uint64(clResps[0].Seq), "p2"
		h.observe("TrkCommitLease", map[string]any{"i": "a1", "S": []string{"a2"}})

		// 4. Claim and Ack a2 -> r1 drops to 0 normal items: releases singleton lock AND emits f1 (ItemFlagFinalize)!
		cl2, err := p.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["p2"], MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "e1",
		})
		require.NoError(t, err)
		require.Len(t, cl2.Items, 1)
		h.slots["a2"].token = cl2.Items[0].Token
		h.observe("TrkClaim", map[string]any{"j": "a2"})

		require.NoError(t, p.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.slots["a2"].key, Token: h.slots["a2"].token, ClientID: "e1", IdempotencyTTLMS: 60_000,
		}))
		h.slots["f1"].seen = true
		h.observe("TrkAck", map[string]any{"j": "a2"})

		// 5. Singleton lock is now free -> r2 acquires it via b1!
		b1Resp, err := p.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptrs["p1"], ItemID: h.slots["b1"].id, GroupID: h.runIDs["r2"],
			AtMS: now, Payload: []byte("b1"),
			HasSingletonKey: true, SingletonKeyHash: h.sglKey,
		})
		require.NoError(t, err)
		h.slots["b1"].seen, h.slots["b1"].enqSeq, h.slots["b1"].lastPtr = true, uint64(b1Resp.Seq), "p1"
		h.observe("TrkApplyEnqueue", nil)

		// 6. Claim f1 (verify ItemFlagFinalize!), InspectTrackedRun -> NormalJobs==0 -> Ack f1!
		clf, err := p.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptrs["pf"], MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "fin-worker",
		})
		require.NoError(t, err)
		require.Len(t, clf.Items, 1)
		require.NotZero(t, clf.Items[0].Flags&queue.ItemFlagFinalize, "f1 must carry ItemFlagFinalize")
		h.slots["f1"].token = clf.Items[0].Token
		h.fObs["r1"] = "none"
		h.observe("TrkClaimF", map[string]any{"r": "r1"})

		ins, err := p.InspectTrackedRun(h.ptrs["p1"].Scope.L4, h.runIDs["r1"])
		require.NoError(t, err)
		require.Zero(t, ins.NormalJobs)
		h.fObs["r1"] = "checked"
		h.observe("TrkFinCheck", map[string]any{"r": "r1"})

		h.fObs["r1"] = "zero"
		h.released["r1"] = true
		h.observe("TrkFinObserve", map[string]any{"r": "r1"})

		require.NoError(t, p.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.slots["f1"].key, Token: h.slots["f1"].token, ClientID: "fin-worker",
		}))
		h.fObs["r1"] = "none"
		h.observe("TrkFinAck", map[string]any{"r": "r1"})

		// 7. CancelGroup(r2) cancels b1 and releases r2's singleton lock!
		require.NoError(t, p.CancelGroup(h.ctx, queue.CancelGroupReq{GroupID: h.runIDs["r2"]}))
		h.envSteps++
		h.observe("TrkCancelGroup", map[string]any{"r": "r2"})

		// Hidden budget = 1 ONLY for TrkStageEnqueue/TrkStageConfirm preceding TrkApplyEnqueue/TrkApplyConfirm.
		requireV2SpecConform(t, bin, "QueueSemantics_V2_FinSpec_FinalizeAndSingleton",
			"QueueSemantics.tla", "QueueSemantics_V2_FinSpec_Conformance.cfg", 1, h.obs)

		// Negative control: corrupt trace where CancelGroup cancels finalize item f1
		// (loc="canceled" -> violates InvFinalizeNeverCanceled)!
		bad := cloneV2SpecTrace(t, h.obs[:6])
		badJob := bad[5].State["job"].(map[string]any)
		badJob["f1"] = map[string]any{"loc": "canceled", "ptr": "pf", "prov": false}
		requireV2SpecConformRejected(t, bin, "QueueSemantics_V2_FinSpec_NegFinalizeCanceled",
			"QueueSemantics.tla", "QueueSemantics_V2_FinSpec_Conformance.cfg", 1, bad)
	})

	// Subtest 2: MaxTerm=2 PrimaryFailover (term-tagged volatile token fencing) +
	// un-checkpointed seenRing idempotency surviving crash + WAL replay!
	t.Run("MaxTerm2_FailoverAndUncheckpointedSeenRing", func(t *testing.T) {
		var walEnvs []partition.MutationEnvelope
		h := newV2QSHarness(t, 7402, false)
		// Re-open with OnEnvelope capturing every WAL record so we can perform a real
		// un-checkpointed crash + WAL replay (no Checkpoint taken after Ack!).
		h.rep.part.cfg.OnEnvelope = func(env partition.MutationEnvelope) error {
			cp := env
			cp.Payload = bytes.Clone(env.Payload)
			walEnvs = append(walEnvs, cp)
			return nil
		}
		h.observe("")

		// 1. Enqueue item 1 on Term 1 (OwnershipEpoch = 1).
		h.enqueue(0)
		h.observe("Enqueue")

		// 2. Provisional claim item 1 on Term 1 by e1 (term-1 volatile token).
		cl1, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: v2QSProvTTLMS, ClientID: "e1",
		})
		require.NoError(t, err)
		require.Len(t, cl1.Items, 1)
		staleTerm1ProvTok := cl1.Items[0].Token
		specTerm1Tok := h.mapToken(staleTerm1ProvTok)
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: specTerm1Tok, Paused: false}
		h.observe("VolatileProvisionalClaim")

		// 3. PrimaryFailover to Term 2 (OwnershipEpoch = 2): reopen at epoch 1, replay epoch-1
		// WAL, then promote OwnershipEpoch -> 2 (clears volatile prov reservations)!
		crashAndReopenWithSpies(t, h.rep, 62, 1, RolePrimary, func(c *Config) {
			c.MaxParkTTLMS = v2QSMaxParkMS
			c.DefaultProvisionalTTLMS = v2QSProvTTLMS
			c.DefaultLeaseTTLMS = v2QSLeaseTTLMS
			c.HotHeadMaxItems = 4
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				cp := env
				cp.Payload = bytes.Clone(env.Payload)
				walEnvs = append(walEnvs, cp)
				return nil
			}
		})
		for _, env := range walEnvs {
			require.NoError(t, h.rep.part.ApplyEnvelope(h.ctx, env))
		}
		require.NoError(t, h.rep.part.SetOwnershipEpoch(2))
		h.term = 2
		h.termBaseSpecTok = h.nextSpecTok
		h.execs["e1"] = v2QSSpecExec{Item: 1, Token: specTerm1Tok, Paused: true}
		h.observe("PrimaryFailover")

		// 4. Stale zombie e1 retries ConfirmLease with Term-1 volatile token -> rejected!
		_, err = h.rep.part.ConfirmLease(h.ctx, ConfirmLeaseReq{
			ItemKey: h.items[0].hash, Token: staleTerm1ProvTok, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e1",
		})
		require.Error(t, err, "stale Term-1 volatile token must be rejected after failover to Term 2")
		h.execs["e1"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("StaleZombieConfirm")

		// 5. Term-2 confirmed claim by e2 + AckLease with IdempotencyTTLMS (NO Checkpoint taken!).
		cl2, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
			Pointer: h.ptr, MaxItems: 1, LeaseTTLMS: v2QSLeaseTTLMS, ClientID: "e2",
		})
		require.NoError(t, err)
		require.Len(t, cl2.Items, 1)
		tok2 := cl2.Items[0].Token
		h.items[0].confirmedClaims++
		h.execs["e2"] = v2QSSpecExec{Item: 1, Token: h.mapToken(tok2)}
		h.observe("ApplyClaim")

		require.NoError(t, h.rep.part.AckLease(h.ctx, AckLeaseReq{
			ItemKey: h.items[0].hash, Token: tok2, ClientID: "e2", IdempotencyTTLMS: 60_000,
		}))
		h.execs["e2"] = v2QSSpecExec{Item: 0, Token: 0}
		h.observe("AckLease")
		require.Zero(t, h.rep.part.CheckpointSeq(), "must NOT take a checkpoint before un-checkpointed crash")

		// 6. Un-checkpointed CrashRestart + WAL replay: reopen at epoch 1, replay epoch-1 WAL,
		// advance epoch -> 2 and replay epoch-2 WAL (seenRing MUST survive via WAL replay!).
		crashAndReopenWithSpies(t, h.rep, 62, 1, RolePrimary, func(c *Config) {
			c.MaxParkTTLMS = v2QSMaxParkMS
			c.DefaultProvisionalTTLMS = v2QSProvTTLMS
			c.DefaultLeaseTTLMS = v2QSLeaseTTLMS
			c.HotHeadMaxItems = 4
		})
		for _, env := range walEnvs {
			if env.OwnershipEpoch > h.rep.part.OwnershipEpoch() {
				require.NoError(t, h.rep.part.SetOwnershipEpoch(env.OwnershipEpoch))
			}
			require.NoError(t, h.rep.part.ApplyEnvelope(h.ctx, env))
		}
		h.observe("CrashRestart")

		// 7. RetryDuplicateEnqueue: must be rejected with ErrIdempotentDuplicate!
		_, err = h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: h.items[0].id, GroupID: makeGroupID(h.clk.NowMS(), 77),
			AtMS: h.baseMS, Payload: []byte("dup-after-uncheckpointed-crash"),
		})
		require.ErrorIs(t, err, queue.ErrIdempotentDuplicate)
		h.observe("RetryDuplicateEnqueue")

		requireCoreSpecConform(t, bin, "QueueSemantics_MaxTerm2FailoverAndUncheckpointedSeenRing",
			"QueueSemantics.tla", "QueueSemantics_Conformance.cfg", 2, h.obs)
	})
}

// =============================================================================
// 5. QueueBoundedReady.tla (QueueBoundedReady_V2_Conformance.cfg) conformance
//    (-hidden 0, zero -stutter, zero wildcards)
// =============================================================================

type brHarness struct {
	t        *testing.T
	ctx      context.Context
	clk      *sim.SimClock
	baseMS   int64
	rep      *testReplica
	hub      *queueengine.ReadyHub
	scenario string

	ptrs     map[int]queue.PointerKey
	ptrToID  map[queue.PointerKey]int
	itemSeq  int
	provToks map[int]queue.LogicalLeaseToken
	provKeys map[int]queue.ItemKey

	dramReady             map[int]bool
	dramFuture            map[int]bool
	coldReady             map[int]bool
	tableDeferred         map[int]bool
	hubSelectable         map[int]bool
	hubDeferred           map[int]bool
	rotationQueue         []int
	dramOverflowed        bool
	claimsSinceProbe      int
	dispatchesSinceRotate int
	probeCursor           int
	readyGen              int
	hubAuthSeq            int
	sampledGen            int
	waiterState           string
	needsRetry            bool
	budgetHitUsed         bool
	whaleArrived          bool
	deferredArrived       bool
	claimableArrived      bool
	onReadyTried          bool
	probeSnapPtr          int
	probeSnapSeq          int
	probeSnapUsed         bool
	waitRaceUsed          bool
	dramProbeRan          bool
	claimedCold           map[int]bool
	lostWake              bool

	obs []v2SpecObs
}

func sortedSet(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Ints(out)
	return out
}

func newBRHarness(t *testing.T, seed int64, scenario string) *brHarness {
	t.Helper()
	base := time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(base)
	baseMS := clk.NowMS()
	maxEntries := 2
	if scenario == "expired_deferral" {
		maxEntries = 1
	}
	hub := queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               maxEntries,
		MaxEntriesPerScope:       1,
		OverflowProbeInterval:    2,
		RotationDispatchInterval: 2,
	})
	t.Cleanup(hub.Close)

	rep := newTestReplica(t, seed, clk, 55, 1, RolePrimary, func(c *Config) {
		c.ReadySink = readyHubBridge{hub: hub}
		c.DefaultProvisionalTTLMS = 10_000
		c.DefaultLeaseTTLMS = 30_000
	})

	ptrs := map[int]queue.PointerKey{
		1: makePtr(55, 1, 1), // Scope 1, AtMSOf(1)=2
		2: makePtr(55, 1, 2), // Scope 1, AtMSOf(2)=1
		3: makePtr(55, 2, 3), // Scope 2, AtMSOf(3)=3
		4: makePtr(55, 3, 4), // Scope 3, AtMSOf(4)=4
	}
	ptrToID := make(map[queue.PointerKey]int, 4)
	for id, pk := range ptrs {
		ptrToID[pk] = id
	}
	return &brHarness{
		t:             t,
		ctx:           context.Background(),
		clk:           clk,
		baseMS:        baseMS,
		rep:           rep,
		hub:           hub,
		scenario:      scenario,
		ptrs:          ptrs,
		ptrToID:       ptrToID,
		provToks:      make(map[int]queue.LogicalLeaseToken),
		provKeys:      make(map[int]queue.ItemKey),
		dramReady:     make(map[int]bool),
		dramFuture:    make(map[int]bool),
		coldReady:     make(map[int]bool),
		tableDeferred: make(map[int]bool),
		hubSelectable: make(map[int]bool),
		hubDeferred:   make(map[int]bool),
		rotationQueue: []int{},
		readyGen:      1,
		hubAuthSeq:    1,
		sampledGen:    1,
		waiterState:   "idle",
		claimedCold:   make(map[int]bool),
	}
}

func (h *brHarness) atMSOf(p int) int64 {
	switch p {
	case 2:
		return h.baseMS + 100
	case 1:
		return h.baseMS + 200
	case 3:
		return h.baseMS + 300
	default:
		return h.baseMS + 400
	}
}

func (h *brHarness) enqueueHot(p int, atMS int64) {
	h.t.Helper()
	h.itemSeq++
	id := fmt.Appendf(nil, "br-%s-p%d-%d", h.scenario, p, h.itemSeq)
	resp, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer: h.ptrs[p], ItemID: id, GroupID: makeGroupID(h.baseMS, uint64(h.itemSeq)),
		AtMS: atMS, Payload: []byte("br-hot"),
	})
	require.NoError(h.t, err)
	require.False(h.t, resp.DirectCold)
}

func (h *brHarness) enqueueCold(p int) {
	h.t.Helper()
	h.itemSeq++
	id := fmt.Appendf(nil, "br-%s-cold-p%d-%d", h.scenario, p, h.itemSeq)
	resp, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
		Pointer: h.ptrs[p], ItemID: id, GroupID: makeGroupID(h.baseMS, uint64(h.itemSeq)),
		AtMS: h.baseMS + DefaultDirectColdLeadMS + int64(p)*100, Payload: bytes.Repeat([]byte("C"), 256),
	})
	require.NoError(h.t, err)
	require.True(h.t, resp.DirectCold)
}

func (h *brHarness) claimAndAckOne(p int) {
	h.t.Helper()
	cl, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
		Pointer: h.ptrs[p], MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "br-w",
	})
	require.NoError(h.t, err)
	require.Len(h.t, cl.Items, 1)
	require.NoError(h.t, h.rep.part.AckLease(h.ctx, AckLeaseReq{
		ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "br-w",
	}))
}

func (h *brHarness) observe(action string, params any) {
	h.t.Helper()
	require.NoError(h.t, h.hub.VerifyInvariants())
	require.Equal(h.t, len(sortedSet(h.hubSelectable))+len(sortedSet(h.hubDeferred)), h.hub.Len(),
		"real ReadyHub.Len() must equal |hubSelectable| + |hubDeferred| at action=%s", action)
	for id := 1; id <= 4; id++ {
		require.Equal(h.t, h.hubDeferred[id], h.hub.IsAwaitingConfirm(h.ptrs[id]),
			"real ReadyHub.IsAwaitingConfirm(p%d) mismatch at action=%s", id, action)
	}

	h.obs = append(h.obs, v2SpecObs{
		Action: action,
		Params: params,
		State: map[string]any{
			"scenario":              h.scenario,
			"dramReady":             sortedSet(h.dramReady),
			"dramFuture":            sortedSet(h.dramFuture),
			"coldReady":             sortedSet(h.coldReady),
			"tableDeferred":         sortedSet(h.tableDeferred),
			"hubSelectable":         sortedSet(h.hubSelectable),
			"hubDeferred":           sortedSet(h.hubDeferred),
			"rotationQueue":         slices.Clone(h.rotationQueue),
			"dramOverflowed":        h.dramOverflowed,
			"claimsSinceProbe":      h.claimsSinceProbe,
			"dispatchesSinceRotate": h.dispatchesSinceRotate,
			"probeCursor":           h.probeCursor,
			"readyGen":              h.readyGen,
			"hubAuthSeq":            h.hubAuthSeq,
			"sampledGen":            h.sampledGen,
			"waiterState":           h.waiterState,
			"needsRetry":            h.needsRetry,
			"budgetHitUsed":         h.budgetHitUsed,
			"whaleArrived":          h.whaleArrived,
			"deferredArrived":       h.deferredArrived,
			"claimableArrived":      h.claimableArrived,
			"onReadyTried":          h.onReadyTried,
			"probeSnapPtr":          h.probeSnapPtr,
			"probeSnapSeq":          h.probeSnapSeq,
			"probeSnapUsed":         h.probeSnapUsed,
			"waitRaceUsed":          h.waitRaceUsed,
			"dramProbeRan":          h.dramProbeRan,
			"claimedCold":           sortedSet(h.claimedCold),
			"lostWake":              h.lostWake,
		},
	})
}

func TestQueueBoundedReadyV2Conform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// 1. all_cold: direct-cold pointers -> PreParkColdBudgetHit -> RetryTimerWake
	// -> PreParkColdProbe + ClaimNext drain to empty!
	t.Run("AllCold_BudgetHitRetryAndDrain", func(t *testing.T) {
		h := newBRHarness(t, 7501, "all_cold")
		// Enqueue direct-cold items on p1, p3, p4 and advance clock so all 3 are due,
		// clearing hub so Init starts with hubSelectable={} and coldReady={1,3,4}.
		for _, pid := range []int{1, 3, 4} {
			h.enqueueCold(pid)
			h.hub.OnPointerEmpty(h.ptrs[pid])
			h.coldReady[pid] = true
		}
		h.clk.Advance(time.Duration(DefaultDirectColdLeadMS+10_000) * time.Millisecond)
		h.observe("", nil)

		// Budget hit arms retry timer and parks waiter.
		h.budgetHitUsed = true
		h.needsRetry = true
		h.waiterState = "parked"
		h.observe("PreParkColdBudgetHit", nil)

		// SimClock fires retry wake.
		h.clk.Advance(50 * time.Millisecond)
		h.waiterState = "idle"
		h.needsRetry = false
		h.observe("RetryTimerWake", nil)

		// Drain p1, p3, p4 via PreParkColdProbe -> SelectNext -> ClaimBatch + AckLease!
		for _, pid := range []int{1, 3, 4} {
			h.hub.SeedOverflowReady([]queue.ReadyEvent{{
				Kind: queue.ReadyEventReady, Pointer: h.ptrs[pid], MinAtMS: h.atMSOf(pid), Count: 1,
			}}, false, h.clk.NowMS())
			h.hubSelectable[pid] = true
			h.probeCursor = pid
			h.observe("PreParkColdProbe", nil)

			sel, _, _, _, ok := h.hub.SelectNext(h.clk.NowMS(), 0)
			require.True(t, ok)
			require.Equal(t, h.ptrs[pid], sel)
			h.claimAndAckOne(pid)
			delete(h.coldReady, pid)
			delete(h.hubSelectable, pid)
			h.claimedCold[pid] = true
			if h.dispatchesSinceRotate < 2 {
				h.dispatchesSinceRotate++
			}
			h.observe("ClaimNext", nil)
		}

		requireV2SpecConform(t, bin, "QueueBoundedReady_V2_AllColdDrain",
			"QueueBoundedReady.tla", "QueueBoundedReady_V2_Conformance.cfg", 0, h.obs)
	})

	// 2. sustained_load: per-scope whale cap eviction + active-claim cold rotation probe
	// + OnReadyEvent rotation protection + dedicated rotation dispatch beyond TopN!
	t.Run("SustainedLoad_WhaleEvictAndColdRotationBeyondTopN", func(t *testing.T) {
		h := newBRHarness(t, 7502, "sustained_load")
		// Seed hot p1 in Scope 1 (in hubSelectable) and cold p3 (Scope 2), p4 (Scope 3).
		h.enqueueHot(1, h.atMSOf(1))
		h.enqueueCold(3)
		h.enqueueCold(4)
		h.hub.OnPointerEmpty(h.ptrs[3])
		h.hub.OnPointerEmpty(h.ptrs[4])
		h.clk.Advance(time.Duration(DefaultDirectColdLeadMS+10_000) * time.Millisecond)
		h.dramReady[1] = true
		h.hubSelectable[1] = true
		h.coldReady[3] = true
		h.coldReady[4] = true
		h.observe("", nil)

		// WhaleArrive: earlier-due p2 arrives in Scope 1 -> ReadySink triggers per-scope eviction (p1 -> p2)!
		h.enqueueHot(2, h.atMSOf(2))
		h.whaleArrived = true
		h.dramReady[2] = true
		delete(h.hubSelectable, 1)
		h.hubSelectable[2] = true
		h.dramOverflowed = true
		h.observe("WhaleArrive", nil)

		// Claim #1 on Scope 1 (p2 replenished).
		sel, _, _, _, ok := h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[2], sel)
		h.claimAndAckOne(2)
		h.enqueueHot(2, h.atMSOf(2))
		h.claimsSinceProbe = 1
		h.dispatchesSinceRotate = 1
		h.observe("ClaimNext", nil)

		// Claim #2 on Scope 1 hits ProbeInterval=2 -> active-claim rotation probe discovers cold p3!
		sel, _, _, _, ok = h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[2], sel)
		h.claimAndAckOne(2)
		h.enqueueHot(2, h.atMSOf(2))
		require.Equal(t, 1, h.hub.SeedOverflowReady([]queue.ReadyEvent{{
			Kind: queue.ReadyEventReady, Pointer: h.ptrs[3], MinAtMS: h.atMSOf(3), Count: 1,
		}}, true, h.clk.NowMS()))
		h.hubSelectable[3] = true
		h.rotationQueue = []int{3}
		h.claimsSinceProbe = 0
		h.dispatchesSinceRotate = 2
		h.probeCursor = 3
		h.observe("ClaimNext", nil)

		// Claim #3 hits RotateDispatchInterval=2 -> dispatches rotated cold p3!
		sel, _, _, _, ok = h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[3], sel)
		h.claimAndAckOne(3)
		delete(h.coldReady, 3)
		delete(h.hubSelectable, 3)
		h.rotationQueue = []int{}
		h.claimedCold[3] = true
		h.claimsSinceProbe = 1
		h.dispatchesSinceRotate = 0
		h.observe("ClaimNext", nil)

		// Claim #4 on Scope 1 hits ProbeInterval=2 -> active-claim rotation probe discovers cold p4 (Scope 3)!
		sel, _, _, _, ok = h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[2], sel)
		h.claimAndAckOne(2)
		h.enqueueHot(2, h.atMSOf(2))
		require.Equal(t, 1, h.hub.SeedOverflowReady([]queue.ReadyEvent{{
			Kind: queue.ReadyEventReady, Pointer: h.ptrs[4], MinAtMS: h.atMSOf(4), Count: 1,
		}}, true, h.clk.NowMS()))
		h.hubSelectable[4] = true
		h.rotationQueue = []int{4}
		h.claimsSinceProbe = 0
		h.dispatchesSinceRotate = 1
		h.probeCursor = 4
		h.observe("ClaimNext", nil)

		// OnReadyEventEarlierResident: earlier resident p3 arrives while p4 is protected in rotationQueue!
		// Hub cap=2 (p2 + p4): p2 is earlier than p3, p4 is protected in rotationQueue -> p3 overflows!
		h.enqueueHot(3, h.atMSOf(3))
		h.onReadyTried = true
		h.dramReady[3] = true
		h.dramOverflowed = true
		h.observe("OnReadyEventEarlierResident", nil)

		// Claim #5 on p2 advances dispatchesSinceRotate -> 2; Claim #6 dispatches protected rotated p4!
		sel, _, _, _, ok = h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[2], sel)
		h.claimAndAckOne(2)
		h.enqueueHot(2, h.atMSOf(2))
		h.claimsSinceProbe = 1
		h.dispatchesSinceRotate = 2
		h.onReadyTried = false
		h.observe("ClaimNext", nil)

		sel, _, _, _, ok = h.hub.SelectNext(h.clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, h.ptrs[4], sel)
		h.claimAndAckOne(4)
		delete(h.coldReady, 4)
		delete(h.hubSelectable, 4)
		h.rotationQueue = []int{}
		h.claimedCold[4] = true
		h.claimsSinceProbe = 0
		h.dispatchesSinceRotate = 0
		h.observe("ClaimNext", nil)

		requireV2SpecConform(t, bin, "QueueBoundedReady_V2_SustainedLoadRotation",
			"QueueBoundedReady.tla", "QueueBoundedReady_V2_Conformance.cfg", 0, h.obs)
	})

	// 3. deferred_and_wait: provisional deferral, claimable-over-deferred eviction,
	// split-lock stale probe rejection via hubAuthSeq, readyGen waiter park check, and drain!
	t.Run("DeferredAndWait_ClaimableOverDeferredStaleProbeAndWaiterGen", func(t *testing.T) {
		h := newBRHarness(t, 7503, "deferred_and_wait")
		// Enqueue p1 and p3, advance clock so they are due, provisionally claim both,
		// and mark deferred in real ReadyHub!
		for _, pid := range []int{1, 3} {
			h.enqueueHot(pid, h.atMSOf(pid))
		}
		h.clk.Advance(time.Second)
		for _, pid := range []int{1, 3} {
			cl, err := h.rep.part.ClaimBatch(h.ctx, ClaimBatchReq{
				Pointer: h.ptrs[pid], MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "prov",
			})
			require.NoError(t, err)
			require.Len(t, cl.Items, 1)
			h.provToks[pid] = cl.Items[0].Token
			h.provKeys[pid] = cl.Items[0].ItemKey
			deadline := h.clk.NowMS() + int64(pid)*1000
			h.hub.OnReadyEvent(queue.ReadyEvent{
				Kind:                    queue.ReadyEventReady,
				Pointer:                 h.ptrs[pid],
				MinAtMS:                 h.atMSOf(pid),
				Count:                   1,
				EventSeq:                1,
				AwaitingConfirm:         true,
				ProvisionalLeaseUntilMS: deadline,
			})
			h.tableDeferred[pid] = true
			h.hubDeferred[pid] = true
		}
		h.observe("", nil)

		// 1. ClaimableArriveAgainstDeferred: p4 arrives claimable -> evicts latest-deadline deferred p3!
		h.enqueueHot(4, h.atMSOf(4))
		h.hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: h.ptrs[4], MinAtMS: h.atMSOf(4), Count: 1, EventSeq: 2,
		})
		h.claimableArrived = true
		h.dramReady[4] = true
		h.readyGen = 2
		h.hubAuthSeq = 2
		delete(h.hubDeferred, 3)
		h.hubSelectable[4] = true
		h.dramOverflowed = true
		h.observe("ClaimableArriveAgainstDeferred", nil)

		// 2. BeginStaleDeferredProbe -> ReleaseDeferred(1) (real Scavenge clears prov lease on p1)
		// -> CommitStaleDeferredProbe rejected by hubAuthSeq!
		h.probeSnapUsed = true
		h.probeSnapPtr = 1
		h.probeSnapSeq = h.readyGen
		h.observe("BeginStaleDeferredProbe", nil)

		h.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
			ItemIDHash: h.provKeys[1], LeaseToken: h.provToks[1].Token,
		}})
		h.hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: h.ptrs[1], MinAtMS: h.atMSOf(1), Count: 1, EventSeq: 3,
		})
		delete(h.tableDeferred, 1)
		delete(h.hubDeferred, 1)
		h.dramReady[1] = true
		h.hubSelectable[1] = true
		h.readyGen = 3
		h.hubAuthSeq = 3
		h.observe("ReleaseDeferred", []any{1})

		// Stale probe tries to re-defer p1 with old EventSeq=2 <= hubAuthSeq=3 -> rejected!
		h.hub.SeedOverflowReady([]queue.ReadyEvent{{
			Kind:                    queue.ReadyEventReady,
			Pointer:                 h.ptrs[1],
			MinAtMS:                 h.atMSOf(1),
			Count:                   1,
			EventSeq:                uint64(h.probeSnapSeq),
			AwaitingConfirm:         true,
			ProvisionalLeaseUntilMS: h.baseMS + 1000,
		}}, false, h.clk.NowMS())
		require.False(t, h.hub.IsAwaitingConfirm(h.ptrs[1]), "stale probe must NOT re-defer confirmed p1")
		h.probeSnapPtr = 0
		h.probeSnapSeq = 0
		h.observe("CommitStaleDeferredProbe", nil)

		// 3. Drain selectable p1 and p4 so hubSelectable becomes empty for WaiterBeginProbe!
		for _, pid := range []int{1, 4} {
			sel, _, _, _, ok := h.hub.SelectNext(h.clk.NowMS(), 0)
			require.True(t, ok)
			require.Equal(t, h.ptrs[pid], sel)
			h.claimAndAckOne(pid)
			delete(h.dramReady, pid)
			delete(h.hubSelectable, pid)
			if h.dispatchesSinceRotate < 2 {
				h.dispatchesSinceRotate++
			}
			h.observe("ClaimNext", nil)
		}

		// 4. WaiterBeginProbe -> ReadyArriveWhileProbing (p2 arrives!) -> WaiterTryPark refuses to park!
		h.waiterState = "probing"
		h.sampledGen = h.readyGen
		h.observe("WaiterBeginProbe", nil)

		h.waitRaceUsed = true
		h.dramReady[2] = true
		h.readyGen = 4
		h.dramOverflowed = true
		h.observe("ReadyArriveWhileProbing", nil)

		// Waiter checks readyGen != sampledGen -> refuses to park (lostWake = FALSE)!
		h.waiterState = "idle"
		h.observe("WaiterTryPark", nil)

		// ReleaseDeferred(3) and drain p2 & p3!
		h.enqueueHot(2, h.atMSOf(2))
		h.hubSelectable[2] = true
		h.observe("ProbeOverflowDRAM", nil)

		h.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
			ItemIDHash: h.provKeys[3], LeaseToken: h.provToks[3].Token,
		}})
		h.hub.OnReadyEvent(queue.ReadyEvent{
			Kind: queue.ReadyEventReady, Pointer: h.ptrs[3], MinAtMS: h.atMSOf(3), Count: 1, EventSeq: 5,
		})
		delete(h.tableDeferred, 3)
		h.dramReady[3] = true
		h.hubSelectable[3] = true
		h.readyGen = 5
		h.hubAuthSeq = 5
		h.observe("ReleaseDeferred", []any{3})

		requireV2SpecConform(t, bin, "QueueBoundedReady_V2_DeferredAndWait",
			"QueueBoundedReady.tla", "QueueBoundedReady_V2_Conformance.cfg", 0, h.obs)

		// Negative control: corrupt trace where waiter misses readyGen bump and parks while p2 is due
		// (lostWake = true -> violates InvNoLostWake)!
		bad := cloneV2SpecTrace(t, h.obs)
		for i := range bad {
			if bad[i].Action == "WaiterTryPark" {
				bad[i].State["waiterState"] = "parked"
				bad[i].State["lostWake"] = true
				bad = bad[:i+1]
				break
			}
		}
		requireV2SpecConformRejected(t, bin, "QueueBoundedReady_V2_NegLostWake",
			"QueueBoundedReady.tla", "QueueBoundedReady_V2_Conformance.cfg", 0, bad)
	})

	// 4. Real ReadySink pause/unpause, ParkBucket/WakeGroup, and spill/reclaim callbacks.
	t.Run("ReadySink_PauseParkWakeSpillReclaim", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 9, 5, 1, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 7504, clk, 56, 1, RolePrimary, nil)
		ctx := context.Background()
		ptr := makePtr(56, 56, 1)
		now := clk.NowMS()

		_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("sink-1"), GroupID: makeGroupID(now, 1),
			AtMS: now, Payload: bytes.Repeat([]byte("P"), 512),
		})
		require.NoError(t, err)
		r.sink.mu.Lock()
		require.NotEmpty(t, r.sink.ready)
		r.sink.mu.Unlock()

		// ParkBucket -> OnPointerParked; WakeGroup -> OnPointerUnparked!
		require.NoError(t, r.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 10_000}))
		require.NoError(t, r.part.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4}))
		r.sink.mu.Lock()
		require.Contains(t, r.sink.parked, ptr)
		require.Contains(t, r.sink.unparked, ptr)
		r.sink.mu.Unlock()

		// PauseScope / UnpauseScope + Spill (TryReclaimBytes) + Drain -> OnPointerEmpty!
		require.NoError(t, r.part.PauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptr.Scope.L4}))
		require.Greater(t, r.part.TryReclaimBytes(1<<20), int64(0))
		require.NoError(t, r.part.UnpauseScope(ctx, queue.PauseScopeReq{Level: 4, ScopeID: ptr.Scope.L4}))
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}))
		r.sink.mu.Lock()
		require.Contains(t, r.sink.empty, ptr)
		r.sink.mu.Unlock()
	})
}

// =============================================================================
// 6. CommitLeaseAtomicity.tla (CommitLeaseAtomicity_PointInTimeCancel.cfg)
//    Real staged-envelope point-in-time cancel race + Arena exhaustion/rollback
//    (-hidden 0, zero -stutter, zero wildcards)
// =============================================================================

func TestCommitLeaseAtomicityPointInTimeCancelConform(t *testing.T) {
	bin := findCoreSpecEverystate(t)

	// Subtest 1: Real staged-envelope point-in-time cancel race!
	// CommitLease(P, tok1, [S1, S2]) is prepared/staged BEFORE CancelItem(S2) applies.
	// CancelItem(S2) applies at seq N; then the staged CommitLease envelope applies at seq N+1.
	// Under CommitLeaseAtomicity_PointInTimeCancel.cfg (CancelBlocksEnqueue=FALSE),
	// CommitLease succeeds atomically (P=done, S1=queued, S2=queued, ExactArenaAccounting)!
	t.Run("StagedEnvelopePointInTimeCancelRace", func(t *testing.T) {
		h := newV2CLAHarness(t, 7601)
		h.observe("")

		// Stage CommitLease(P, tok1, [S1, S2]) via real WALOp construction (seq N+1).
		stagedOps := h.commitLeaseOps(h.pRealToken)
		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		// Concurrent CancelItem(S2) commits and applies at seq N BEFORE CommitLease applies!
		require.NoError(t, h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{
			Pointer: h.ptr, ItemIDHash: h.s2Hash, GroupID: h.gid,
		}))
		require.True(t, h.rep.part.tracker.hasItemCancel(h.s2Hash))
		h.observe("StageCancelS2")

		// Now apply the staged CommitLease envelope at seq N+1!
		commitEnv, err := EncodeEnvelope(61, 1, h.rep.part.AppliedSeq()+1, stagedOps)
		require.NoError(t, err)
		require.NoError(t, h.rep.part.ApplyEnvelope(h.ctx, commitEnv))
		h.staged = "committed"
		h.observe("ApplyCommitLease")

		// Verify all-or-nothing result on real Partition.
		_, pInProg := h.rep.part.GetInProg(h.pHash)
		require.False(t, pInProg, "P must be acked")
		require.True(t, h.isQueuedHot(h.s1Hash), "S1 must be queued")
		require.True(t, h.isQueuedHot(h.s2Hash), "S2 must be queued despite earlier point-in-time cancel")

		requireCoreSpecConform(t, bin, "CommitLeaseAtomicity_V2_StagedEnvelopePointInTimeCancel",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_PointInTimeCancel.cfg", 0, h.obs)

		// Negative control: corrupt trace modeling BugPartialCommitLease (P acked and S1 queued
		// while S2 aborted and arena slot leaked -> violates AllOrNothingCommitLease & ExactArenaAccounting)!
		bad := make([]v2SpecObs, 0, len(h.obs))
		for _, o := range h.obs[:len(h.obs)-1] {
			bad = append(bad, v2SpecObs{Action: o.Action, State: o.State})
		}
		bad = append(bad, v2SpecObs{
			Action: "ApplyCommitLease",
			State: map[string]any{
				"pState":         "done",
				"pToken":         h.pToken,
				"s1State":        "queued",
				"s2State":        "canceled",
				"arenaFree":      1,
				"arenaUsedOther": 0,
				"staged":         "aborted",
				"stagedToken":    h.stagedToken,
				"pAckedByCommit": true,
				"s1ByCommit":     true,
				"s2ByCommit":     false,
			},
		})
		requireV2SpecConformRejected(t, bin, "CommitLeaseAtomicity_V2_NegPartialCommitLease",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_PointInTimeCancel.cfg", 0, bad)
	})

	// Subtest 2: ArenaConsume (1 slot free -> arenaFree=1) + StageDupS2 atomic rollback +
	// ArenaRelease -> retry, PLUS explicit tight-ArenaMaxBytes ErrArenaFull cold-spill verification!
	t.Run("ArenaPressureAtomicRollbackAndTightArenaErrArenaFull", func(t *testing.T) {
		// Part A: ArenaConsume (arenaFree=1) + StageDupS2 -> CommitLease atomic abort
		// (zero leaked Arena slots, zero partial ack) -> verified against PointInTimeCancel.cfg.
		h := newV2CLAHarness(t, 7602)
		h.observe("")

		o1ID := []byte("v2-cla-other-1")
		o1Hash := queue.HashItemID(o1ID)
		h.otherHashes = append(h.otherHashes, o1Hash)
		_, err := h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: o1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("o1"),
		})
		require.NoError(t, err)
		h.observe("ArenaConsume")

		_, err = h.rep.part.Enqueue(h.ctx, queue.EnqueueReq{
			Pointer: h.ptr, ItemID: h.s2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("dup-s2"),
		})
		require.NoError(t, err)
		h.s2PreEnqueued = true
		h.observe("StageDupS2")

		h.staged = "pending"
		h.stagedToken = h.pToken
		h.observe("StageCommitLease")

		liveBefore := h.rep.part.Arena().Stats().LiveItems
		_, err = h.rep.part.CommitLease(h.ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: h.pHash, Token: h.pRealToken, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{Pointer: h.ptr, ItemID: h.s1ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s1")},
				{Pointer: h.ptr, ItemID: h.s2ID, GroupID: h.gid, AtMS: h.clk.NowMS(), Payload: []byte("s2")},
			},
		})
		require.ErrorIs(t, err, queue.ErrDuplicateItem)
		// Also apply as a replicated envelope to prove apply-time rollback leaks zero Arena slots.
		env, err := EncodeEnvelope(61, 1, h.rep.part.AppliedSeq()+1, h.commitLeaseOps(h.pRealToken))
		require.NoError(t, err)
		require.NoError(t, h.rep.part.ApplyEnvelope(h.ctx, env))
		require.Equal(t, liveBefore, h.rep.part.Arena().Stats().LiveItems, "aborted CommitLease must leak zero Arena items")
		h.staged = "aborted"
		h.observe("ApplyCommitLease")

		require.NoError(t, h.rep.part.CancelItem(h.ctx, queue.CancelItemReq{
			Pointer: h.ptr, ItemIDHash: o1Hash, GroupID: h.gid,
		}))
		h.observe("ArenaRelease")

		requireCoreSpecConform(t, bin, "CommitLeaseAtomicity_V2_ArenaPressureAtomicAbort",
			"CommitLeaseAtomicity.tla", "CommitLeaseAtomicity_PointInTimeCancel.cfg", 0, h.obs)

		// Part B: Tight-ArenaMaxBytes test proving real p.Arena().Alloc returns queue.ErrArenaFull
		// on Queue v2 and Queue v2's elastic cold overflow keeps CommitLease all-or-nothing
		// with zero leaked Arena bytes (unlike legacy v1 which aborted with ErrArenaFull).
		clk := sim.NewSimClock(time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC))
		// 1 slab (64 KiB) with 32 KiB payloads fits at most 1 item in Arena; second hits ErrArenaFull!
		tight := newTestReplica(t, 7603, clk, 69, 1, RolePrimary, func(c *Config) {
			c.ArenaMaxBytes = 64 << 10
		})
		ptr := makePtr(69, 69, 1)
		gid := makeGroupID(clk.NowMS(), 1)
		bigPay := bytes.Repeat([]byte("X"), 28<<10)

		_, err = tight.part.Enqueue(context.Background(), queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("tight-P"), GroupID: gid, AtMS: clk.NowMS(), Payload: bigPay,
		})
		require.NoError(t, err)
		cl, err := tight.part.ClaimBatch(context.Background(), ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000, ClientID: "w1",
		})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)

		// Verify direct Arena.Alloc genuinely returns queue.ErrArenaFull when saturated!
		filler, ferr := tight.part.Arena().Alloc(ptr.Scope.L1, bytes.Repeat([]byte("F"), 28<<10))
		require.NoError(t, ferr)
		_, fullErr := tight.part.Arena().Alloc(ptr.Scope.L1, bigPay)
		require.ErrorIs(t, fullErr, queue.ErrArenaFull)

		// Now execute CommitLease(P, [S1, S2]) under Arena saturation:
		// P frees its slot -> S1 allocates hot -> S2 hits ErrArenaFull internally and spills
		// transparently to coldstore, maintaining all-or-nothing atomicity with 0 leaked Arena slots!
		resps, err := tight.part.CommitLease(context.Background(), CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "w1"},
			Next: []queue.EnqueueReq{
				{Pointer: ptr, ItemID: []byte("tight-S1"), GroupID: gid, AtMS: clk.NowMS(), Payload: bigPay},
				{Pointer: ptr, ItemID: []byte("tight-S2"), GroupID: gid, AtMS: clk.NowMS(), Payload: bigPay},
			},
		})
		require.NoError(t, err)
		require.Len(t, resps, 2)
		tight.part.Arena().Free(filler)

		st := tight.part.Stats()
		require.Zero(t, st.InProgItems, "P must be acked")
		require.Equal(t, int64(2), st.HotItems+st.ColdItems, "both S1 and S2 must be durably queued")
		require.GreaterOrEqual(t, st.ColdItems, int64(1), "ErrArenaFull on S2 must trigger transparent cold spill")
		require.Equal(t, st.HotItems, tight.part.Arena().Stats().LiveItems, "zero leaked Arena items")
	})
}
