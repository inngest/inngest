package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/stretchr/testify/require"
)

const partitionMoveConformHiddenSteps = 2

type partitionMoveObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state"`
}

// recordingPartMoveTransport wraps a real PartitionMoveTransport and invokes
// callbacks immediately after each successful real migration RPC so the trace
// recorder captures exact intermediate states (such as ActivateDest strictly
// before CmdPartitionAckActivated).
type recordingPartMoveTransport struct {
	inner PartitionMoveTransport

	onSnapInstalled func(targetGroup uint32, resp PartSnapInstallResp)
	onTailInstalled func(targetGroup uint32, batches int, resp PartTailInstallResp)
	onFrozen        func(srcGroup uint32, resp PartFreezeResp)
	onActivated     func(targetGroup uint32, epoch partition.OwnershipEpoch, resp PartActivateResp)
	onUnfrozen      func(srcGroup uint32, expEpoch, newEpoch partition.OwnershipEpoch, resp PartUnfreezeResp)
}

func (r *recordingPartMoveTransport) ReadSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error) {
	return r.inner.ReadSnapshotChunk(ctx, groupID, req)
}

func (r *recordingPartMoveTransport) InstallSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapInstallReq) (PartSnapInstallResp, error) {
	resp, err := r.inner.InstallSnapshotChunk(ctx, groupID, req)
	if err == nil && resp.Err.OK() && req.Final && resp.SnapInstalled && r.onSnapInstalled != nil {
		r.onSnapInstalled(groupID, resp)
	}
	return resp, err
}

func (r *recordingPartMoveTransport) FetchTail(ctx context.Context, groupID uint32, req PartTailFetchReq) (PartTailFetchResp, error) {
	return r.inner.FetchTail(ctx, groupID, req)
}

func (r *recordingPartMoveTransport) InstallTail(ctx context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error) {
	resp, err := r.inner.InstallTail(ctx, groupID, req)
	if err == nil && resp.Err.OK() && len(req.Batches) > 0 && r.onTailInstalled != nil {
		r.onTailInstalled(groupID, len(req.Batches), resp)
	}
	return resp, err
}

func (r *recordingPartMoveTransport) FreezePartition(ctx context.Context, groupID uint32, req PartFreezeReq) (PartFreezeResp, error) {
	resp, err := r.inner.FreezePartition(ctx, groupID, req)
	if err == nil && resp.Err.OK() && resp.Committed && r.onFrozen != nil {
		r.onFrozen(groupID, resp)
	}
	return resp, err
}

func (r *recordingPartMoveTransport) PartitionStatus(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error) {
	return r.inner.PartitionStatus(ctx, groupID, req)
}

func (r *recordingPartMoveTransport) ActivatePartition(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error) {
	resp, err := r.inner.ActivatePartition(ctx, groupID, req)
	if err == nil && resp.Err.OK() && resp.Activated && r.onActivated != nil {
		r.onActivated(groupID, req.Epoch, resp)
	}
	return resp, err
}

func (r *recordingPartMoveTransport) UnfreezePartition(ctx context.Context, groupID uint32, req PartUnfreezeReq) (PartUnfreezeResp, error) {
	resp, err := r.inner.UnfreezePartition(ctx, groupID, req)
	if err == nil && resp.Err.OK() && resp.Unfrozen && r.onUnfrozen != nil {
		r.onUnfrozen(groupID, req.ExpectedEpoch, req.NewEpoch, resp)
	}
	return resp, err
}

func (r *recordingPartMoveTransport) ReclaimPartition(ctx context.Context, groupID uint32, req PartReclaimReq) (PartReclaimResp, error) {
	return r.inner.ReclaimPartition(ctx, groupID, req)
}

type groupSnapCache struct {
	active        bool
	reclaimed     bool
	freezeState   string
	frozenAt      int
	frozenEpoch   int
	localEpoch    int
	ackedEpoch    int
	committedSeq  int
	snapInstalled bool
	snapEpoch     int
	durableSeq    int
}

// partitionMoveTraceRecorder observes real Go cluster state (MemCoordinator Table
// + ControllerPartitionHealth + real KVGroup partition states) and emits JSONL
// observations mapped to cluster/spec/ClusterPartitionMove.tla.
type partitionMoveTraceRecorder struct {
	t      *testing.T
	tc     *kvTestCluster
	ctrl   *Controller
	health *ControllerPartitionHealth
	partID partition.PartitionID
	g1     uint32
	g2     uint32

	mu       sync.Mutex
	lastSnap map[string]groupSnapCache
	obs      []partitionMoveObs
}

func newPartitionMoveTraceRecorder(
	t *testing.T,
	tc *kvTestCluster,
	ctrl *Controller,
	partID partition.PartitionID,
	g1, g2 uint32,
) *partitionMoveTraceRecorder {
	t.Helper()
	return &partitionMoveTraceRecorder{
		t:      t,
		tc:     tc,
		ctrl:   ctrl,
		health: NewControllerPartitionHealth(ctrl),
		partID: partID,
		g1:     g1,
		g2:     g2,
		lastSnap: map[string]groupSnapCache{
			"G1": {freezeState: "none"},
			"G2": {freezeState: "none"},
			"G3": {freezeState: "none"},
		},
	}
}

func (r *partitionMoveTraceRecorder) groupName(gid uint32) string {
	switch gid {
	case 0:
		return "None"
	case r.g1:
		return "G1"
	case r.g2:
		return "G2"
	default:
		r.t.Fatalf("unexpected group ID %d", gid)
		return "None"
	}
}

func (r *partitionMoveTraceRecorder) readGroupLocked(tbl *Table, gid uint32, name string) (groupSnapCache, bool) {
	alive := r.health.IsGroupAlive(tbl, gid)
	if !alive {
		return r.lastSnap[name], false
	}
	sr, ok := tbl.Shard(gid)
	if !ok || sr.Primary == "" {
		return r.lastSnap[name], false
	}
	r.tc.closedMu.Lock()
	node := r.tc.nodes[sr.Primary]
	closed := r.tc.closedNodes[sr.Primary]
	r.tc.closedMu.Unlock()
	if node == nil || closed {
		return r.lastSnap[name], false
	}
	kvg := node.KVGroup(gid)
	if kvg == nil {
		return r.lastSnap[name], false
	}

	snap := groupSnapCache{freezeState: "none"}
	p := kvg.partition(r.partID)
	if p == nil {
		snap.reclaimed = kvg.meta.ReclaimedBelowFor(r.partID) > 0
		snap.ackedEpoch = int(kvg.meta.CPActivatedEpochFor(r.partID))
	} else {
		p.Mu.RLock()
		snap.active = p.Active
		snap.reclaimed = p.Reclaimed
		if p.Frozen {
			snap.freezeState = "committed"
			snap.frozenAt = int(p.FrozenAtSeq)
			snap.frozenEpoch = int(p.FrozenEpoch)
		}
		snap.localEpoch = int(p.LocalEpoch)
		snap.ackedEpoch = int(p.CPActivatedEpoch)
		snap.snapInstalled = p.SnapInstalled
		snap.snapEpoch = int(p.SnapEpoch)
		snapSeq := int(p.SnapSeq)
		committedSeq := int(p.CommittedSeq)
		p.Mu.RUnlock()

		var appliedPartSeq int
		if p.tbl != nil {
			appliedPartSeq = int(p.tbl.AppliedPartitionSeq())
		}
		durableSeq := max(committedSeq, appliedPartSeq)
		if snap.snapInstalled && snapSeq > durableSeq {
			durableSeq = snapSeq
		}
		snap.committedSeq = durableSeq
		snap.durableSeq = durableSeq
	}
	r.lastSnap[name] = snap
	return snap, true
}

func (r *partitionMoveTraceRecorder) record(action string, params []any, migPhase string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	tbl := r.tc.coord.Table()
	row, ok := tbl.Partition(r.partID)
	require.True(r.t, ok, "partition %d missing from table", r.partID)

	g1Snap, g1Alive := r.readGroupLocked(tbl, r.g1, "G1")
	g2Snap, g2Alive := r.readGroupLocked(tbl, r.g2, "G2")
	g3Snap := groupSnapCache{freezeState: "none"}

	snaps := map[string]groupSnapCache{"G1": g1Snap, "G2": g2Snap, "G3": g3Snap}
	ownerName := r.groupName(row.OwnerGroupID)
	srcName := "None"
	targetName := "None"
	freezeSent := false
	if row.Migration != nil {
		srcName = r.groupName(row.Migration.SrcGroupID)
		targetName = r.groupName(row.Migration.TargetGroupID)
		freezeSent = row.Migration.FreezeSent
	}

	groupEpoch := map[string]any{"...": 0, "G3": 0}
	for _, gname := range []string{"G1", "G2"} {
		if snaps[gname].active {
			groupEpoch[gname] = snaps[gname].localEpoch
		}
	}

	state := map[string]any{
		"ownerGroup":       ownerName,
		"cpEpoch":          int(row.OwnershipEpoch),
		"srcGroup":         srcName,
		"targetGroup":      targetName,
		"cpFreezeSent":     freezeSent,
		"cpOwnerActivated": row.OwnerActivated,
		"migPhase":         migPhase,
		"groupAlive": map[string]any{
			"G1": g1Alive,
			"G2": g2Alive,
			"G3": true,
		},
		"groupActive": map[string]any{
			"G1": g1Snap.active,
			"G2": g2Snap.active,
			"G3": false,
		},
		"groupReclaimed": map[string]any{
			"G1": g1Snap.reclaimed,
			"G2": g2Snap.reclaimed,
			"G3": false,
		},
		"groupFreezeState": map[string]any{
			"G1": g1Snap.freezeState,
			"G2": g2Snap.freezeState,
			"G3": "none",
		},
		"groupFrozenAt": map[string]any{
			"G1": g1Snap.frozenAt,
			"G2": g2Snap.frozenAt,
			"G3": 0,
		},
		"groupFrozenEpoch": map[string]any{
			"G1": g1Snap.frozenEpoch,
			"G2": g2Snap.frozenEpoch,
			"G3": 0,
		},
		"groupEpoch": groupEpoch,
	}

	// Assert active owner's real PartitionSeq and real cpActivatedEpoch whenever
	// owner is alive and not frozen (matching ClusterPartitionMove.tla).
	ownerSnap := snaps[ownerName]
	ownerAlive := (ownerName == "G1" && g1Alive) || (ownerName == "G2" && g2Alive)
	if ownerAlive && ownerSnap.active {
		state["groupCommittedSeq"] = map[string]any{
			ownerName: ownerSnap.committedSeq,
			"...":     0,
		}
		if ownerSnap.freezeState == "none" {
			state["groupAckedEpoch"] = map[string]any{
				ownerName: ownerSnap.ackedEpoch,
				"...":     0,
			}
		}
	} else if action == "Init" || migPhase == "idle" {
		state["groupCommittedSeq"] = map[string]any{
			ownerName: ownerSnap.committedSeq,
			"...":     0,
		}
	}

	if migPhase == "idle" {
		state["destSnapInstalled"] = map[string]any{
			"G1": false,
			"G2": false,
			"G3": false,
		}
	} else if targetName != "None" {
		tSnap := snaps[targetName]
		tAlive := (targetName == "G1" && g1Alive) || (targetName == "G2" && g2Alive)
		if tAlive {
			wantSnapEpoch := int(row.OwnershipEpoch)
			if ownerName == targetName && row.OwnershipEpoch > 1 {
				wantSnapEpoch = int(row.OwnershipEpoch - 1)
			}
			installed := tSnap.snapInstalled && tSnap.snapEpoch == wantSnapEpoch
			state["destSnapInstalled"] = map[string]any{
				targetName: installed,
				"...":      0,
			}
			if installed {
				state["destDurableSeq"] = map[string]any{
					targetName: tSnap.durableSeq,
					"...":      0,
				}
			}
		}
	}

	r.obs = append(r.obs, partitionMoveObs{
		Action: action,
		Params: params,
		State:  state,
	})
}

func (r *partitionMoveTraceRecorder) export() []partitionMoveObs {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]partitionMoveObs, len(r.obs))
	copy(out, r.obs)
	return out
}

func partitionMoveSpecDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "spec")
}

func writePartitionMoveTrace(t *testing.T, name string, obs []partitionMoveObs) string {
	t.Helper()
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(sb.String()), 0o600))
	return tracePath
}

// runClusterPartitionMoveConform invokes `everystate conform` against
// cluster/spec/ClusterPartitionMove.tla with ZERO `-stutter`!
func runClusterPartitionMoveConform(
	t *testing.T,
	everystateBin string,
	tracePath string,
	hidden int,
) (string, error) {
	t.Helper()
	specDir := partitionMoveSpecDir(t)
	tmpDir := t.TempDir()

	specBytes, err := os.ReadFile(filepath.Join(specDir, "ClusterPartitionMove.tla"))
	require.NoError(t, err)
	specPath := filepath.Join(tmpDir, "ClusterPartitionMove.tla")
	require.NoError(t, os.WriteFile(specPath, specBytes, 0o600))

	// Reuse ClusterPartitionMove.cfg verbatim (all Bug* = FALSE, all 15 INVARIANTS
	// preserved untouched!), only widening MaxWrites / MaxEpoch slightly to fit
	// multi-hop conformance traces.
	cfgBytes, err := os.ReadFile(filepath.Join(specDir, "ClusterPartitionMove.cfg"))
	require.NoError(t, err)
	cfgStr := string(cfgBytes)
	cfgStr = strings.Replace(cfgStr, "MaxWrites = 2", "MaxWrites = 4", 1)
	cfgStr = strings.Replace(cfgStr, "MaxEpoch = 4", "MaxEpoch = 5", 1)
	cfgPath := filepath.Join(tmpDir, "ClusterPartitionMove.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgStr), 0o600))

	// IMPORTANT: ZERO -stutter!
	args := []string{
		"conform",
		"-hidden", fmt.Sprint(hidden),
		"-limit", "500000",
		"-config", cfgPath,
		"-trace", tracePath,
		specPath,
	}
	cmd := exec.Command(everystateBin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requirePartitionMoveConform(t *testing.T, everystateBin, name string, obs []partitionMoveObs) {
	t.Helper()
	tracePath := writePartitionMoveTrace(t, name, obs)
	out, err := runClusterPartitionMoveConform(t, everystateBin, tracePath, partitionMoveConformHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s, ZERO -stutter, hidden=%d) failed (%v):\n%s\ntrace (%s):\n%s",
			name, partitionMoveConformHiddenSteps, err, out, tracePath, string(traceBytes))
	}
	t.Logf("conformed %s (%d observations, ZERO -stutter): %s", name, len(obs), strings.TrimSpace(out))
}

func requirePartitionMoveRejected(t *testing.T, everystateBin, name string, obs []partitionMoveObs) {
	t.Helper()
	tracePath := writePartitionMoveTrace(t, name, obs)
	out, err := runClusterPartitionMoveConform(t, everystateBin, tracePath, partitionMoveConformHiddenSteps)
	if err == nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("expected mutated trace %s to be REJECTED by everystate conform, but it passed:\n%s\ntrace:\n%s",
			name, out, string(traceBytes))
	}
	t.Logf("mutated trace %s cleanly REJECTED (%v): %s", name, err, strings.TrimSpace(out))
}

type conformClusterHarness struct {
	tc     *kvTestCluster
	ctrl   *Controller
	orch   *PartitionMoveOrchestrator
	rec    *partitionMoveTraceRecorder
	g1     uint32
	g2     uint32
	g2Reps []string
	partID partition.PartitionID
	keys   []kvstore.Key
}

func setupPartitionMoveConformHarness(t *testing.T) *conformClusterHarness {
	t.Helper()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:           6,
		numKVShards:        2,
		rf:                 3,
		useMemEngine:       true,
		useMemTransport:    true,
		reportInterval:     40 * time.Millisecond,
		clientMaxRetries:   30,
		clientRetryBackoff: 10 * time.Millisecond,
	})
	t.Cleanup(tc.close)

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 2)
	g1, g2 := tbl.KVShardIDs[0], tbl.KVShardIDs[1]
	g1Reps := tbl.Shards[g1].Replicas
	g2Reps := slices.Clone(tbl.Shards[g2].Replicas)
	require.Len(t, g1Reps, 3)
	require.Len(t, g2Reps, 3)
	for _, id := range g2Reps {
		require.False(t, slices.Contains(g1Reps, id), "expected disjoint G1/G2 node sets")
	}

	ctrlNode := tc.nodes[g1Reps[0]]
	ctrl := NewController(tc.coord, ctrlNode.ControllerConfig(ControllerConfig{
		Clock:         tc.clk,
		NodeDeadAfter: 300 * time.Millisecond,
		PartitionMoveConfig: PartitionMoveConfig{
			FreezeOnlyWhenZeroLag: true,
		},
	}))
	waitForKVGroupsAlive(t, tc, ctrl, g1, g2)

	partID := tbl.PartitionsForGroup(g1)[0].PartitionID
	keys := findKVKeysForPartition(t, tbl, partID, "conform", 6)

	rec := newPartitionMoveTraceRecorder(t, tc, ctrl, partID, g1, g2)
	// Initial observation (no action field -> matched against Init).
	rec.record("", nil, "idle")

	baseTr := NewTransportPartitionMoveClient(tc.coord.Table, ctrlNode.transport)
	recTr := &recordingPartMoveTransport{
		inner: baseTr,
		onSnapInstalled: func(targetGroup uint32, _ PartSnapInstallResp) {
			rec.record("InstallInitialSnapshot", nil, "snapshotted")
		},
		onTailInstalled: func(targetGroup uint32, _ int, _ PartTailInstallResp) {
			row, _ := tc.coord.Table().Partition(partID)
			if row.Migration != nil && row.Migration.FreezeSent {
				rec.record("InstallFrozenTailStep", nil, "frozen")
			} else {
				rec.record("StreamTail", nil, "streaming")
			}
		},
		onFrozen: func(srcGroup uint32, _ PartFreezeResp) {
			rec.record("ObserveFreeze", nil, "frozen")
		},
		onActivated: func(targetGroup uint32, epoch partition.OwnershipEpoch, _ PartActivateResp) {
			rec.record("ActivateDest", []any{rec.groupName(targetGroup), int(epoch)}, "published")
		},
		onUnfrozen: func(srcGroup uint32, expEpoch, newEpoch partition.OwnershipEpoch, _ PartUnfreezeResp) {
			rec.record("DeliverUnfreezeCmd", []any{rec.groupName(srcGroup), int(expEpoch), int(newEpoch)}, "aborting")
		},
	}

	orch := NewPartitionMoveOrchestrator(
		tc.coord,
		recTr,
		NewControllerPartitionHealth(ctrl),
		PartitionMoveConfig{FreezeOnlyWhenZeroLag: true},
	)

	return &conformClusterHarness{
		tc:     tc,
		ctrl:   ctrl,
		orch:   orch,
		rec:    rec,
		g1:     g1,
		g2:     g2,
		g2Reps: g2Reps,
		partID: partID,
		keys:   keys,
	}
}

func (h *conformClusterHarness) writeKey(t *testing.T, ctx context.Context, idx int, val string) {
	t.Helper()
	_, err := h.tc.client.RefreshTable(ctx)
	require.NoError(t, err)
	_, err = h.tc.client.KVSet(ctx, kvstore.SetReq{
		Key:   h.keys[idx],
		Value: []byte(val),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	row, ok := h.tc.coord.Table().Partition(h.partID)
	require.True(t, ok)
	migPhase := "idle"
	if row.Migration != nil {
		if row.Migration.FreezeSent {
			migPhase = "freezing"
		} else {
			// Check if snapshot already installed on target.
			migPhase = "snapshotted"
		}
	}
	h.rec.record("CommitGroupWrite", []any{h.rec.groupName(row.OwnerGroupID)}, migPhase)
}

func (h *conformClusterHarness) startMove(t *testing.T, ctx context.Context, target uint32) {
	t.Helper()
	_, err := h.orch.StartMove(ctx, 0, h.partID, target)
	require.NoError(t, err)
	h.rec.record("StartMigration", []any{h.rec.groupName(target)}, "preparing")
}

// stepOnce executes one real PartitionMoveOrchestrator.StepPartitionMove and
// records any CP-table transition that occurred (RPC-level transitions are
// already recorded by recordingPartMoveTransport at the exact instant they commit).
func (h *conformClusterHarness) stepOnce(t *testing.T, ctx context.Context) (done bool) {
	t.Helper()
	beforeTbl := h.tc.coord.Table()
	beforeRow, _ := beforeTbl.Partition(h.partID)

	done, err := h.orch.StepPartitionMove(ctx, 0, beforeTbl, h.partID)
	require.NoError(t, err)

	afterTbl := h.tc.coord.Table()
	afterRow, _ := afterTbl.Partition(h.partID)

	// Reconcile live nodes when table version advanced so KVGroup.cpActivatedEpoch
	// reflects OwnerActivated == true immediately on AckActivated!
	if afterTbl.Version > beforeTbl.Version {
		h.reconcileLiveNodes(t, ctx, afterTbl)
	}

	// Emit CP-level transition observations based on exact before -> after table diff.
	switch {
	case beforeRow.Migration != nil && afterRow.Migration != nil &&
		!beforeRow.Migration.FreezeSent && afterRow.Migration.FreezeSent:
		h.rec.record("SendFreezeCmd", nil, "freezing")

	case beforeRow.Migration != nil && afterRow.Migration != nil &&
		beforeRow.OwnerGroupID != afterRow.OwnerGroupID && !afterRow.OwnerActivated:
		h.rec.record("PublishEpoch", []any{h.rec.groupName(afterRow.OwnerGroupID)}, "published")

	case beforeRow.Migration != nil && afterRow.Migration != nil &&
		!beforeRow.OwnerActivated && afterRow.OwnerActivated && !afterRow.Migration.Aborting:
		h.rec.record("AckActivated", []any{h.rec.groupName(afterRow.OwnerGroupID), int(afterRow.OwnershipEpoch)}, "active")

	case beforeRow.Migration != nil && afterRow.Migration != nil &&
		!beforeRow.Migration.Aborting && afterRow.Migration.Aborting:
		if beforeRow.OwnerGroupID != afterRow.OwnerGroupID {
			h.rec.record("RecoverDeadPublishedDest", nil, "aborting")
		} else {
			h.rec.record("AbortPublishEpoch", nil, "aborting")
		}

	case beforeRow.Migration != nil && afterRow.Migration == nil:
		if beforeRow.Migration.Aborting {
			h.rec.record("CompleteAbort", nil, "idle")
		} else if beforeRow.OwnerActivated && beforeRow.OwnerGroupID == beforeRow.Migration.TargetGroupID {
			h.rec.record("ReclaimSource", nil, "idle")
		} else {
			h.rec.record("CancelPreFreezeMigration", nil, "idle")
		}
	}
	return done
}

func (h *conformClusterHarness) reconcileLiveNodes(t *testing.T, ctx context.Context, tbl *Table) {
	t.Helper()
	for _, id := range h.tc.nodeOrder {
		h.tc.closedMu.Lock()
		n := h.tc.nodes[id]
		closed := h.tc.closedNodes[id]
		h.tc.closedMu.Unlock()
		if n == nil || closed {
			continue
		}
		_ = n.ReconcileTable(ctx, tbl)
	}
}

func (h *conformClusterHarness) killTargetG2(t *testing.T, phase string) {
	t.Helper()
	for _, id := range h.g2Reps {
		h.tc.stopNode(id)
	}
	waitForKVGroupDead(t, h.tc, h.ctrl, h.g2)
	h.rec.record("GroupDeath", []any{"G2"}, phase)
}

func clonePartitionMoveObs(in []partitionMoveObs) []partitionMoveObs {
	b, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	var out []partitionMoveObs
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

// TestPartitionMoveTraceConform validates real Go execution traces recorded from
// real multi-node RF3 clusters (Controller + PartitionMoveOrchestrator +
// MemCoordinator + real KVGroups) against cluster/spec/ClusterPartitionMove.tla
// using `everystate conform` with ZERO `-stutter`:
//
//  1. Happy-path 7-step move (G1 -> G2) with pre-snapshot, live-tail, and post-move writes
//  2. Post-freeze abort + unfreeze (G1 -> G2 target death -> AbortPublishEpoch -> Unfreeze -> G1)
//  3. Post-publish dead-dest rollback (G1 -> G2 publish -> target death -> RecoverDeadPublishedDest -> Unfreeze -> G1)
//  4. Multi-hop bounce-back (G1 -> G2 -> G1) with writes at Epoch 1, Epoch 2, and Epoch 3
//  5. Negative mutated-trace controls asserting `everystate conform` REJECTS illegal transitions!
func TestPartitionMoveTraceConform(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)

	var happyTrace []partitionMoveObs

	// 1. Happy-path 7-step move (G1 -> G2).
	t.Run("HappyPath_7Step_G1_to_G2", func(t *testing.T) {
		ctx := context.Background()
		h := setupPartitionMoveConformHarness(t)

		// Write 1 on G1 (Epoch 1), start move G1 -> G2.
		h.writeKey(t, ctx, 0, "ep1-pre-snap")
		h.startMove(t, ctx, h.g2)

		// Step 1b: InstallInitialSnapshot on G2.
		require.False(t, h.stepOnce(t, ctx))

		// Live tail write 2 on G1 after snapshot cut, before freeze!
		h.writeKey(t, ctx, 1, "ep1-live-tail")

		// Drive remaining steps through Step 7 ReclaimSource -> idle.
		for range 12 {
			if h.stepOnce(t, ctx) {
				break
			}
		}

		// Write 3 on new owner G2 (Epoch 2).
		h.writeKey(t, ctx, 2, "ep2-post-move")

		obs := h.rec.export()
		require.GreaterOrEqual(t, len(obs), 11, "expected full 7-step trace observations")
		requirePartitionMoveConform(t, everystateBin, "happy_path_g1_to_g2", obs)
		happyTrace = obs
	})

	// 2. Post-freeze abort + unfreeze (G1 -> G2 abort -> G1).
	t.Run("PostFreezeAbort_Unfreeze_G1", func(t *testing.T) {
		ctx := context.Background()
		h := setupPartitionMoveConformHarness(t)

		h.writeKey(t, ctx, 0, "ep1-before-abort")
		h.startMove(t, ctx, h.g2)

		// Step through SnapInstall, SendFreezeCmd, and ObserveFreeze (stopping before PublishEpoch).
		for range 8 {
			require.False(t, h.stepOnce(t, ctx))
			row, _ := h.tc.coord.Table().Partition(h.partID)
			if row.Migration != nil && row.Migration.FreezeSent {
				p := h.tc.nodes[h.tc.coord.Table().Shards[h.g1].Primary].KVGroup(h.g1).partition(h.partID)
				p.Mu.RLock()
				frozen := p.Frozen
				p.Mu.RUnlock()
				if frozen {
					break
				}
			}
		}

		// Target G2 dies while G1 is durably frozen -> AbortPublishEpoch + DeliverUnfreezeCmd + CompleteAbort.
		h.killTargetG2(t, "frozen")

		for range 8 {
			if h.stepOnce(t, ctx) {
				break
			}
		}
		finalRow, _ := h.tc.coord.Table().Partition(h.partID)
		require.Nil(t, finalRow.Migration)
		require.Equal(t, h.g1, finalRow.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), finalRow.OwnershipEpoch)

		// Write 2 on recovered G1 at Epoch 2.
		h.writeKey(t, ctx, 1, "ep2-after-abort")

		obs := h.rec.export()
		requirePartitionMoveConform(t, everystateBin, "post_freeze_abort_unfreeze", obs)
	})

	// 3. Post-publish dead-dest rollback (RecoverDeadDest + Unfreeze -> G1).
	t.Run("PostPublishDeadDest_RecoverDeadDest_Unfreeze", func(t *testing.T) {
		ctx := context.Background()
		h := setupPartitionMoveConformHarness(t)

		h.writeKey(t, ctx, 0, "ep1-before-recover")
		h.startMove(t, ctx, h.g2)

		// Step until Step 5 PublishEpoch commits (Owner=G2, Epoch=2, OwnerActivated=false).
		for range 10 {
			require.False(t, h.stepOnce(t, ctx))
			row, _ := h.tc.coord.Table().Partition(h.partID)
			if row.OwnerGroupID == h.g2 && !row.OwnerActivated {
				break
			}
		}
		pubRow, _ := h.tc.coord.Table().Partition(h.partID)
		require.Equal(t, h.g2, pubRow.OwnerGroupID)
		require.False(t, pubRow.OwnerActivated)

		// Target G2 dies right after PublishEpoch before Step 6 ActivateDest/AckActivated!
		h.killTargetG2(t, "published")

		// Drive RecoverDeadPublishedDest (Owner=G1, Epoch=3) -> DeliverUnfreezeCmd -> CompleteAbort.
		for range 8 {
			if h.stepOnce(t, ctx) {
				break
			}
		}
		finalRow, _ := h.tc.coord.Table().Partition(h.partID)
		require.Nil(t, finalRow.Migration)
		require.Equal(t, h.g1, finalRow.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), finalRow.OwnershipEpoch)

		// Write 2 on recovered G1 at Epoch 3.
		h.writeKey(t, ctx, 1, "ep3-after-recover")

		obs := h.rec.export()
		requirePartitionMoveConform(t, everystateBin, "post_publish_recover_dead_dest", obs)
	})

	// 3b. Live-target ActivateDest -> RecoverDeadPublishedDest (G2 stays alive!).
	// Proves the un-guarded RecoverDeadPublishedDest transition in ClusterPartitionMove.tla
	// conforms when an alive target already executed Step 6a ActivateDest without
	// Step 6b AckActivated before CP rolled back to the retained frozen source G1.
	t.Run("LiveTargetActivateDest_ThenRecoverDeadPublishedDest", func(t *testing.T) {
		ctx := context.Background()
		h := setupPartitionMoveConformHarness(t)

		h.writeKey(t, ctx, 0, "ep1-before-live-recover")
		h.startMove(t, ctx, h.g2)

		// Step until Step 5 PublishEpoch commits (Owner=G2, Epoch=2, OwnerActivated=false).
		for range 10 {
			require.False(t, h.stepOnce(t, ctx))
			row, _ := h.tc.coord.Table().Partition(h.partID)
			if row.OwnerGroupID == h.g2 && !row.OwnerActivated {
				break
			}
		}
		pubRow, _ := h.tc.coord.Table().Partition(h.partID)
		require.Equal(t, h.g2, pubRow.OwnerGroupID)
		require.False(t, pubRow.OwnerActivated)

		// Execute Step 6a ActivatePartition directly on ALIVE G2 WITHOUT committing
		// Step 6b CmdPartitionAckActivated (simulating target primary timeout right
		// after ActivateDest commits locally).
		g2Primary := h.tc.nodes[h.tc.coord.Table().Shards[h.g2].Primary].KVGroup(h.g2)
		require.NotNil(t, g2Primary)
		actResp, err := g2Primary.ActivatePartition(ctx, PartActivateReq{
			GroupID:     h.g2,
			PartitionID: h.partID,
			Epoch:       pubRow.OwnershipEpoch,
			ExpectedSeq: pubRow.Migration.FrozenAtSeq,
			TargetGen:   pubRow.Migration.TargetGen,
		}, nil)
		require.NoError(t, err)
		require.True(t, actResp.Activated)
		h.rec.record("ActivateDest", []any{"G2", int(pubRow.OwnershipEpoch)}, "published")

		// While G2 remains ALIVE (groupAlive["G2"] == true) and locally active
		// (but cpOwnerActivated == false), CP rolls back via RecoverDeadDest!
		_, err = h.tc.coord.Propose(ctx, Command{
			Type:                   CmdPartitionRecoverDeadDest,
			PartitionID:            h.partID,
			ExpectedOwnershipEpoch: pubRow.OwnershipEpoch,
		})
		require.NoError(t, err)
		h.reconcileLiveNodes(t, ctx, h.tc.coord.Table())
		h.rec.record("RecoverDeadPublishedDest", nil, "aborting")

		// Drive DeliverUnfreezeCmd -> CompleteAbort on G1.
		for range 8 {
			if h.stepOnce(t, ctx) {
				break
			}
		}
		finalRow, _ := h.tc.coord.Table().Partition(h.partID)
		require.Nil(t, finalRow.Migration)
		require.Equal(t, h.g1, finalRow.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), finalRow.OwnershipEpoch)

		// Write 2 on recovered G1 at Epoch 3 while live unacked G2 remains fenced!
		h.writeKey(t, ctx, 1, "ep3-after-live-recover")

		obs := h.rec.export()
		requirePartitionMoveConform(t, everystateBin, "live_target_activate_then_recover_dead_dest", obs)
	})

	// 4. Multi-hop bounce-back (G1 -> G2 -> G1).
	t.Run("MultiHop_BounceBack_G1_G2_G1", func(t *testing.T) {
		ctx := context.Background()
		h := setupPartitionMoveConformHarness(t)

		// Epoch 1 on G1: Write 1 -> move G1 -> G2 (Epoch 1 -> 2).
		h.writeKey(t, ctx, 0, "hop-ep1")
		h.startMove(t, ctx, h.g2)
		for range 12 {
			if h.stepOnce(t, ctx) {
				break
			}
		}
		row2, _ := h.tc.coord.Table().Partition(h.partID)
		require.Nil(t, row2.Migration)
		require.Equal(t, h.g2, row2.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), row2.OwnershipEpoch)

		// Epoch 2 on G2: Write 2 -> bounce back G2 -> G1 (Epoch 2 -> 3).
		h.writeKey(t, ctx, 1, "hop-ep2")
		h.startMove(t, ctx, h.g1)
		for range 12 {
			if h.stepOnce(t, ctx) {
				break
			}
		}
		row3, _ := h.tc.coord.Table().Partition(h.partID)
		require.Nil(t, row3.Migration)
		require.Equal(t, h.g1, row3.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(3), row3.OwnershipEpoch)

		// Epoch 3 on G1: Write 3 (verifying PartitionSeq continues monotonically at 3!).
		h.writeKey(t, ctx, 2, "hop-ep3")

		obs := h.rec.export()
		requirePartitionMoveConform(t, everystateBin, "multihop_bounceback_g1_g2_g1", obs)
	})

	// 5. Negative mutated-trace controls: inject illegal transitions into the real
	// recorded happy-path trace and assert everystate conform REJECTS each one!
	t.Run("NegativeMutatedTraces_Rejected", func(t *testing.T) {
		require.NotEmpty(t, happyTrace, "happy-path trace must have been recorded first")

		// Control A: Reclaim source G1 while cpOwnerActivated == FALSE (violates SafeReclaim!).
		t.Run("EarlyReclaimBeforeAckActivated", func(t *testing.T) {
			mut := clonePartitionMoveObs(happyTrace)
			pubIdx := -1
			for i, o := range mut {
				if o.Action == "PublishEpoch" {
					pubIdx = i
					break
				}
			}
			require.Greater(t, pubIdx, 0, "PublishEpoch observation not found")
			// Inject illegal early ReclaimSource immediately after PublishEpoch while cpOwnerActivated=false!
			badState := clonePartitionMoveObs([]partitionMoveObs{mut[pubIdx]})[0]
			badState.Action = "ReclaimSource"
			badState.Params = nil
			badState.State["groupReclaimed"] = map[string]any{"G1": true, "G2": false, "G3": false}
			badState.State["groupActive"] = map[string]any{"G1": false, "G2": false, "G3": false}
			mut = append(mut[:pubIdx+1], badState)
			requirePartitionMoveRejected(t, everystateBin, "mut_early_reclaim_before_ack", mut)
		})

		// Control B: Target G2 serves/commits a write right after ActivateDest BEFORE AckActivated!
		t.Run("ServeWriteBeforeAckActivated", func(t *testing.T) {
			mut := clonePartitionMoveObs(happyTrace)
			actIdx := -1
			for i, o := range mut {
				if o.Action == "ActivateDest" {
					actIdx = i
					break
				}
			}
			require.Greater(t, actIdx, 0, "ActivateDest observation not found")
			// Inject illegal CommitGroupWrite("G2") right after ActivateDest while cpOwnerActivated=false!
			badWrite := clonePartitionMoveObs([]partitionMoveObs{mut[actIdx]})[0]
			badWrite.Action = "CommitGroupWrite"
			badWrite.Params = []any{"G2"}
			badWrite.State["groupCommittedSeq"] = map[string]any{"G2": 3, "...": 0}
			mut = append(mut[:actIdx+1], badWrite)
			requirePartitionMoveRejected(t, everystateBin, "mut_write_before_ack_activated", mut)
		})

		// Control C: ActivateDest regresses PartitionSeq to 0 (BugSeqResetToGroupLSN).
		t.Run("SeqRegressionOnActivateDest", func(t *testing.T) {
			mut := clonePartitionMoveObs(happyTrace)
			actIdx := -1
			for i, o := range mut {
				if o.Action == "ActivateDest" {
					actIdx = i
					break
				}
			}
			require.Greater(t, actIdx, 0, "ActivateDest observation not found")
			mut[actIdx].State["groupCommittedSeq"] = map[string]any{"G2": 0, "...": 0}
			mut = mut[:actIdx+1]
			requirePartitionMoveRejected(t, everystateBin, "mut_seq_regression_on_activate", mut)
		})
	})
}
