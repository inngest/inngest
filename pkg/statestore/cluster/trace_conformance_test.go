package cluster_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

type conformObservation struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

type conformLogRec struct {
	Term      int  `json:"term"`
	LSN       int  `json:"lsn"`
	IsBarrier bool `json:"isBarrier"`
}

// protocolTraceRecorder observes a real 3-node RF=3 cluster via Replica
// TraceSink callbacks and Coordinator committed-table notifications, and
// emits JSON Lines observations conforming to spec/StateStoreProtocol.tla.
type protocolTraceRecorder struct {
	mu          sync.Mutex
	shardID     uint32
	nodes       []string
	active      bool
	epochOffset uint64
	bootSeq     map[string]int
	bootIDMap   map[string]map[string]int
	localBoot   map[string]int
	partitioned map[string]bool
	lastTable   *cluster.Table
	serving     map[string]bool
	promoting   map[string]bool
	recovering  map[string]bool
	plannedXfer map[string]bool
	nodeTerm    map[string]int
	nodePrimary map[string]string
	appliedISR  map[string][]string
	appliedExp  map[string][]string
	nowTick     int
	constrainNow bool
	durableLogs map[string][]conformLogRec

	observations  []conformObservation
	replicaEvents []cluster.TraceEvent
	tableCmds     []cluster.CommandType
}

func newProtocolTraceRecorder(shardID uint32, nodes []string) *protocolTraceRecorder {
	r := &protocolTraceRecorder{
		shardID:     shardID,
		nodes:       slices.Clone(nodes),
		bootSeq:     make(map[string]int, len(nodes)),
		bootIDMap:   make(map[string]map[string]int, len(nodes)),
		localBoot:   make(map[string]int, len(nodes)),
		partitioned: make(map[string]bool, len(nodes)),
		serving:     make(map[string]bool, len(nodes)),
		promoting:   make(map[string]bool, len(nodes)),
		recovering:  make(map[string]bool, len(nodes)),
		plannedXfer: make(map[string]bool, len(nodes)),
		nodeTerm:    make(map[string]int, len(nodes)),
		nodePrimary: make(map[string]string, len(nodes)),
		appliedISR:  make(map[string][]string, len(nodes)),
		appliedExp:  make(map[string][]string, len(nodes)),
		durableLogs: make(map[string][]conformLogRec, len(nodes)),
	}
	for _, n := range nodes {
		r.bootIDMap[n] = make(map[string]int)
		r.localBoot[n] = 1
	}
	return r
}

func (r *protocolTraceRecorder) bootGenLocked(nodeID, bootID string) int {
	if bootID == "" {
		return 1
	}
	m, ok := r.bootIDMap[nodeID]
	if !ok {
		m = make(map[string]int)
		r.bootIDMap[nodeID] = m
	}
	if gen, exists := m[bootID]; exists {
		return gen
	}
	r.bootSeq[nodeID]++
	m[bootID] = r.bootSeq[nodeID]
	return m[bootID]
}

func readNodeWALLog(gc *gateCluster, nodeID string, shardID uint32) ([]conformLogRec, bool) {
	n := gc.nodes[nodeID]
	if n == nil {
		return nil, false
	}
	eng := n.Engine(shardID)
	wc := n.WALCoordinator()
	if eng == nil || wc == nil || wc.WAL() == nil {
		return nil, false
	}
	_, durLSN, _, _ := eng.WALState()
	if durLSN == 0 {
		return []conformLogRec{}, true
	}
	var recs []conformLogRec
	sawReset := false
	err := wc.WAL().ReplayShardRange(shardID, 1, durLSN, func(rec wal.Record) error {
		if rec.Type == wal.RecShardReset {
			sawReset = true
			return nil
		}
		if rec.Type == wal.RecShardTruncate {
			return nil
		}
		recs = append(recs, conformLogRec{
			Term:      int(rec.Term),
			LSN:       int(rec.LSN),
			IsBarrier: rec.Type == wal.RecTermBarrier,
		})
		return nil
	})
	if err != nil || sawReset {
		return nil, false
	}
	if uint64(len(recs)) != durLSN {
		return nil, false
	}
	for i, rec := range recs {
		if rec.LSN != i+1 {
			return nil, false
		}
	}
	return recs, true
}

func copyBoolMap(in map[string]bool, nodes []string) map[string]bool {
	out := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		out[n] = in[n]
	}
	return out
}

func copyIntMap(in map[string]int, nodes []string) map[string]int {
	out := make(map[string]int, len(nodes))
	for _, n := range nodes {
		out[n] = in[n]
	}
	return out
}

func copyLogsMap(in map[string][]conformLogRec, nodes []string) map[string][]conformLogRec {
	out := make(map[string][]conformLogRec, len(nodes))
	for _, n := range nodes {
		out[n] = slices.Clone(in[n])
	}
	return out
}

func copyStringMap(in map[string]string, nodes []string) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, n := range nodes {
		out[n] = in[n]
	}
	return out
}

func copySliceMap(in map[string][]string, nodes []string) map[string][]string {
	out := make(map[string][]string, len(nodes))
	for _, n := range nodes {
		s := slices.Clone(in[n])
		if s == nil {
			s = []string{}
		}
		out[n] = s
	}
	return out
}

func (r *protocolTraceRecorder) baseStateLocked(tbl *cluster.Table, includeLogs bool) map[string]any {
	sr, ok := tbl.Shard(r.shardID)
	if !ok {
		return nil
	}
	specEpoch := 1
	if sr.Epoch > r.epochOffset {
		specEpoch = int(sr.Epoch - r.epochOffset)
	}
	inSync := slices.Clone(sr.InSync)
	if inSync == nil {
		inSync = []string{}
	}
	expanding := slices.Clone(sr.Expanding)
	if expanding == nil {
		expanding = []string{}
	}
	preBarrier := slices.Clone(sr.PreBarrierInSync)
	if preBarrier == nil {
		preBarrier = []string{}
	}
	nodeBoot := make(map[string]int, len(r.nodes))
	for _, nid := range r.nodes {
		nodeBoot[nid] = r.bootGenLocked(nid, tbl.Nodes[nid].BootID)
	}
	st := map[string]any{
		"epoch":               specEpoch,
		"term":                int(sr.Term),
		"minCommittedTerm":    int(sr.MinCommittedTerm),
		"primary":             sr.Primary,
		"primaryBoot":         r.bootGenLocked(sr.Primary, sr.PrimaryBootID),
		"inSync":              inSync,
		"expanding":           expanding,
		"preBarrierInSync":    preBarrier,
		"waitLeaseBeforeOpen": sr.WaitLeaseBeforeOpen,
		"nodeBoot":            nodeBoot,
		"localBoot":           copyIntMap(r.localBoot, r.nodes),
		"partitioned":         copyBoolMap(r.partitioned, r.nodes),
		"recovering":          copyBoolMap(r.recovering, r.nodes),
		"plannedTransfer":     copyBoolMap(r.plannedXfer, r.nodes),
	}
	if r.constrainNow {
		st["now"] = r.nowTick
	}
	if includeLogs && len(r.durableLogs) == len(r.nodes) {
		st["durableLog"] = copyLogsMap(r.durableLogs, r.nodes)
	}
	return st
}

func (r *protocolTraceRecorder) recordInit(gc *gateCluster, tbl *cluster.Table, constrainNow bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastTable = tbl
	r.constrainNow = constrainNow
	r.nowTick = 0
	sr, _ := tbl.Shard(r.shardID)
	if sr.Epoch >= 1 {
		r.epochOffset = sr.Epoch - 1
	}
	for _, nid := range r.nodes {
		r.bootGenLocked(nid, tbl.Nodes[nid].BootID)
		r.localBoot[nid] = 1
		r.serving[nid] = nid == sr.Primary
		r.promoting[nid] = false
		r.recovering[nid] = false
		r.plannedXfer[nid] = false
		r.partitioned[nid] = false
		r.nodeTerm[nid] = int(sr.Term)
		if nid == sr.Primary {
			r.nodePrimary[nid] = sr.Primary
			r.appliedISR[nid] = slices.Clone(sr.InSync)
			r.appliedExp[nid] = slices.Clone(sr.Expanding)
		} else {
			r.nodePrimary[nid] = "none"
			r.appliedISR[nid] = []string{}
			r.appliedExp[nid] = []string{}
		}
		if logRecs, ok := readNodeWALLog(gc, nid, r.shardID); ok {
			r.durableLogs[nid] = logRecs
		}
	}
	st := r.baseStateLocked(tbl, true)
	st["serving"] = copyBoolMap(r.serving, r.nodes)
	st["promoting"] = copyBoolMap(r.promoting, r.nodes)
	st["nodeTerm"] = copyIntMap(r.nodeTerm, r.nodes)
	st["nodePrimary"] = copyStringMap(r.nodePrimary, r.nodes)
	st["appliedInSync"] = copySliceMap(r.appliedISR, r.nodes)
	st["appliedExpanding"] = copySliceMap(r.appliedExp, r.nodes)
	st["now"] = 0
	r.active = true
	r.observations = append(r.observations, conformObservation{State: st})
}

func (r *protocolTraceRecorder) onReplicaTrace(ev cluster.TraceEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return
	}
	if sid, ok := ev.State["shard_id"].(uint32); ok && sid != r.shardID {
		return
	}
	r.replicaEvents = append(r.replicaEvents, ev)
	nodeID, _ := ev.State["node_id"].(string)
	if nodeID == "" || r.lastTable == nil {
		return
	}
	switch ev.Action {
	case "PromoteAppendBarrier":
		r.promoting[nodeID] = true
		r.serving[nodeID] = false
		sr, _ := r.lastTable.Shard(r.shardID)
		curLog := slices.Clone(r.durableLogs[nodeID])
		nextLSN := len(curLog) + 1
		if len(curLog) == 0 || curLog[len(curLog)-1].Term < int(sr.Term) {
			curLog = append(curLog, conformLogRec{Term: int(sr.Term), LSN: nextLSN, IsBarrier: true})
			r.durableLogs[nodeID] = curLog
		}
		st := r.baseStateLocked(r.lastTable, true)
		st["promoting"] = map[string]any{nodeID: true, "...": 0}
		st["serving"] = map[string]any{nodeID: false, "...": 0}
		r.observations = append(r.observations, conformObservation{
			Action: "PromoteAppendBarrier",
			Params: []any{nodeID},
			State:  st,
		})
	case "PrepareTransfer":
		if len(ev.Params) >= 1 {
			if toNode, ok := ev.Params[0].(string); ok && toNode != "" {
				r.plannedXfer[nodeID] = true
				r.serving[nodeID] = false
				r.promoting[nodeID] = false
				st := r.baseStateLocked(r.lastTable, true)
				st["serving"] = copyBoolMap(r.serving, r.nodes)
				st["promoting"] = copyBoolMap(r.promoting, r.nodes)
				r.observations = append(r.observations, conformObservation{
					Action: "PrepareTransfer",
					Params: []any{nodeID, toNode},
					State:  st,
				})
			}
		}
	case "AbortTransfer":
		r.plannedXfer[nodeID] = false
		r.serving[nodeID] = false
		st := r.baseStateLocked(r.lastTable, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "AbortTransfer",
			Params: []any{nodeID},
			State:  st,
		})
	case "EnterRecovering":
		r.recovering[nodeID] = true
		r.serving[nodeID] = false
		r.promoting[nodeID] = false
		r.plannedXfer[nodeID] = false
		if len(ev.Params) >= 1 {
			if anchorLSN, ok := ev.Params[0].(uint64); ok && int(anchorLSN) <= len(r.durableLogs[nodeID]) {
				r.durableLogs[nodeID] = slices.Clone(r.durableLogs[nodeID][:anchorLSN])
			}
		}
		st := r.baseStateLocked(r.lastTable, true)
		st["serving"] = map[string]any{nodeID: false, "...": 0}
		st["promoting"] = map[string]any{nodeID: false, "...": 0}
		r.observations = append(r.observations, conformObservation{
			Action: "StartRecoverTruncate",
			State:  st,
		})
	case "FinishRecovering":
		r.recovering[nodeID] = false
		st := r.baseStateLocked(r.lastTable, true)
		r.observations = append(r.observations, conformObservation{
			Action: "FinishRecover",
			Params: []any{nodeID},
			State:  st,
		})
	}
}

func (r *protocolTraceRecorder) onTableApply(cmd cluster.Command, _, next *cluster.Table) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return
	}
	if cmd.ShardID != 0 && cmd.ShardID != r.shardID {
		return
	}
	prevTbl := r.lastTable
	r.lastTable = next
	r.tableCmds = append(r.tableCmds, cmd.Type)
	sr, _ := next.Shard(r.shardID)

	switch cmd.Type {
	case cluster.CmdElectPrimary:
		st := r.baseStateLocked(next, true)
		r.observations = append(r.observations, conformObservation{
			Action: "ElectPrimary",
			Params: []any{sr.Primary, slices.Clone(sr.InSync)},
			State:  st,
		})
	case cluster.CmdConfirmTermBarrier:
		if r.constrainNow && prevTbl != nil {
			if prevSR, ok := prevTbl.Shard(r.shardID); ok && prevSR.WaitLeaseBeforeOpen {
				r.nowTick++
			}
		}
		pLog := slices.Clone(r.durableLogs[sr.Primary])
		for _, mid := range sr.InSync {
			r.durableLogs[mid] = slices.Clone(pLog)
		}
		for _, nid := range r.nodes {
			r.serving[nid] = nid == sr.Primary
			r.promoting[nid] = false
			r.plannedXfer[nid] = false
		}
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "ConfirmTermBarrier",
			Params: []any{sr.Primary},
			State:  st,
		})
	case cluster.CmdTransferPrimary:
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "CommitTransferPrimary",
			Params: []any{cmd.FromNode, cmd.ToNode},
			State:  st,
		})
	case cluster.CmdShrinkInSync:
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "ShrinkInSync",
			Params: []any{sr.Primary, cmd.NodeID},
			State:  st,
		})
	case cluster.CmdBeginExpand:
		r.durableLogs[cmd.NodeID] = slices.Clone(r.durableLogs[sr.Primary])
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "BeginExpand",
			Params: []any{sr.Primary, cmd.NodeID},
			State:  st,
		})
	case cluster.CmdExpandInSync:
		r.durableLogs[cmd.NodeID] = slices.Clone(r.durableLogs[sr.Primary])
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "CommitExpandInSync",
			Params: []any{sr.Primary, cmd.NodeID},
			State:  st,
		})
	case cluster.CmdAbortExpand:
		st := r.baseStateLocked(next, true)
		st["serving"] = copyBoolMap(r.serving, r.nodes)
		st["promoting"] = copyBoolMap(r.promoting, r.nodes)
		r.observations = append(r.observations, conformObservation{
			Action: "AbortExpand",
			Params: []any{sr.Primary, cmd.NodeID},
			State:  st,
		})
	case cluster.CmdRegisterNode:
		st := r.baseStateLocked(next, true)
		r.observations = append(r.observations, conformObservation{
			Action: "RegisterNode",
			Params: []any{cmd.Node.ID},
			State:  st,
		})
	}
}

func (r *protocolTraceRecorder) refreshAllLogsLocked(gc *gateCluster) {
	for _, nid := range r.nodes {
		if recs, ok := readNodeWALLog(gc, nid, r.shardID); ok {
			r.durableLogs[nid] = recs
		}
	}
}

func (r *protocolTraceRecorder) recordClientWrite(gc *gateCluster, primary string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if pLog, ok := readNodeWALLog(gc, primary, r.shardID); ok {
		r.durableLogs[primary] = pLog
	}
	st := r.baseStateLocked(gc.coord.Table(), true)
	st["serving"] = copyBoolMap(r.serving, r.nodes)
	st["promoting"] = copyBoolMap(r.promoting, r.nodes)
	r.observations = append(r.observations, conformObservation{
		Action: "ClientWrite",
		Params: []any{primary},
		State:  st,
	})
}

func (r *protocolTraceRecorder) recordReplicate(gc *gateCluster, primary, follower string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if fLog, ok := readNodeWALLog(gc, follower, r.shardID); ok {
		r.durableLogs[follower] = fLog
	}
	st := r.baseStateLocked(gc.coord.Table(), true)
	st["serving"] = copyBoolMap(r.serving, r.nodes)
	st["promoting"] = copyBoolMap(r.promoting, r.nodes)
	r.observations = append(r.observations, conformObservation{
		Action: "ReplicateRecord",
		Params: []any{primary, follower},
		State:  st,
	})
}

func (r *protocolTraceRecorder) recordTogglePartition(gc *gateCluster, nodeID string, nowPartitioned bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.partitioned[nodeID] = nowPartitioned
	st := r.baseStateLocked(gc.coord.Table(), true)
	st["serving"] = copyBoolMap(r.serving, r.nodes)
	st["promoting"] = copyBoolMap(r.promoting, r.nodes)
	r.observations = append(r.observations, conformObservation{
		Action: "TogglePartition",
		Params: []any{nodeID},
		State:  st,
	})
}

func (r *protocolTraceRecorder) recordCrash(gc *gateCluster, nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.localBoot[nodeID]++
	r.serving[nodeID] = false
	r.promoting[nodeID] = false
	r.recovering[nodeID] = false
	r.plannedXfer[nodeID] = false
	st := r.baseStateLocked(gc.coord.Table(), true)
	st["serving"] = copyBoolMap(r.serving, r.nodes)
	st["promoting"] = copyBoolMap(r.promoting, r.nodes)
	r.observations = append(r.observations, conformObservation{
		Action: "Crash",
		Params: []any{nodeID},
		State:  st,
	})
}

func (r *protocolTraceRecorder) hasReplicaAction(action string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ev := range r.replicaEvents {
		if ev.Action == action {
			return true
		}
	}
	return false
}

func (r *protocolTraceRecorder) hasTableCmd(ct cluster.CommandType) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.tableCmds, ct)
}

func (r *protocolTraceRecorder) writeJSONL(t *testing.T, path string) int {
	t.Helper()
	r.mu.Lock()
	obs := slices.Clone(r.observations)
	r.mu.Unlock()

	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(sb.String()), 0o600))
	return len(obs)
}

func findEverystateBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("everystate"); err == nil {
		return p
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if _, err := os.Stat(brewPath); err == nil {
		return brewPath
	}
	t.Skip("everystate not installed")
	return ""
}

func runEverystateConform(t *testing.T, everystateBin, tracePath string) {
	t.Helper()
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-noconstraints",
		"-hidden", "4",
		"-stutter",
		"-trace", tracePath,
		"-config", "spec/StateStoreProtocol_DurableAcks.cfg",
		"spec/StateStoreProtocol.tla",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed (%v):\n%s\ntrace (%s):\n%s",
			err, string(out), tracePath, string(traceBytes))
	}
	t.Logf("everystate conform PASS:\n%s", strings.TrimSpace(string(out)))
}

// TestEverystateTraceConformance runs a real 3-node RF=3 cluster with
// Replica.TraceSink and a coordinator table observer across the full PacificA
// protocol lifecycle (init -> writes -> primary crash & unplanned failover
// with WaitLeaseBeforeOpen + ConfirmTermBarrier -> uncommitted suffix
// divergence & in-band ModeRecovering truncation -> planned TransferPrimary
// -> follower shrink + catchup + CmdBeginExpand + CmdExpandInSync), writes
// JSON Lines observations, and verifies zero drift and zero invariant
// violations using `everystate conform` against spec/StateStoreProtocol.tla.
func TestEverystateTraceConformance(t *testing.T) {
	everystateBin := findEverystateBinary(t)
	ctx := context.Background()
	nodeNames := []string{"n1", "n2", "n3"}

	bootRF3 := func(t *testing.T, baseMS int64, constrainNow bool) (*gateCluster, *protocolTraceRecorder, uint32, string, []string) {
		t.Helper()
		var recMu sync.Mutex
		var rec *protocolTraceRecorder

		gc := newGateCluster(t, gateClusterOpts{
			baseMS: baseMS,
			nodes: []gateNodeSpec{
				{ID: "n1", AZ: "az-a"},
				{ID: "n2", AZ: "az-b"},
				{ID: "n3", AZ: "az-c"},
			},
			rf:            3,
			numRunShards:  1,
			numIdemShards: 0,
			commitLevel:   cluster.CommitLevelAll,
			partitionable: true,
			traceSink: func(ev cluster.TraceEvent) {
				recMu.Lock()
				r := rec
				recMu.Unlock()
				if r != nil {
					r.onReplicaTrace(ev)
				}
			},
		})

		sid := gc.coord.Table().RunShardIDs[0]
		waitUntil(t, 5*time.Second, "RF=3 initial term-1 barrier confirmed across all 3 nodes", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, ok := gc.coord.Table().Shard(sid)
			if !ok || sr.MinCommittedTerm != sr.Term || len(sr.InSync) != 3 {
				return false
			}
			pRep := gc.nodes[sr.Primary].Replica(sid)
			if pRep == nil || !pRep.IsOpen() {
				return false
			}
			for _, nid := range nodeNames {
				if gc.nodes[nid].Engine(sid).DurableLSN() < 1 {
					return false
				}
			}
			return true
		})

		sr0, _ := gc.coord.Table().Shard(sid)
		if rep := gc.nodes[sr0.Primary].Replica(sid).Replicator(); rep != nil {
			fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, err := rep.FlushPeers(fCtx)
			cancel()
			require.NoError(t, err)
		}
		gc.sendAllReports(ctx)

		r := newProtocolTraceRecorder(sid, nodeNames)
		r.recordInit(gc, gc.coord.Table(), constrainNow)
		recMu.Lock()
		rec = r
		recMu.Unlock()
		gc.coord.SetOnApply(r.onTableApply)

		var followers []string
		for _, nid := range nodeNames {
			if nid != sr0.Primary {
				followers = append(followers, nid)
			}
		}
		return gc, r, sid, sr0.Primary, followers
	}

	runClientOp := func(t *testing.T, gc *gateCluster, fn func() error) {
		t.Helper()
		errCh := make(chan error, 1)
		go func() {
			errCh <- fn()
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			select {
			case err := <-errCh:
				require.NoError(t, err)
				return
			default:
				if time.Now().After(deadline) {
					t.Fatalf("client op timed out")
				}
				gc.advanceClock(2 * time.Millisecond)
				time.Sleep(100 * time.Microsecond)
			}
		}
	}

	isolateNode := func(gc *gateCluster, nodeID string) {
		gc.nodePart[nodeID].Store(true)
		for _, other := range nodeNames {
			if other != nodeID {
				gc.mt.Partition(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
			}
		}
	}
	reconnectNode := func(gc *gateCluster, nodeID string) {
		gc.nodePart[nodeID].Store(false)
		for _, other := range nodeNames {
			if other != nodeID {
				gc.mt.Heal(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
			}
		}
	}

	var runSeq atomic.Uint64

	t.Run("UnplannedFailover_UncommittedSuffixTruncation_And_CrashRegister", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_000_000_000, true)

		// 1. Committed write on p0 across all 3 replicas.
		id1 := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := gc.client.Create(opCtx, gateCreateState(id1, "conf-w1", 64))
			return err
		})
		if rep := gc.nodes[p0].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		gc.sendAllReports(ctx)
		require.Equal(t, uint64(2), gc.nodes[p0].Engine(sid).DurableLSN())
		rec.recordClientWrite(gc, p0)
		for _, f := range followers {
			rec.recordReplicate(gc, p0, f)
		}

		// 2. Partition p0 and issue an uncommitted write directly on partitioned p0
		// while p0 still holds a locally unexpired lease, creating a divergent
		// uncommitted Term-1 suffix on p0 (LSN 3).
		isolateNode(gc, p0)
		rec.recordTogglePartition(gc, p0, true)

		idUncommitted := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		uncommittedDone := make(chan error, 1)
		go func() {
			wCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
			defer cancel()
			_, err := gc.nodes[p0].Engine(sid).Create(wCtx, gateCreateState(idUncommitted, "conf-uncommitted", 64))
			uncommittedDone <- err
		}()
		waitUntil(t, 3*time.Second, "partitioned p0 durably appends uncommitted LSN 3", func() bool {
			return gc.nodes[p0].Engine(sid).DurableLSN() >= 3 && gc.nodes[p0].Engine(sid).AppliedLSN() >= 3
		})
		rec.recordClientWrite(gc, p0)
		require.Error(t, <-uncommittedDone, "write on partitioned p0 must not commit")

		// Briefly partition the peer-to-peer link between the two surviving
		// followers (while both remain reachable by the coordinator) so the
		// newly elected primary stays at CommittedLSN == 2 while promoting its
		// Term-2 barrier (LSN 3), allowing healed p0 to reconcile its
		// uncommitted Term-1 LSN 3 suffix in-band via ModeRecovering!
		fA, fB := followers[0], followers[1]
		gc.mt.Partition(gc.nodeSpecs[fA].Addr, gc.nodeSpecs[fB].Addr)

		// 3. Drive unplanned failover: ElectPrimary (WaitLeaseBeforeOpen=true)
		// -> PromoteAppendBarrier.
		waitUntil(t, 8*time.Second, "unplanned ElectPrimary elects new primary and appends Term-2 barrier", func() bool {
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary != p0 && sr.Term == 2 && rec.hasReplicaAction("PromoteAppendBarrier")
		})
		sr2, _ := gc.coord.Table().Shard(sid)
		p1 := sr2.Primary
		require.True(t, rec.hasTableCmd(cluster.CmdElectPrimary))
		require.True(t, rec.hasReplicaAction("PromoteAppendBarrier"))
		require.Equal(t, uint64(1), sr2.MinCommittedTerm, "p1 must still be waiting on WaitLeaseBeforeOpen")
		require.Equal(t, uint64(2), gc.nodes[p1].Replica(sid).Replicator().CommittedLSN(), "p1 Replicator CommittedLSN must still be 2 while Term-2 barrier is unacked")

		// 4. Heal peer network link to p0 while p1 is still promoting
		// (CommittedLSN == 2 <= TruncateToLSN == 2) so p1's higher-term
		// MsgReplBatch triggers real in-band ModeRecovering applied-suffix
		// truncation (EnterRecovering -> TruncateFollowerSuffix -> FinishRecovering)!
		for _, other := range nodeNames {
			if other != p0 {
				gc.mt.Heal(gc.nodeSpecs[p0].Addr, gc.nodeSpecs[other].Addr)
			}
		}
		rec.recordTogglePartition(gc, p0, false)
		require.NoError(t, gc.nodes[p0].Replica(sid).ApplyTable(ctx, gc.coord.Table()))
		require.True(t, gc.nodes[p1].Replica(sid).Replicator().RegisterExpanding(p0, "", gc.nodes[p1].Engine(sid).CommittedLSN()+1))

		waitUntil(t, 5*time.Second, "healed p0 finishes ModeRecovering suffix truncation", func() bool {
			gc.advanceClock(20 * time.Millisecond)
			return rec.hasReplicaAction("EnterRecovering") && rec.hasReplicaAction("FinishRecovering")
		})
		require.True(t, rec.hasReplicaAction("TruncateFollowerSuffix"))
		gc.mt.Heal(gc.nodeSpecs[fA].Addr, gc.nodeSpecs[fB].Addr)
		gc.nodePart[p0].Store(false)

		// 5. Advance clock past WaitLeaseBeforeOpen so p1 commits ConfirmTermBarrier
		// and opens for Term 2!
		waitUntil(t, 8*time.Second, "new primary drains WaitLeaseBeforeOpen, confirms barrier, and opens", func() bool {
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == p1 && sr.Term == 2 && sr.MinCommittedTerm == 2 && gc.nodes[p1].Replica(sid).IsOpen()
		})
		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier))
		require.True(t, rec.hasReplicaAction("ConfirmTermBarrier"))

		// 6. Crash and restart a surviving follower to exercise Crash + RegisterNode.
		crashTarget := followers[0]
		if crashTarget == p1 {
			crashTarget = followers[1]
		}
		gc.crashNode(crashTarget, sim.PowerLossDropAll)
		rec.recordCrash(gc, crashTarget)
		gc.clk.Advance(10 * time.Millisecond)
		gc.restartNode(crashTarget, crashTarget+"-boot-2")
		waitUntil(t, 5*time.Second, "restarted follower commits CmdRegisterNode", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			return rec.hasTableCmd(cluster.CmdRegisterNode)
		})

		tracePath := filepath.Join(t.TempDir(), "unplanned_failover_trace.jsonl")
		nObs := rec.writeJSONL(t, tracePath)
		require.GreaterOrEqual(t, nObs, 10)
		runEverystateConform(t, everystateBin, tracePath)
	})

	t.Run("PlannedTransferPrimary", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_100_000_000, true)
		target := followers[0]

		// 1. Committed write before planned transfer.
		id1 := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := gc.client.Create(opCtx, gateCreateState(id1, "conf-xfer-w1", 64))
			return err
		})
		if rep := gc.nodes[p0].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		gc.sendAllReports(ctx)
		rec.recordClientWrite(gc, p0)
		for _, f := range followers {
			rec.recordReplicate(gc, p0, f)
		}

		// 2. Real planned TransferPrimary: PrepareTransfer -> CommitTransferPrimary
		// -> PromoteAppendBarrier -> ConfirmTermBarrier (WaitLeaseBeforeOpen=false).
		runClientOp(t, gc, func() error {
			return gc.client.TransferPrimary(ctx, sid, target)
		})
		waitUntil(t, 8*time.Second, "planned transfer target confirms term barrier and opens", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == target && sr.Term == 2 && sr.MinCommittedTerm == 2 && gc.nodes[target].Replica(sid).IsOpen()
		})
		require.True(t, rec.hasReplicaAction("PrepareTransfer"))
		require.True(t, rec.hasTableCmd(cluster.CmdTransferPrimary))
		require.True(t, rec.hasReplicaAction("PromoteAppendBarrier"))
		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier))

		// Refresh all 3 logs after Term-2 barrier confirmed before recording post-transfer write.
		if rep := gc.nodes[target].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		rec.mu.Lock()
		rec.refreshAllLogsLocked(gc)
		rec.mu.Unlock()

		// 3. Post-transfer committed write on new primary.
		id2 := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := gc.client.Create(opCtx, gateCreateState(id2, "conf-xfer-w2", 64))
			return err
		})
		if rep := gc.nodes[target].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		rec.recordClientWrite(gc, target)
		for _, nid := range nodeNames {
			if nid != target {
				rec.recordReplicate(gc, target, nid)
			}
		}

		tracePath := filepath.Join(t.TempDir(), "planned_transfer_trace.jsonl")
		nObs := rec.writeJSONL(t, tracePath)
		require.GreaterOrEqual(t, nObs, 8)
		runEverystateConform(t, everystateBin, tracePath)
	})

	t.Run("Shrink_Catchup_BeginExpand_CommitExpandInSync", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_200_000_000, true)
		fTarget := followers[0]

		// 1. Committed write across all 3 replicas.
		id1 := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := gc.client.Create(opCtx, gateCreateState(id1, "conf-exp-w1", 64))
			return err
		})
		if rep := gc.nodes[p0].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		gc.sendAllReports(ctx)
		rec.recordClientWrite(gc, p0)
		for _, f := range followers {
			rec.recordReplicate(gc, p0, f)
		}

		// 2. Partition follower fTarget and perform primary-owned ShrinkInSync.
		isolateNode(gc, fTarget)
		rec.recordTogglePartition(gc, fTarget, true)

		srBefore, _ := gc.coord.Table().Shard(sid)
		require.NoError(t, gc.nodes[p0].Replica(sid).ProposeShrinkMember(ctx, fTarget, srBefore.Term, srBefore.Epoch))
		require.NoError(t, gc.nodes[p0].ReconcileTable(ctx, gc.coord.Table()))
		require.True(t, rec.hasTableCmd(cluster.CmdShrinkInSync))

		// 3. Commit a write on the 2-node ISR while fTarget is partitioned out.
		id2 := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := gc.client.Create(opCtx, gateCreateState(id2, "conf-exp-w2", 64))
			return err
		})
		if rep := gc.nodes[p0].Replica(sid).Replicator(); rep != nil {
			runClientOp(t, gc, func() error {
				fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := rep.FlushPeers(fCtx)
				return err
			})
		}
		rec.recordClientWrite(gc, p0)
		rec.recordReplicate(gc, p0, followers[1])

		// 4. Heal fTarget so real catchup + RegisterExpanding drives the 2-step
		// Raft Table expansion: CmdBeginExpand -> DeliverTable -> CmdExpandInSync!
		reconnectNode(gc, fTarget)
		rec.recordTogglePartition(gc, fTarget, false)

		waitUntil(t, 15*time.Second, "healed follower completes CmdBeginExpand and CmdExpandInSync", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return slices.Contains(sr.InSync, fTarget) && len(sr.Expanding) == 0
		})
		require.True(t, rec.hasTableCmd(cluster.CmdBeginExpand))
		require.True(t, rec.hasTableCmd(cluster.CmdExpandInSync))

		tracePath := filepath.Join(t.TempDir(), "shrink_begin_expand_trace.jsonl")
		nObs := rec.writeJSONL(t, tracePath)
		require.GreaterOrEqual(t, nObs, 8)
		runEverystateConform(t, everystateBin, tracePath)
	})
}
