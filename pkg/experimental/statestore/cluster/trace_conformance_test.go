package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// flagChaosConform records a protocol trace of the run shard in each seed of
// TestGateAcknowledgedWriteDurabilityChaos and checks it with everystate
// conform.  it is off by default because each check runs the spec.
var flagChaosConform = flag.Bool("statestore.chaos.conform", false, "check each chaos seed's run-shard trace against spec/StateStoreProtocol.tla with everystate conform")

// conformHiddenSteps is the number of spec steps that everystate may insert
// before each observation.  the real system takes steps that no trace event
// reports, such as report acks, lease expiry, replication and commits.  the
// transport observer records intermediate WAL and commit milestones so each
// hop stays within 3 unlogged steps.
const conformHiddenSteps = 3

// conformStateLimit stops everystate when more spec states than this match a
// prefix of the trace.  the unlogged steps and the unobserved variables
// (clock, leases, reports, acks) make many states match.
const conformStateLimit = 2_000_000

type conformObservation struct {
	Action string         `json:"action,omitempty"`
	Params any            `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

type conformLogRec struct {
	Term      int    `json:"term"`
	LSN       int    `json:"lsn"`
	IsBarrier bool   `json:"isBarrier"`
	Hash      uint64 `json:"-"`
}

// conformLogRead is the durable WAL of one node.  after a RecShardReset the
// WAL replays only the records above resetLSN, so recs starts at resetLSN+1.
type conformLogRead struct {
	recs      []conformLogRec
	resetLSN  int
	resetTerm int
	resetHash uint64
}

// conformNodeStore is the engine and the WAL of one running node.  the
// recorder reads the real WAL records and the real engine commit point
// through it.
type conformNodeStore struct {
	eng *engine.Engine
	wal *wal.WAL
}

// protocolTraceRecorder writes one JSON Lines observation for each replica
// trace event, each committed table command and each fault that the test
// injects.  every observation has the committed table and the WAL contents
// and engine commit points that it reads from the nodes at that moment.  a
// replica event also carries the local state that the replica emitted.
//
// lock order is coordinator, then recorder, then WAL.  the recorder never
// calls the coordinator, because MemCoordinator calls onTableApply with its
// own lock held.
type protocolTraceRecorder struct {
	mu          sync.Mutex
	shardID     uint32
	nodes       []string
	active      bool
	epochOffset uint64
	bootSeq     map[string]int
	bootGen     map[string]map[string]int
	runningBoot map[string]string
	partitioned map[string]bool
	stores      map[string]conformNodeStore
	lastTable   *cluster.Table
	// lastLog and lastCommit are the last reads of each node.  the durable
	// WAL of a crashed node does not change across power loss, whereas its
	// post-crash persisted commit point is unknown until it restarts and
	// attachStores reads the new engine.
	lastLog    map[string][]conformLogRec
	lastCommit map[string]int
	crashed    map[string]bool
	// lastObsLog and lastObsCommit track the store state of the most recent
	// recorded observation so transport-hook milestones skip duplicates.
	lastObsLog    map[string][]conformLogRec
	lastObsCommit map[string]int
	hasObsCommit  map[string]bool
	// unattached marks a restarted node that emits events before the test
	// attaches its new engine and WAL.  its last reads are stale.
	unattached map[string]bool

	observations  []conformObservation
	schedule      []string
	replicaEvents []cluster.TraceEvent
	tableCmds     []cluster.CommandType
	logGaps       int
	pendingBoots  int
}

func newProtocolTraceRecorder(shardID uint32, nodes []string) *protocolTraceRecorder {
	r := &protocolTraceRecorder{
		shardID:       shardID,
		nodes:         slices.Clone(nodes),
		bootSeq:       make(map[string]int, len(nodes)),
		bootGen:       make(map[string]map[string]int, len(nodes)),
		runningBoot:   make(map[string]string, len(nodes)),
		partitioned:   make(map[string]bool, len(nodes)),
		stores:        make(map[string]conformNodeStore, len(nodes)),
		lastLog:       make(map[string][]conformLogRec, len(nodes)),
		lastCommit:    make(map[string]int, len(nodes)),
		crashed:       make(map[string]bool, len(nodes)),
		lastObsLog:    make(map[string][]conformLogRec, len(nodes)),
		lastObsCommit: make(map[string]int, len(nodes)),
		hasObsCommit:  make(map[string]bool, len(nodes)),
		unattached:    make(map[string]bool, len(nodes)),
	}
	for _, n := range nodes {
		r.bootGen[n] = make(map[string]int)
	}
	return r
}

// bootGenLocked maps a BootID to its boot generation in the spec, in the order
// in which the recorder first sees the BootIDs of a node.  a new BootID of a
// node that crashed and whose restart the recorder has not seen yet gets the
// boot that recordCrash gave the next process.
func (r *protocolTraceRecorder) bootGenLocked(nodeID, bootID string) int {
	m := r.bootGen[nodeID]
	if gen, ok := m[bootID]; ok {
		return gen
	}
	if pending := r.runningBoot[nodeID]; strings.HasPrefix(pending, nodeID+"-crash-") {
		if gen, ok := m[pending]; ok {
			m[bootID] = gen
			r.runningBoot[nodeID] = bootID
			return gen
		}
	}
	r.bootSeq[nodeID]++
	m[bootID] = r.bootSeq[nodeID]
	return m[bootID]
}

// attachStores records the engine and the WAL of every running node.  only
// the test goroutine reads gc.nodes, so the test calls this after it starts
// or stops a node.
func (r *protocolTraceRecorder) attachStores(gc *gateCluster) {
	stores := make(map[string]conformNodeStore, len(r.nodes))
	for _, nid := range r.nodes {
		n := gc.nodes[nid]
		if n == nil {
			continue
		}
		eng := n.Engine(r.shardID)
		wc := n.WALCoordinator()
		if eng == nil || wc == nil || wc.WAL() == nil {
			continue
		}
		stores[nid] = conformNodeStore{
			eng: eng,
			wal: wc.WAL(),
		}
	}
	r.mu.Lock()
	r.stores = stores
	for nid := range stores {
		delete(r.crashed, nid)
	}
	clear(r.unattached)
	r.mu.Unlock()
}

// readLogLocked returns the durable WAL records of the shard on nodeID.  it
// fails when the node is down.  after a catchup install the WAL has a
// RecShardReset, and the read has only the records above the reset LSN.
func (r *protocolTraceRecorder) readLogLocked(nodeID string) (conformLogRead, bool) {
	s, ok := r.stores[nodeID]
	if !ok {
		return conformLogRead{}, false
	}
	st, ok := s.wal.ShardState(r.shardID)
	if !ok {
		return conformLogRead{}, false
	}
	var rd conformLogRead
	if anchor, has := s.wal.ShardResetAnchor(r.shardID); has {
		rd.resetLSN = int(anchor.LSN)
		rd.resetTerm = int(anchor.Term)
		rd.resetHash = anchor.PrefixHash
	}
	durable := int(st.DurableLSN)
	if durable < rd.resetLSN {
		return conformLogRead{}, false
	}
	rd.recs = make([]conformLogRec, 0, durable-rd.resetLSN)
	if durable > rd.resetLSN {
		err := s.wal.ReplayShardRange(r.shardID, uint64(rd.resetLSN)+1, st.DurableLSN, func(rec wal.Record) error {
			switch rec.Type {
			case wal.RecShardReset, wal.RecShardTruncate:
				return nil
			}
			rd.recs = append(rd.recs, conformLogRec{
				Term:      int(rec.Term),
				LSN:       int(rec.LSN),
				IsBarrier: rec.Type == wal.RecTermBarrier,
				Hash:      rec.PrefixHash,
			})
			return nil
		})
		if err != nil {
			return conformLogRead{}, false
		}
	}
	if len(rd.recs) != durable-rd.resetLSN {
		return conformLogRead{}, false
	}
	for i, rec := range rd.recs {
		if rec.LSN != rd.resetLSN+i+1 {
			return conformLogRead{}, false
		}
	}
	return rd, true
}

// fillResetPrefixes returns the full log of every read.  a read after a
// RecShardReset takes the records up to the reset LSN from a full log whose
// record at that LSN has the same term and prefix hash, which is the log the
// snapshot came from.  it fails when no full log matches.
func fillResetPrefixes(reads map[string]conformLogRead, order []string) (map[string][]conformLogRec, bool) {
	full := make(map[string][]conformLogRec, len(reads))
	for nid, rd := range reads {
		if rd.resetLSN == 0 {
			full[nid] = rd.recs
		}
	}
	for len(full) < len(reads) {
		progress := false
		for _, nid := range order {
			rd, ok := reads[nid]
			if _, done := full[nid]; !ok || done {
				continue
			}
			for i := len(order) - 1; i >= 0; i-- {
				src := full[order[i]]
				if len(src) < rd.resetLSN {
					continue
				}
				at := src[rd.resetLSN-1]
				if at.Term != rd.resetTerm || at.Hash != rd.resetHash {
					continue
				}
				recs := make([]conformLogRec, 0, rd.resetLSN+len(rd.recs))
				recs = append(recs, src[:rd.resetLSN]...)
				full[nid] = append(recs, rd.recs...)
				progress = true
				break
			}
		}
		if !progress {
			return nil, false
		}
	}
	return full, true
}

// tableStateLocked returns the table variables of the spec, the boot of each
// process and the partitions.
func (r *protocolTraceRecorder) tableStateLocked(tbl *cluster.Table) map[string]any {
	sr, ok := tbl.Shard(r.shardID)
	if !ok {
		return nil
	}
	specEpoch := 1
	if sr.Epoch > r.epochOffset {
		specEpoch = int(sr.Epoch - r.epochOffset)
	}
	nodeBoot := make(map[string]any, len(r.nodes))
	localBoot := make(map[string]any, len(r.nodes))
	partitioned := make(map[string]any, len(r.nodes))
	for _, nid := range r.nodes {
		nodeBoot[nid] = r.bootGenLocked(nid, tbl.Nodes[nid].BootID)
		localBoot[nid] = r.bootGenLocked(nid, r.runningBoot[nid])
		partitioned[nid] = r.partitioned[nid]
	}
	return map[string]any{
		"epoch":               specEpoch,
		"term":                int(sr.Term),
		"minCommittedTerm":    int(sr.MinCommittedTerm),
		"primary":             sr.Primary,
		"primaryBoot":         r.bootGenLocked(sr.Primary, sr.PrimaryBootID),
		"inSync":              nonNilStrings(sr.InSync),
		"expanding":           nonNilStrings(sr.Expanding),
		"preBarrierInSync":    nonNilStrings(sr.PreBarrierInSync),
		"waitLeaseBeforeOpen": sr.WaitLeaseBeforeOpen,
		"nodeBoot":            nodeBoot,
		"localBoot":           localBoot,
		"partitioned":         partitioned,
	}
}

// readStoresLocked reads the WAL of every node and every engine commit point.
// the nodes run while the recorder reads them, so it reads every commit point
// first, then the WAL of each follower, then the WAL of the primary of the
// table.  a commit point that it reads earlier never covers a record that a WAL
// that it reads later does not have yet, and a follower WAL never runs ahead
// of the primary WAL.  a crashed node keeps its last durable WAL read, while
// its post-crash persisted commit point is left free until restart.  a
// restarted node that the test did not attach yet is left free.
func (r *protocolTraceRecorder) readStoresLocked(primary string) (map[string]any, map[string]any, bool) {
	commits := make(map[string]any, len(r.nodes))
	for _, nid := range r.nodes {
		if s, ok := r.stores[nid]; ok {
			commits[nid] = int(s.eng.CommittedLSN())
			continue
		}
		if r.unattached[nid] || r.crashed[nid] {
			continue
		}
		c, ok := r.lastCommit[nid]
		if !ok {
			return nil, nil, false
		}
		commits[nid] = c
	}
	order := make([]string, 0, len(r.nodes))
	for _, nid := range r.nodes {
		if nid != primary {
			order = append(order, nid)
		}
	}
	if slices.Contains(r.nodes, primary) {
		order = append(order, primary)
	}
	reads := make(map[string]conformLogRead, len(r.nodes))
	for _, nid := range order {
		if r.unattached[nid] {
			continue
		}
		if _, up := r.stores[nid]; !up {
			recs, ok := r.lastLog[nid]
			if !ok {
				return nil, nil, false
			}
			reads[nid] = conformLogRead{recs: recs}
			continue
		}
		rd, ok := r.readLogLocked(nid)
		if !ok {
			return nil, nil, false
		}
		reads[nid] = rd
	}
	full, ok := fillResetPrefixes(reads, order)
	if !ok {
		return nil, nil, false
	}
	logs := make(map[string]any, len(r.nodes))
	for nid, recs := range full {
		logs[nid] = recs
	}
	if len(logs) < len(r.nodes) {
		logs["..."] = 0
	}
	if len(commits) < len(r.nodes) {
		commits["..."] = 0
	}
	return logs, commits, true
}

func (r *protocolTraceRecorder) recordStoreSnapshotLocked(logs, commits map[string]any) {
	for _, nid := range r.nodes {
		if recs, ok := logs[nid].([]conformLogRec); ok {
			r.lastLog[nid] = recs
			r.lastObsLog[nid] = recs
		}
		if c, ok := commits[nid].(int); ok {
			r.lastCommit[nid] = c
			r.lastObsCommit[nid] = c
			r.hasObsCommit[nid] = true
		} else {
			r.hasObsCommit[nid] = false
		}
	}
}

func (r *protocolTraceRecorder) storesChangedLocked(logs, commits map[string]any) bool {
	for _, nid := range r.nodes {
		if recs, ok := logs[nid].([]conformLogRec); ok {
			if !slices.Equal(recs, r.lastObsLog[nid]) {
				return true
			}
		}
		if c, ok := commits[nid].(int); ok {
			if !r.hasObsCommit[nid] || c != r.lastObsCommit[nid] {
				return true
			}
		}
	}
	return false
}

// addStoresLocked adds the WAL of every node and every engine commit point.
// it adds neither when one node cannot be read, or when a WAL after a
// RecShardReset matches no other log.
func (r *protocolTraceRecorder) addStoresLocked(st map[string]any, primary string) {
	logs, commits, ok := r.readStoresLocked(primary)
	if !ok {
		r.logGaps++
		return
	}
	r.recordStoreSnapshotLocked(logs, commits)
	st["durableLog"] = logs
	st["commitLSN"] = commits
}

// onStoreMilestone records a real WAL/commit observation when a replication or
// catchup RPC sees durableLog or commitLSN advance since the last observation.
func (r *protocolTraceRecorder) onStoreMilestone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active || r.lastTable == nil {
		return
	}
	st := r.tableStateLocked(r.lastTable)
	if st == nil {
		return
	}
	logs, commits, ok := r.readStoresLocked(st["primary"].(string))
	if !ok || !r.storesChangedLocked(logs, commits) {
		return
	}
	r.recordStoreSnapshotLocked(logs, commits)
	st["durableLog"] = logs
	st["commitLSN"] = commits
	r.appendLocked("", nil, st)
}

// installTransportObserver attaches a read-only drop hook on gc.mt that records
// real WAL/commit milestones on replication and catchup RPCs without dropping
// or mutating any message.
func (r *protocolTraceRecorder) installTransportObserver(t *testing.T, gc *gateCluster) {
	t.Helper()
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgReplBatch || msgID == cluster.MsgCatchupDoneReq {
			r.onStoreMilestone()
		}
		return nil
	})
	t.Cleanup(func() {
		gc.mt.SetDropHook(nil)
	})
}

// onlyNode constrains the value of nodeID in a per-node spec function and
// leaves the other nodes free.  the recorder has no reading of the other
// nodes that is consistent with this event.
func onlyNode(nodeID string, v any) map[string]any {
	return map[string]any{
		nodeID: v,
		"...":  0,
	}
}

// lastWALLocked returns the term of the last record in nodeID's durableLog in
// st, or 0 if unavailable or empty.
func lastWALTermInState(st map[string]any, nodeID string) int {
	logs, ok := st["durableLog"].(map[string]any)
	if !ok {
		return 0
	}
	recs, ok := logs[nodeID].([]conformLogRec)
	if !ok || len(recs) == 0 {
		return 0
	}
	return recs[len(recs)-1].Term
}

// addEventNodeLocked adds the local state that the replica emitted with ev.
func (r *protocolTraceRecorder) addEventNodeLocked(st map[string]any, nodeID string, ev cluster.TraceEvent) {
	mode, _ := ev.State["mode"].(string)
	open, _ := ev.State["open"].(bool)
	leaseValid, _ := ev.State["lease_valid"].(bool)
	promoting, _ := ev.State["promoting"].(bool)
	planned, _ := ev.State["planned_transfer"].(bool)
	term, _ := ev.State["term"].(uint64)
	acting := mode == cluster.ModePrimary.String() || (mode == cluster.ModeInit.String() && promoting)
	nodePrimary := "none"
	if acting {
		nodePrimary = nodeID
	}
	st["serving"] = onlyNode(nodeID, mode == cluster.ModePrimary.String() && open && leaseValid && !planned)
	st["promoting"] = onlyNode(nodeID, promoting)
	st["recovering"] = onlyNode(nodeID, mode == cluster.ModeRecovering.String())
	st["plannedTransfer"] = onlyNode(nodeID, planned)
	// Follower.HandleBatch appends higher-term records on the RPC goroutine
	// before Replica.eventLoop updates r.term; omit stale r.term when the WAL
	// already holds a higher term (except term 0 right after crash/restart).
	if lastT := lastWALTermInState(st, nodeID); term == 0 || int(term) >= lastT {
		st["nodeTerm"] = onlyNode(nodeID, int(term))
	}
	st["nodePrimary"] = onlyNode(nodeID, nodePrimary)
	if rc, ok := ev.State["repl_committed_lsn"].(uint64); ok {
		st["replCommit"] = onlyNode(nodeID, int(rc))
	} else if ptLSN, onLoop := ev.State["planned_transfer_lsn"].(uint64); onLoop {
		switch {
		case planned && !acting:
			st["replCommit"] = onlyNode(nodeID, int(ptLSN))
		case !acting:
			st["replCommit"] = onlyNode(nodeID, 0)
		}
	}
}

// replicaAction maps a replica trace event to a spec action.  an event that
// the replica emits in the middle of a transition, or whose effect another
// observation can see first, becomes an observation without an action.
func replicaAction(ev cluster.TraceEvent, nodeID string) (string, any) {
	switch ev.Action {
	case "PrepareTransfer":
		if len(ev.Params) >= 1 {
			if to, ok := ev.Params[0].(string); ok && to != "" {
				return "PrepareTransfer", []any{nodeID, to}
			}
		}
	case "AbortTransfer":
		if len(ev.Params) >= 1 {
			switch ev.Params[0] {
			case "pre_fence":
				return "AbortTransferPreFence", []any{nodeID}
			case "definitive_rejection":
				return "AbortTransfer", []any{nodeID}
			}
		}
	case "EnterRecovering":
		return "EnterRecovering", map[string]any{"f": nodeID}
	}
	return "", nil
}

// conformScheduled lists the actions that StateStoreProtocolTrace.tla allows
// only in the order of EnvSchedule.  the recorder observes each of them at
// the step where it happens.
var conformScheduled = map[string]bool{
	"Crash":                 true,
	"TogglePartition":       true,
	"EnterRecovering":       true,
	"RegisterNode":          true,
	"ShrinkInSync":          true,
	"BeginExpand":           true,
	"CommitExpandInSync":    true,
	"AbortExpand":           true,
	"ElectPrimary":          true,
	"ConfirmTermBarrier":    true,
	"ConfirmTransferAbort":  true,
	"PrepareTransfer":       true,
	"CommitTransferPrimary": true,
	"AbortTransferPreFence": true,
	"AbortTransfer":         true,
}

func (r *protocolTraceRecorder) appendLocked(action string, params any, st map[string]any) {
	if conformScheduled[action] {
		r.schedule = append(r.schedule, action)
	}
	r.observations = append(r.observations, conformObservation{
		Action: action,
		Params: params,
		State:  st,
	})
}

// recordInit writes the first observation.  it reads the real local state of
// every node, which the test has brought to the spec's initial state.
func (r *protocolTraceRecorder) recordInit(t *testing.T, gc *gateCluster, tbl *cluster.Table) {
	t.Helper()
	sr, ok := tbl.Shard(r.shardID)
	require.True(t, ok)
	r.attachStores(gc)

	nowMono := gc.clk.MonoNow()
	serving := make(map[string]any, len(r.nodes))
	promoting := make(map[string]any, len(r.nodes))
	recovering := make(map[string]any, len(r.nodes))
	planned := make(map[string]any, len(r.nodes))
	nodeTerm := make(map[string]any, len(r.nodes))
	nodePrimary := make(map[string]any, len(r.nodes))
	replCommit := make(map[string]any, len(r.nodes))
	for _, nid := range r.nodes {
		rep := gc.nodes[nid].Replica(r.shardID)
		require.NotNil(t, rep)
		mode := rep.Mode()
		require.Contains(t, []cluster.ReplicaMode{cluster.ModePrimary, cluster.ModeFollower}, mode, "node %s must be primary or follower at init", nid)
		serving[nid] = mode == cluster.ModePrimary && rep.IsOpen() && rep.Lease().Valid(nowMono)
		promoting[nid] = false
		recovering[nid] = false
		planned[nid] = rep.HasPlannedTransfer(0)
		nodeTerm[nid] = int(rep.CurrentTerm())
		nodePrimary[nid] = "none"
		replCommit[nid] = 0
		if mode == cluster.ModePrimary {
			nodePrimary[nid] = nid
			if rp := rep.Replicator(); rp != nil {
				replCommit[nid] = int(rp.CommittedLSN())
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastTable = tbl
	if sr.Epoch >= 1 {
		r.epochOffset = sr.Epoch - 1
	}
	for _, nid := range r.nodes {
		r.runningBoot[nid] = tbl.Nodes[nid].BootID
		r.partitioned[nid] = false
	}
	st := r.tableStateLocked(tbl)
	r.addStoresLocked(st, st["primary"].(string))
	require.Contains(t, st, "durableLog", "every node WAL must be readable at init")
	st["now"] = 0
	st["serving"] = serving
	st["promoting"] = promoting
	st["recovering"] = recovering
	st["plannedTransfer"] = planned
	st["nodeTerm"] = nodeTerm
	st["nodePrimary"] = nodePrimary
	st["replCommit"] = replCommit
	r.active = true
	r.appendLocked("", nil, st)
}

func (r *protocolTraceRecorder) onReplicaTrace(ev cluster.TraceEvent) {
	// events of the replica event loop model (spec/ReplicaActor.tla) and of the
	// KV pipeline model (spec/KVPipeline.tla) are not steps of StateStoreProtocol.tla.
	if strings.HasPrefix(ev.Action, "Actor.") || strings.HasPrefix(ev.Action, "KV.") {
		return
	}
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
	if nodeID == "" || r.lastTable == nil || !slices.Contains(r.nodes, nodeID) {
		return
	}
	if bootID, _ := ev.State["boot_id"].(string); bootID != r.runningBoot[nodeID] {
		return
	}
	st := r.tableStateLocked(r.lastTable)
	if st == nil {
		return
	}
	if _, attached := r.stores[nodeID]; !attached {
		r.unattached[nodeID] = true
	}
	r.addStoresLocked(st, st["primary"].(string))
	r.addEventNodeLocked(st, nodeID, ev)
	if ev.Action == "EnterRecovering" && len(ev.Params) >= 1 {
		if anchor, ok := ev.Params[0].(uint64); ok {
			st["recoverAnchor"] = onlyNode(nodeID, int(anchor))
		}
	}
	action, params := replicaAction(ev, nodeID)
	r.appendLocked(action, params, st)
}

// onTableApply runs inside MemCoordinator.Propose with the coordinator lock
// held.  it must not call the coordinator.
func (r *protocolTraceRecorder) onTableApply(cmd cluster.Command, prev, next *cluster.Table) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return
	}
	r.lastTable = next
	r.tableCmds = append(r.tableCmds, cmd.Type)
	if cmd.ShardID != 0 && cmd.ShardID != r.shardID {
		return
	}
	st := r.tableStateLocked(next)
	if st == nil {
		return
	}
	r.addStoresLocked(st, st["primary"].(string))
	sr, _ := next.Shard(r.shardID)
	prevSR, _ := prev.Shard(r.shardID)

	var action string
	var params any
	switch cmd.Type {
	case cluster.CmdElectPrimary:
		action = "ElectPrimary"
		params = []any{sr.Primary, nonNilStrings(sr.InSync)}
	case cluster.CmdConfirmTermBarrier:
		// a confirm at a term whose barrier the row already confirmed comes
		// from the old primary of an aborted transfer.
		action = "ConfirmTermBarrier"
		if prevSR.MinCommittedTerm == prevSR.Term {
			action = "ConfirmTransferAbort"
		}
		params = []any{sr.Primary}
	case cluster.CmdTransferPrimary:
		action = "CommitTransferPrimary"
		params = []any{cmd.FromNode, cmd.ToNode}
	case cluster.CmdShrinkInSync:
		action = "ShrinkInSync"
		params = []any{prevSR.Primary, cmd.NodeID}
	case cluster.CmdBeginExpand:
		action = "BeginExpand"
		params = []any{prevSR.Primary, cmd.NodeID}
	case cluster.CmdExpandInSync:
		action = "CommitExpandInSync"
		params = []any{prevSR.Primary, cmd.NodeID}
	case cluster.CmdAbortExpand:
		action = "AbortExpand"
		params = []any{prevSR.Primary, cmd.NodeID}
	case cluster.CmdRegisterNode:
		if prev.Nodes[cmd.Node.ID].BootID != next.Nodes[cmd.Node.ID].BootID && prev.Nodes[cmd.Node.ID].BootID != "" {
			action = "RegisterNode"
			params = []any{cmd.Node.ID}
		}
	}
	r.appendLocked(action, params, st)
}

type conformNodeView struct {
	mode       cluster.ReplicaMode
	open       bool
	lease      bool
	planned    bool
	term       uint64
	replCommit int
	hasRepl    bool
	up         bool
}

func (r *protocolTraceRecorder) collectNodeViews(gc *gateCluster) map[string]conformNodeView {
	nowMono := gc.clk.MonoNow()
	views := make(map[string]conformNodeView, len(r.nodes))
	for _, nid := range r.nodes {
		n := gc.nodes[nid]
		if n == nil || n.Replica(r.shardID) == nil {
			continue
		}
		rep := n.Replica(r.shardID)
		v := conformNodeView{
			mode:    rep.Mode(),
			open:    rep.IsOpen(),
			lease:   rep.Lease().Valid(nowMono),
			planned: rep.HasPlannedTransfer(0),
			term:    rep.CurrentTerm(),
			up:      true,
		}
		if rp := rep.Replicator(); rp != nil {
			v.replCommit = int(rp.CommittedLSN())
			v.hasRepl = true
		}
		views[nid] = v
	}
	return views
}

// applyNodeViews populates per-node spec fields from live Replica views.  any
// node that is down or in ModeInit is left free via "..." unless crashedNode
// names the node that just took CrashStep.
func (r *protocolTraceRecorder) applyNodeViews(st map[string]any, views map[string]conformNodeView, crashedNode string) {
	serving := make(map[string]any, len(r.nodes))
	recovering := make(map[string]any, len(r.nodes))
	planned := make(map[string]any, len(r.nodes))
	nodeTerm := make(map[string]any, len(r.nodes))
	promoting := make(map[string]any, len(r.nodes))
	nodePrimary := make(map[string]any, len(r.nodes))
	replCommit := make(map[string]any, len(r.nodes))

	for _, nid := range r.nodes {
		if nid == crashedNode {
			serving[nid] = false
			recovering[nid] = false
			planned[nid] = false
			nodeTerm[nid] = 0
			promoting[nid] = false
			nodePrimary[nid] = "none"
			replCommit[nid] = 0
			continue
		}
		v := views[nid]
		if !v.up {
			continue
		}
		serving[nid] = v.mode == cluster.ModePrimary && v.open && v.lease && !v.planned
		recovering[nid] = v.mode == cluster.ModeRecovering
		planned[nid] = v.planned
		if lastT := lastWALTermInState(st, nid); v.term == 0 || int(v.term) >= lastT {
			nodeTerm[nid] = int(v.term)
		}
		if v.mode == cluster.ModeInit {
			continue
		}
		promoting[nid] = false
		if v.mode == cluster.ModePrimary {
			nodePrimary[nid] = nid
			if v.hasRepl {
				replCommit[nid] = v.replCommit
			}
		} else {
			nodePrimary[nid] = "none"
			if !v.planned {
				replCommit[nid] = 0
			}
		}
	}

	setPartial := func(key string, m map[string]any) {
		if len(m) == 0 {
			return
		}
		if len(m) < len(r.nodes) {
			m["..."] = 0
		}
		st[key] = m
	}
	setPartial("serving", serving)
	setPartial("recovering", recovering)
	setPartial("plannedTransfer", planned)
	setPartial("nodeTerm", nodeTerm)
	setPartial("promoting", promoting)
	setPartial("nodePrimary", nodePrimary)
	setPartial("replCommit", replCommit)
}

// recordSnapshot writes an observation without an action at a point where the
// test waited for the cluster to settle.  it reads the local state of every
// running node; a down node or one in ModeInit leaves unknown fields free.
func (r *protocolTraceRecorder) recordSnapshot(gc *gateCluster) {
	views := r.collectNodeViews(gc)

	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.tableStateLocked(r.lastTable)
	r.addStoresLocked(st, st["primary"].(string))
	r.applyNodeViews(st, views, "")
	r.appendLocked("", nil, st)
}

func (r *protocolTraceRecorder) recordTogglePartition(gc *gateCluster, nodeID string, nowPartitioned bool) {
	views := r.collectNodeViews(gc)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.partitioned[nodeID] = nowPartitioned
	st := r.tableStateLocked(r.lastTable)
	r.addStoresLocked(st, st["primary"].(string))
	r.applyNodeViews(st, views, "")
	r.appendLocked("TogglePartition", []any{nodeID}, st)
}

// recordCrash records Crash(nodeID) after gc.crashNode stopped the node.  the
// spec gives the next process its boot at the crash, so nextBootID is the
// BootID that the test restarts the node with.  when nextBootID is empty,
// noteRestart binds the BootID later.
func (r *protocolTraceRecorder) recordCrash(gc *gateCluster, nodeID, nextBootID string) {
	views := r.collectNodeViews(gc)

	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.stores, nodeID)
	r.crashed[nodeID] = true
	r.unattached[nodeID] = false
	if nextBootID == "" {
		r.pendingBoots++
		nextBootID = fmt.Sprintf("%s-crash-%d", nodeID, r.pendingBoots)
	}
	r.runningBoot[nodeID] = nextBootID
	st := r.tableStateLocked(r.lastTable)
	r.addStoresLocked(st, st["primary"].(string))
	r.applyNodeViews(st, views, nodeID)
	r.appendLocked("Crash", []any{nodeID}, st)
}

// noteRestart binds bootID to the boot that recordCrash gave the next process
// of nodeID.
func (r *protocolTraceRecorder) noteRestart(nodeID, bootID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.runningBoot[nodeID]
	if cur == bootID {
		return
	}
	r.bootGen[nodeID][bootID] = r.bootGenLocked(nodeID, cur)
	r.runningBoot[nodeID] = bootID
}

// chaosConformSink returns the trace sink for a chaos seed, or nil when
// -statestore.chaos.conform is not set.
func chaosConformSink(holder *atomic.Pointer[protocolTraceRecorder]) func(cluster.TraceEvent) {
	if !*flagChaosConform {
		return nil
	}
	return func(ev cluster.TraceEvent) {
		if r := holder.Load(); r != nil {
			r.onReplicaTrace(ev)
		}
	}
}

// startChaosConform waits until the run shard is in the initial state of the
// spec and starts the recorder of a chaos seed.  it returns nil when
// -statestore.chaos.conform is not set.
func startChaosConform(t *testing.T, gc *gateCluster, shardID uint32, holder *atomic.Pointer[protocolTraceRecorder]) *protocolTraceRecorder {
	t.Helper()
	if !*flagChaosConform {
		return nil
	}
	conformWait(t, gc, 10*time.Second, "the run shard reaches the initial state of the spec", func() bool {
		gc.advanceClock(5 * time.Millisecond)
		sr, ok := gc.coord.Table().Shard(shardID)
		if !ok || sr.Term != 1 || sr.MinCommittedTerm != 1 || len(sr.InSync) != len(gc.nodeOrder) {
			return false
		}
		p := gc.nodes[sr.Primary]
		if p == nil || p.Replica(shardID) == nil || !p.Replica(shardID).IsOpen() {
			return false
		}
		for _, nid := range gc.nodeOrder {
			n := gc.nodes[nid]
			if n == nil || n.Engine(shardID).DurableLSN() != 1 || n.Engine(shardID).CommittedLSN() < 1 {
				return false
			}
		}
		return true
	})
	rec := newProtocolTraceRecorder(shardID, gc.nodeOrder)
	gc.coord.SetOnApply(rec.onTableApply)
	rec.recordInit(t, gc, gc.coord.Table())
	rec.installTransportObserver(t, gc)
	holder.Store(rec)
	gc.onCrash = func(nodeID string) {
		rec.recordCrash(gc, nodeID, "")
	}
	gc.onRestart = func(nodeID, bootID string) {
		rec.noteRestart(nodeID, bootID)
		rec.attachStores(gc)
	}
	return rec
}

// checkChaosConform runs everystate conform on the trace of a chaos seed.
func checkChaosConform(t *testing.T, gc *gateCluster, rec *protocolTraceRecorder) {
	t.Helper()
	if rec == nil {
		return
	}
	everystateBin := findEverystateBinary(t)
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "_")+".jsonl")
	_, schedule := rec.writeJSONL(t, tracePath)
	rec.mu.Lock()
	gaps := rec.logGaps
	rec.mu.Unlock()
	require.Zero(t, gaps, "every observation must carry the WAL contents and commit points of the nodes")
	runEverystateConform(t, everystateBin, tracePath, gc.nodeOrder, schedule, false)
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

// writeJSONL writes the trace to path and returns the number of observations
// and the schedule of the trace.
func (r *protocolTraceRecorder) writeJSONL(t *testing.T, path string) (int, []string) {
	t.Helper()
	r.mu.Lock()
	obs := slices.Clone(r.observations)
	schedule := slices.Clone(r.schedule)
	r.mu.Unlock()

	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(sb.String()), 0o600))
	return len(obs), schedule
}

func nonNilStrings(in []string) []string {
	out := slices.Clone(in)
	if out == nil {
		out = []string{}
	}
	return out
}

func findEverystateBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("everystate"); err == nil && p != "" {
		return p
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if _, err := os.Stat(brewPath); err == nil {
		return brewPath
	}
	if os.Getenv("CI") != "" || os.Getenv("REQUIRE_EVERYSTATE") != "" {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set); install everystate to run conformance gates")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set CI=1 to require conformance gates")
	return ""
}

// conformSpecDir returns the spec directory next to this file, so the test
// finds the spec from any working directory.
func conformSpecDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "spec")
}

// conformSpecCopy copies the spec into a new directory and writes
// ConformSchedule.tla with the schedule of one trace and the conformance
// config with Nodes set to nodes.  it returns the paths of
// StateStoreProtocolTrace.tla and of the config.
func conformSpecCopy(t *testing.T, nodes, schedule []string) (string, string) {
	t.Helper()
	src := conformSpecDir(t)
	dir := t.TempDir()
	for _, name := range []string{"StateStoreProtocol.tla", "StateStoreProtocolTrace.tla"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	quoted := make([]string, len(schedule))
	for i, a := range schedule {
		quoted[i] = fmt.Sprintf("%q", a)
	}
	sched := "---- MODULE ConformSchedule ----\nEnvSchedule == <<" + strings.Join(quoted, ", ") + ">>\n====\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ConformSchedule.tla"), []byte(sched), 0o600))

	base, err := os.ReadFile(filepath.Join(src, "StateStoreProtocol_Conformance.cfg"))
	require.NoError(t, err)
	cfg := strings.Replace(string(base), "Nodes = {n1, n2, n3}", "Nodes = {"+strings.Join(nodes, ", ")+"}", 1)
	cfgPath := filepath.Join(dir, "StateStoreProtocol_Conformance.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	return filepath.Join(dir, "StateStoreProtocolTrace.tla"), cfgPath
}

// runEverystateConform checks the trace at tracePath.  when needVerdict is
// set, a run that stops at conformStateLimit without a verdict fails the test.
func runEverystateConform(t *testing.T, everystateBin, tracePath string, nodes, schedule []string, needVerdict bool) {
	t.Helper()
	specPath, cfgPath := conformSpecCopy(t, nodes, schedule)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", fmt.Sprint(conformHiddenSteps),
		"-limit", fmt.Sprint(conformStateLimit),
		"-stutter",
		"-trace", tracePath,
		"-config", cfgPath,
		specPath,
	)
	out, err := cmd.CombinedOutput()
	// exit status 22 means that everystate stopped at conformStateLimit
	// without a verdict.  that is no proof that the trace does not conform.
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 22 && !needVerdict {
		t.Skipf("everystate conform gave no verdict within %d spec states (trace %s):\n%s",
			conformStateLimit, tracePath, strings.TrimSpace(string(out)))
	}
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed (%v):\n%s\ntrace (%s):\n%s",
			err, string(out), tracePath, string(traceBytes))
	}
	t.Logf("everystate conform PASS:\n%s", strings.TrimSpace(string(out)))
}

// conformWait polls cond until it returns true.  cond advances the sim clock.
// the wait fails after simBudget of sim time.  the wall limit only stops a
// cond that does not advance the clock.
func conformWait(t *testing.T, gc *gateCluster, simBudget time.Duration, desc string, cond func() bool) {
	t.Helper()
	start := gc.clk.MonoNow()
	wallLimit := time.Now().Add(2 * time.Minute)
	for !cond() {
		if gc.clk.MonoNow()-start >= simBudget {
			t.Fatalf("waited %s of sim time for %s\n%s", gc.clk.MonoNow()-start, desc, gc.shardDiag())
		}
		if time.Now().After(wallLimit) {
			t.Fatalf("sim clock moved %s in 2m of wall time while waiting for %s", gc.clk.MonoNow()-start, desc)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestEverystateTraceConformance runs a real 3-node RF=3 cluster, records the
// trace events of every replica, every committed table command, the real WAL
// contents and the real engine commit points, and checks with everystate
// conform that the run is a behaviour of spec/StateStoreProtocol.tla.
func TestEverystateTraceConformance(t *testing.T) {
	everystateBin := findEverystateBinary(t)
	ctx := context.Background()
	nodeNames := []string{"n1", "n2", "n3"}

	bootRF3 := func(t *testing.T, baseMS int64) (*gateCluster, *protocolTraceRecorder, uint32, string, []string) {
		t.Helper()
		var rec atomic.Pointer[protocolTraceRecorder]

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
			partitionable: true,
			traceSink: func(ev cluster.TraceEvent) {
				if r := rec.Load(); r != nil {
					r.onReplicaTrace(ev)
				}
			},
		})

		sid := gc.coord.Table().RunShardIDs[0]
		conformWait(t, gc, 30*time.Second, "the term 1 barrier is committed on all 3 nodes", func() bool {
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
				if gc.nodes[nid].Engine(sid).DurableLSN() < 1 || gc.nodes[nid].Engine(sid).CommittedLSN() < 1 {
					return false
				}
			}
			return true
		})
		gc.sendAllReports(ctx)

		sr0, _ := gc.coord.Table().Shard(sid)
		r := newProtocolTraceRecorder(sid, nodeNames)
		gc.coord.SetOnApply(r.onTableApply)
		r.recordInit(t, gc, gc.coord.Table())
		r.installTransportObserver(t, gc)
		gc.onRestart = func(nodeID, bootID string) {
			r.noteRestart(nodeID, bootID)
			r.attachStores(gc)
		}
		rec.Store(r)

		var followers []string
		for _, nid := range nodeNames {
			if nid != sr0.Primary {
				followers = append(followers, nid)
			}
		}
		return gc, r, sid, sr0.Primary, followers
	}

	// runClientOp runs fn while the test advances the sim clock, so client
	// timeouts and retries run on sim time.
	runClientOp := func(t *testing.T, gc *gateCluster, fn func() error) {
		t.Helper()
		errCh := make(chan error, 1)
		go func() {
			errCh <- fn()
		}()
		var opErr error
		done := false
		conformWait(t, gc, 20*time.Second, "client operation", func() bool {
			select {
			case opErr = <-errCh:
				done = true
				return true
			default:
				gc.advanceClock(2 * time.Millisecond)
				return false
			}
		})
		require.True(t, done)
		require.NoError(t, opErr)
	}

	flushPrimary := func(t *testing.T, gc *gateCluster, sid uint32, primary string) {
		t.Helper()
		rep := gc.nodes[primary].Replica(sid).Replicator()
		require.NotNil(t, rep)
		runClientOp(t, gc, func() error {
			fCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := rep.FlushPeers(fCtx)
			return err
		})
	}

	// settle advances the clock until every follower in InSync has the
	// primary's commit point, then records a snapshot.
	settle := func(t *testing.T, gc *gateCluster, rec *protocolTraceRecorder, sid uint32, desc string) {
		t.Helper()
		conformWait(t, gc, 10*time.Second, desc, func() bool {
			gc.advanceClock(5 * time.Millisecond)
			sr, _ := gc.coord.Table().Shard(sid)
			p := gc.nodes[sr.Primary]
			if p == nil {
				return false
			}
			pc := p.Engine(sid).CommittedLSN()
			for _, nid := range sr.InSync {
				n := gc.nodes[nid]
				if n == nil || n.Engine(sid).CommittedLSN() != pc || n.Engine(sid).DurableLSN() != p.Engine(sid).DurableLSN() {
					return false
				}
			}
			return true
		})
		rec.recordSnapshot(gc)
	}

	isolateNode := func(gc *gateCluster, rec *protocolTraceRecorder, nodeID string) {
		gc.nodePart[nodeID].Store(true)
		for _, other := range nodeNames {
			if other != nodeID {
				gc.mt.Partition(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
			}
		}
		rec.recordTogglePartition(gc, nodeID, true)
	}
	// reconnectNode records the observation before it heals the links.  after
	// the heal the primary can deliver a record to the node at once, and an
	// observation that contains that record does not match TogglePartition.
	reconnectNode := func(gc *gateCluster, rec *protocolTraceRecorder, nodeID string) {
		rec.recordTogglePartition(gc, nodeID, false)
		gc.nodePart[nodeID].Store(false)
		for _, other := range nodeNames {
			if other != nodeID {
				gc.mt.Heal(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
			}
		}
	}

	checkTrace := func(t *testing.T, rec *protocolTraceRecorder, name string, minObs int) {
		t.Helper()
		// STATESTORE_CONFORM_TRACE_DIR keeps the trace files after the test.
		dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
		if dir == "" {
			dir = t.TempDir()
		}
		tracePath := filepath.Join(dir, name+".jsonl")
		nObs, schedule := rec.writeJSONL(t, tracePath)
		require.GreaterOrEqual(t, nObs, minObs)
		rec.mu.Lock()
		gaps := rec.logGaps
		rec.mu.Unlock()
		t.Logf("%s: %d observations, %d without WAL contents", name, nObs, gaps)
		require.Zero(t, gaps, "every observation must carry the WAL contents and commit points of the nodes")
		runEverystateConform(t, everystateBin, tracePath, nodeNames, schedule, true)
	}

	var runSeq atomic.Uint64
	// createRun writes one run through the client.  after a failover the
	// client can still route to the old primary, so a write that reaches no
	// replica is sent again once the client refreshes its table.
	createRun := func(t *testing.T, gc *gateCluster, _ string) {
		t.Helper()
		id := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		var lastErr error
		for range 20 {
			errCh := make(chan error, 1)
			go func() {
				opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := extCreate(opCtx, gc.client, gateCreateState(id, "", 64))
				errCh <- err
			}()
			conformWait(t, gc, 20*time.Second, "client write", func() bool {
				select {
				case lastErr = <-errCh:
					return true
				default:
					gc.advanceClock(2 * time.Millisecond)
					return false
				}
			})
			if lastErr == nil || !errors.Is(lastErr, cluster.ErrPeerUnavailable) {
				break
			}
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
			_, _ = gc.client.RefreshTable(ctx)
		}
		require.NoError(t, lastErr)
	}

	t.Run("UnplannedFailover_InSyncSuffixTruncation_And_PrimaryRestart", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_000_000_000)
		fLow, fHigh := followers[0], followers[1]
		if fHigh < fLow {
			fLow, fHigh = fHigh, fLow
		}

		// 1. a committed write on p0 across all 3 replicas.
		createRun(t, gc, "conf-w1")
		flushPrimary(t, gc, sid, p0)
		gc.sendAllReports(ctx)
		settle(t, gc, rec, sid, "write 1 is committed on all nodes")
		require.Equal(t, uint64(2), gc.nodes[p0].Engine(sid).DurableLSN())

		// 2. cut the link from p0 to fLow and write on p0.  LSN 3 reaches
		// fHigh only and does not commit.  the controller keeps the reports
		// from before the write, because the test does not move the clock.
		gc.mt.Partition(gc.nodeSpecs[p0].Addr, gc.nodeSpecs[fLow].Addr)
		idUncommitted := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		go func() {
			wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, _ = extCreate(wCtx, gc.nodes[p0].Engine(sid), gateCreateState(idUncommitted, "conf-uncommitted", 64))
		}()
		waitUntil(t, 10*time.Second, "LSN 3 is durable on p0 and fHigh only", func() bool {
			return gc.nodes[p0].Engine(sid).DurableLSN() >= 3 && gc.nodes[fHigh].Engine(sid).DurableLSN() >= 3
		})
		require.Equal(t, uint64(2), gc.nodes[fLow].Engine(sid).DurableLSN())
		require.Equal(t, uint64(2), gc.nodes[p0].Engine(sid).CommittedLSN())
		rec.recordSnapshot(gc)

		// 3. p0 loses power and restarts with a new boot.  the controller
		// sees a rebooted primary.  both followers report LSN 2, so the
		// NodeID tie-break elects fLow and NewInSync keeps fHigh.
		gc.crashNode(p0, sim.PowerLossDropAll)
		rec.recordCrash(gc, p0, p0+"-boot-2")
		gc.mt.Heal(gc.nodeSpecs[p0].Addr, gc.nodeSpecs[fLow].Addr)
		gc.restartNode(p0, p0+"-boot-2")
		rec.attachStores(gc)
		waitUntil(t, 10*time.Second, "the new boot of p0 is in the table", func() bool {
			return rec.hasTableCmd(cluster.CmdRegisterNode)
		})
		require.NoError(t, gc.ctrl.Step(ctx))
		sr2, _ := gc.coord.Table().Shard(sid)
		require.Equal(t, fLow, sr2.Primary)
		require.Equal(t, uint64(2), sr2.Term)
		require.ElementsMatch(t, []string{fLow, fHigh}, sr2.InSync)

		// 4. fLow appends its term 2 barrier at LSN 3 and sends it to fHigh.
		// the barrier conflicts with the term 1 record at LSN 3 on fHigh.
		// fHigh did not apply that record, so it truncates its WAL in the
		// batch, without ModeRecovering.  fLow waits out the lease of p0,
		// confirms its barrier and opens.
		conformWait(t, gc, 30*time.Second, "fHigh replaces LSN 3 with the term 2 barrier and fLow opens", func() bool {
			gc.advanceClock(50 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			if sr.Primary != fLow || sr.MinCommittedTerm != 2 || !gc.nodes[fLow].Replica(sid).IsOpen() {
				return false
			}
			walTerm, durable, _, _ := gc.nodes[fHigh].Engine(sid).WALState()
			return walTerm == 2 && durable >= 3
		})
		require.True(t, rec.hasReplicaAction("PromoteAppendBarrier"))
		require.True(t, rec.hasTableCmd(cluster.CmdElectPrimary))
		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier))
		settle(t, gc, rec, sid, "the term 2 barrier is committed on the 2-node InSync set")

		// 5. a committed write on the new primary.
		createRun(t, gc, "conf-w2")
		settle(t, gc, rec, sid, "write 2 is committed on the 2-node InSync set")

		checkTrace(t, rec, "unplanned_failover", 12)
	})

	t.Run("PlannedTransferPrimary", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_100_000_000)
		target := followers[0]

		createRun(t, gc, "conf-xfer-w1")
		flushPrimary(t, gc, sid, p0)
		gc.sendAllReports(ctx)
		settle(t, gc, rec, sid, "write 1 is committed on all nodes")

		// PrepareTransfer, FenceTransfer, CommitTransferPrimary, then the
		// target promotes and confirms without WaitLeaseBeforeOpen.
		runClientOp(t, gc, func() error {
			return gc.client.TransferPrimary(ctx, sid, target)
		})
		conformWait(t, gc, 20*time.Second, "the transfer target confirms its barrier and opens", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == target && sr.Term == 2 && sr.MinCommittedTerm == 2 && gc.nodes[target].Replica(sid).IsOpen()
		})
		require.True(t, rec.hasReplicaAction("PrepareTransfer"))
		require.True(t, rec.hasTableCmd(cluster.CmdTransferPrimary))
		require.True(t, rec.hasReplicaAction("PromoteAppendBarrier"))
		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier))
		flushPrimary(t, gc, sid, target)
		settle(t, gc, rec, sid, "the term 2 barrier is committed on all nodes")

		createRun(t, gc, "conf-xfer-w2")
		flushPrimary(t, gc, sid, target)
		settle(t, gc, rec, sid, "write 2 is committed on all nodes")

		checkTrace(t, rec, "planned_transfer", 8)
	})

	t.Run("Shrink_Catchup_BeginExpand_CommitExpandInSync", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_200_000_000)
		fTarget := followers[0]

		createRun(t, gc, "conf-exp-w1")
		flushPrimary(t, gc, sid, p0)
		gc.sendAllReports(ctx)
		settle(t, gc, rec, sid, "write 1 is committed on all nodes")

		// partition fTarget and let p0 shrink it out of InSync.
		isolateNode(gc, rec, fTarget)
		srBefore, _ := gc.coord.Table().Shard(sid)
		require.NoError(t, gc.nodes[p0].Replica(sid).ProposeShrinkMember(ctx, fTarget, srBefore.Term, srBefore.Epoch))
		require.NoError(t, gc.nodes[p0].ReconcileTable(ctx, gc.coord.Table()))
		require.True(t, rec.hasTableCmd(cluster.CmdShrinkInSync))

		// commit a write on the 2-node InSync set.
		createRun(t, gc, "conf-exp-w2")
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "write 2 is committed on the 2-node InSync set")

		// heal fTarget.  catchup, RegisterExpanding, CmdBeginExpand and
		// CmdExpandInSync bring it back.
		reconnectNode(gc, rec, fTarget)
		conformWait(t, gc, 30*time.Second, "fTarget completes CmdBeginExpand and CmdExpandInSync", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return slices.Contains(sr.InSync, fTarget) && len(sr.Expanding) == 0
		})
		require.True(t, rec.hasTableCmd(cluster.CmdBeginExpand))
		require.True(t, rec.hasTableCmd(cluster.CmdExpandInSync))
		settle(t, gc, rec, sid, "all 3 nodes have the primary commit point")

		checkTrace(t, rec, "shrink_expand", 8)
	})

	t.Run("RejectedTransfer_RestoresPrimary", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_400_000_000)
		target := followers[0]

		createRun(t, gc, "conf-reject-w1")
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "write 1 is committed on all nodes")

		// the target is degraded in the table, so CmdTransferPrimary fails
		// after p0 fenced.  p0 proposes CmdConfirmTermBarrier at its own term,
		// which moves the epoch.  p0 then restores at the same term from the
		// commit point it recorded at the fence and opens again after a
		// report.
		degraded := true
		_, err := gc.coord.Propose(ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   target,
			Degraded: &degraded,
		})
		require.NoError(t, err)
		errCh := make(chan error, 1)
		go func() {
			errCh <- gc.nodes[p0].Replica(sid).ExecuteTransferPrimary(ctx, target, 1)
		}()
		var xferErr error
		conformWait(t, gc, 20*time.Second, "the rejected transfer returns", func() bool {
			select {
			case xferErr = <-errCh:
				return true
			default:
				gc.advanceClock(2 * time.Millisecond)
				return false
			}
		})
		require.ErrorIs(t, xferErr, cluster.ErrInvalidCommand)
		require.True(t, rec.hasReplicaAction("PrepareTransfer"))
		require.True(t, rec.hasReplicaAction("AbortTransfer"))
		require.False(t, rec.hasTableCmd(cluster.CmdTransferPrimary))
		conformWait(t, gc, 10*time.Second, "p0 opens again at term 1", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == p0 && sr.Term == 1 && gc.nodes[p0].Replica(sid).IsOpen()
		})
		rec.recordSnapshot(gc)

		degraded = false
		_, err = gc.coord.Propose(ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   target,
			Degraded: &degraded,
		})
		require.NoError(t, err)
		createRun(t, gc, "conf-reject-w2")
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "write 2 is committed on all nodes")

		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier), "p0 restores only after the table applies its abort confirm")
		checkTrace(t, rec, "rejected_transfer", 8)
	})

	t.Run("PrimaryCrash_ShrinkingElection_RestartAndExpand", func(t *testing.T) {
		gc, rec, sid, p0, _ := bootRF3(t, 1_766_300_000_000)

		createRun(t, gc, "conf-crash-w1")
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "write 1 is committed on all nodes")

		// the primary loses power.  it stops reporting, the controller
		// elects a follower with a NewInSync set without p0, and the new
		// primary waits out the lease of p0 before it confirms its barrier.
		gc.crashNode(p0, sim.PowerLossDropAll)
		rec.recordCrash(gc, p0, p0+"-boot-2")
		conformWait(t, gc, 30*time.Second, "a follower is elected and confirms its term 2 barrier", func() bool {
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			if sr.Primary == p0 || sr.Term != 2 || sr.MinCommittedTerm != 2 {
				return false
			}
			rep := gc.nodes[sr.Primary].Replica(sid)
			return rep != nil && rep.IsOpen()
		})
		sr2, _ := gc.coord.Table().Shard(sid)
		require.Len(t, sr2.InSync, 2)
		require.NotContains(t, sr2.InSync, p0, "the election drops the crashed primary from InSync")
		require.True(t, rec.hasTableCmd(cluster.CmdElectPrimary))
		require.True(t, rec.hasTableCmd(cluster.CmdConfirmTermBarrier))
		settle(t, gc, rec, sid, "the term 2 barrier is committed on the 2-node InSync set")

		createRun(t, gc, "conf-crash-w2")
		settle(t, gc, rec, sid, "write 2 is committed on the 2-node InSync set")

		// p0 restarts with a new boot, registers it, catches up and joins
		// InSync again through CmdBeginExpand and CmdExpandInSync.
		gc.advanceClock(10 * time.Millisecond)
		gc.restartNode(p0, p0+"-boot-2")
		rec.attachStores(gc)
		conformWait(t, gc, 30*time.Second, "p0 registers, catches up and joins InSync", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return slices.Contains(sr.InSync, p0) && len(sr.Expanding) == 0
		})
		require.True(t, rec.hasTableCmd(cluster.CmdRegisterNode))
		require.True(t, rec.hasTableCmd(cluster.CmdBeginExpand))
		require.True(t, rec.hasTableCmd(cluster.CmdExpandInSync))
		settle(t, gc, rec, sid, "all 3 nodes have the primary commit point")

		checkTrace(t, rec, "primary_crash", 10)
	})

	t.Run("Term1_Term2_Term3_ReadABA", func(t *testing.T) {
		gc, rec, sid, p0, followers := bootRF3(t, 1_766_500_000_000)
		p1 := followers[0]
		eng0 := gc.nodes[p0].Engine(sid)
		require.NotNil(t, eng0)

		// 1. Seed a committed run in Term 1 across all 3 nodes.
		runID := gateRunID(uint64(gc.clk.NowMS()), runSeq.Add(1))
		runClientOp(t, gc, func() error {
			_, err := extCreate(ctx, gc.client, gateCreateState(runID, "", 64))
			return err
		})
		flushPrimary(t, gc, sid, p0)
		gc.sendAllReports(ctx)
		settle(t, gc, rec, sid, "term 1 seed run is committed on all nodes")

		// 2. Pause a Term-1 MsgLoadExecutionState read inside ReadCommitWaiter
		// by briefly partitioning p0 from followers while staging a step write.
		origWaiter := gc.nodes[p0].Replica(sid).Replicator().WaitCommitted
		entered := make(chan struct{})
		committed := make(chan struct{})
		resume := make(chan struct{})
		var enterOnce, commitOnce, resumeOnce sync.Once
		unblockRead := func() { resumeOnce.Do(func() { close(resume) }) }
		defer unblockRead()

		eng0.SetReadCommitWaiter(func(wctx context.Context, lsn uint64) error {
			enterOnce.Do(func() { close(entered) })
			err := origWaiter(wctx, lsn)
			if err == nil {
				commitOnce.Do(func() { close(committed) })
				<-resume
			}
			return err
		})

		isolateNode(gc, rec, p0)
		stageErrCh := make(chan error, 1)
		go func() {
			_, err := eng0.AppendItem(ctx, record.AppendItemReq{
				ID:     runID.RunID,
				ItemID: "aba-s1",
				Data:   []byte(`"term1-aba-secret"`),
			})
			stageErrCh <- err
		}()
		waitUntil(t, 5*time.Second, "term 1 step write stages on p0", func() bool {
			_, _, staged, _ := eng0.WALState()
			return staged > eng0.CommittedLSN()
		})

		tbl1 := gc.coord.Table()
		sr1, _ := tbl1.Shard(sid)
		type readRes struct {
			body []byte
			err  error
		}
		readCh := make(chan readRes, 1)
		go func() {
			_, b, err := gc.nodes[p0].HandleRPC(ctx, cluster.MsgLoadExecutionState, cluster.EncodeLoadSectionsReq(cluster.LoadSectionsReq{
				Header: cluster.ClientHeader{
					ShardID:      sid,
					Epoch:        sr1.Epoch,
					TableVersion: tbl1.Version,
				},
				ID:   runID.RunID,
				Mask: record.SectionItems,
			}))
			readCh <- readRes{body: b, err: err}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			t.Fatal("Term-1 read did not enter ReadCommitWaiter")
		}

		// 3. Reconnect p0 so the Term-1 write commits and the read parks at <-resume.
		reconnectNode(gc, rec, p0)
		conformWait(t, gc, 15*time.Second, "term 1 step write commits and read parks", func() bool {
			gc.advanceClock(5 * time.Millisecond)
			gc.sendAllReports(ctx)
			select {
			case <-committed:
				return true
			default:
				return false
			}
		})
		require.NoError(t, <-stageErrCh)
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "term 1 step write is committed on all nodes")

		// 4. Transfer primary p0 -> p1 (Term 2) and commit a Term-2 write on p1.
		runClientOp(t, gc, func() error {
			return gc.client.TransferPrimary(ctx, sid, p1)
		})
		conformWait(t, gc, 20*time.Second, "p1 opens in term 2", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == p1 && sr.Term == 2 && sr.MinCommittedTerm == 2 && gc.nodes[p1].Replica(sid).IsOpen()
		})
		flushPrimary(t, gc, sid, p1)
		settle(t, gc, rec, sid, "term 2 barrier is committed on all nodes")

		createRun(t, gc, "conf-aba-w2")
		flushPrimary(t, gc, sid, p1)
		settle(t, gc, rec, sid, "term 2 write is committed on all nodes")

		// 5. Transfer primary p1 -> p0 (Term 3) so p0 regains primaryship with
		// a fresh valid Term-3 lease and !IsFenced().
		runClientOp(t, gc, func() error {
			return gc.client.TransferPrimary(ctx, sid, p0)
		})
		conformWait(t, gc, 20*time.Second, "p0 reopens in term 3", func() bool {
			gc.advanceClock(25 * time.Millisecond)
			gc.sendAllReports(ctx)
			sr, _ := gc.coord.Table().Shard(sid)
			return sr.Primary == p0 && sr.Term == 3 && sr.MinCommittedTerm == 3 && gc.nodes[p0].Replica(sid).IsOpen()
		})
		flushPrimary(t, gc, sid, p0)
		settle(t, gc, rec, sid, "term 3 barrier is committed on all nodes")
		require.NoError(t, gc.nodes[p0].Replica(sid).CheckPrimaryRead())
		require.False(t, eng0.IsFenced())

		// 6. Unblock the paused Term-1 read: must reject with NotPrimaryError
		// carrying Term=3 and zero stale payload.
		unblockRead()
		res := <-readCh
		require.NoError(t, res.err)
		sec, wireErr := cluster.DecodeLoadSectionsResp(res.body)
		require.ErrorIs(t, wireErr, cluster.ErrNotPrimary)
		var npe *cluster.NotPrimaryError
		require.ErrorAs(t, wireErr, &npe)
		require.Equal(t, uint64(3), npe.Term)
		require.Contains(t, npe.Reason, "read term changed from 1 to 3")
		require.Equal(t, record.RecordSections{}, sec)

		// 7. Verify the entire Term 1 -> Term 2 -> Term 3 trace conforms to
		// spec/StateStoreProtocol.tla via everystate conform.
		checkTrace(t, rec, "read_term_aba", 12)
	})
}
