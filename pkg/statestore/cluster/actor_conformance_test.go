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

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// flagActorConformChaos is the number of chaos seeds whose event loop traces
// TestActorConformChaos checks with everystate conform.  0 skips the test.
var flagActorConformChaos = flag.Int("statestore.actor.conform.chaos", 0, "run this many chaos seeds and check the event loop trace of every replica against spec/ReplicaActor.tla with everystate conform")

// actorConformHidden is the number of task and catchup steps that everystate
// may insert before each observation.
const actorConformHidden = 6

// actorConformLimit stops everystate when more spec states than this match a
// trace prefix.
const actorConformLimit = 1_000_000

// actorTrace is the Actor trace of one Replica value.
type actorTrace struct {
	key     string
	nodeID  string
	shardID uint32
	events  []cluster.TraceEvent
	// stopAt is the number of events when Replica.Stop returned, or -1.
	stopAt int
}

// actorTraceRecorder keeps the Actor trace events of every replica.  the
// TraceSink can run on any goroutine.
type actorTraceRecorder struct {
	mu     sync.Mutex
	traces map[string]*actorTrace
	order  []string
}

func newActorTraceRecorder() *actorTraceRecorder {
	return &actorTraceRecorder{traces: map[string]*actorTrace{}}
}

func (r *actorTraceRecorder) sink(ev cluster.TraceEvent) {
	if !strings.HasPrefix(ev.Action, "Actor.") {
		return
	}
	// the event keeps the Replica reachable, so no later Replica of the test
	// gets the same address and the same key.
	key := fmt.Sprintf("%p", ev.State["replica"])
	r.mu.Lock()
	defer r.mu.Unlock()
	tr := r.traces[key]
	if tr == nil {
		nodeID, _ := ev.State["node_id"].(string)
		shardID, _ := ev.State["shard_id"].(uint32)
		tr = &actorTrace{
			key:     key,
			nodeID:  nodeID,
			shardID: shardID,
			stopAt:  -1,
		}
		r.traces[key] = tr
		r.order = append(r.order, key)
	}
	tr.events = append(tr.events, ev)
}

// markStopped records that Replica.Stop of rep returned.
func (r *actorTraceRecorder) markStopped(rep *cluster.Replica) {
	key := fmt.Sprintf("%p", rep)
	r.mu.Lock()
	defer r.mu.Unlock()
	if tr := r.traces[key]; tr != nil && tr.stopAt < 0 {
		tr.stopAt = len(tr.events)
	}
}

// markNodeStopped records that Replica.Stop returned for every replica of
// nodeID.  Node.Close stops each replica of the node.
func (r *actorTraceRecorder) markNodeStopped(nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tr := range r.traces {
		if tr.nodeID == nodeID && tr.stopAt < 0 {
			tr.stopAt = len(tr.events)
		}
	}
}

// all returns a copy of every trace in the order of the first event.
func (r *actorTraceRecorder) all() []actorTrace {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]actorTrace, 0, len(r.order))
	for _, key := range r.order {
		tr := *r.traces[key]
		tr.events = slices.Clone(tr.events)
		out = append(out, tr)
	}
	return out
}

func (r *actorTraceRecorder) of(rep *cluster.Replica) actorTrace {
	key := fmt.Sprintf("%p", rep)
	for _, tr := range r.all() {
		if tr.key == key {
			return tr
		}
	}
	return actorTrace{key: key, stopAt: -1}
}

type actorRow struct {
	term uint64
	p    string
}

func actorTableOf(st map[string]any, key string) (uint64, map[string]any) {
	m, _ := st[key].(map[string]any)
	if len(m) == 0 {
		return 0, nil
	}
	v, _ := m["version"].(uint64)
	return v, m
}

// checkActorTraceTasks checks the task events.  every task goroutine runs
// for an opID that owned the task slot, and after Replica.Stop returned no
// task runs and no event comes.
func checkActorTraceTasks(t *testing.T, tr actorTrace) {
	t.Helper()
	slotOps := map[uint64]bool{}
	for _, ev := range tr.events {
		if ev.Action == "Actor.Dispatch" {
			op, _ := ev.State["task_op_id"].(uint64)
			slotOps[op] = true
		}
	}
	open := map[string]int{}
	for i, ev := range tr.events {
		if tr.stopAt >= 0 && i >= tr.stopAt {
			t.Fatalf("replica %s/%d: event %d (%s %v) came after Replica.Stop returned", tr.nodeID, tr.shardID, i, ev.Action, ev.Params)
		}
		if ev.Action != "Actor.TaskStart" && ev.Action != "Actor.TaskEnd" {
			continue
		}
		kind, _ := ev.Params[0].(string)
		op, _ := ev.Params[1].(uint64)
		id := fmt.Sprintf("%s#%d", kind, op)
		if ev.Action == "Actor.TaskStart" {
			if kind != "catchup" {
				require.Truef(t, slotOps[op], "replica %s/%d: task %s ran without the task slot", tr.nodeID, tr.shardID, id)
			}
			open[id]++
			continue
		}
		open[id]--
	}
	if tr.stopAt >= 0 {
		for id, n := range open {
			require.Zerof(t, n, "replica %s/%d: task %s still ran when Replica.Stop returned", tr.nodeID, tr.shardID, id)
		}
	}
}

// actorConformFiles turns the Actor.Dispatch events of tr into the module
// ActorSchedule and the observations for everystate conform.
func actorConformFiles(tr actorTrace) (string, []string, int) {
	rows := map[uint64]actorRow{}
	addRow := func(st map[string]any, key string) {
		v, m := actorTableOf(st, key)
		if m == nil {
			return
		}
		term, _ := m["term"].(uint64)
		primary, _ := m["primary"].(string)
		primaryBoot, _ := m["boot"].(string)
		member, _ := m["member"].(bool)
		boot, _ := st["boot_id"].(string)
		p := "other"
		switch {
		case !member:
			p = "gone"
		case primary == tr.nodeID && primaryBoot != "" && boot != "" && primaryBoot != boot:
			p = "stale"
		case primary == tr.nodeID:
			p = "me"
		}
		rows[v] = actorRow{term: term, p: p}
	}
	var dispatches []cluster.TraceEvent
	for _, ev := range tr.events {
		if ev.Action != "Actor.Dispatch" {
			continue
		}
		dispatches = append(dispatches, ev)
		for _, key := range []string{"table", "pending_table", "event_table"} {
			addRow(ev.State, key)
		}
	}
	versions := make([]uint64, 0, len(rows))
	for v := range rows {
		versions = append(versions, v)
	}
	slices.Sort(versions)
	dense := make(map[uint64]int, len(versions))
	rowText := make([]string, len(versions))
	for i, v := range versions {
		dense[v] = i + 1
		rowText[i] = fmt.Sprintf("[t |-> %d, p |-> %q]", rows[v].term, rows[v].p)
	}
	denseOf := func(st map[string]any, key string) int {
		v, m := actorTableOf(st, key)
		if m == nil {
			return 0
		}
		return dense[v]
	}

	sState := func(st map[string]any) map[string]any {
		taskOp, _ := st["task_op_id"].(uint64)
		term, _ := st["term"].(uint64)
		act, _ := st["active_op_id"].(uint64)
		return map[string]any{
			"mode":     st["mode"],
			"prom":     st["promoting"],
			"planned":  st["planned_transfer"],
			"term":     term,
			"tver":     denseOf(st, "table"),
			"act":      act,
			"slot":     taskOp,
			"pend":     denseOf(st, "pending_table"),
			"ptrunc":   st["pending_truncate"],
			"cat":      st["catchup"],
			"deposing": st["depose_wait"],
			"retry":    st["confirm_retry"],
			"...":      0,
		}
	}
	repState := func(st map[string]any) string {
		if has, _ := st["has_replicator"].(bool); has {
			return "loop"
		}
		return "none"
	}

	var obs []string
	first, _ := json.Marshal(map[string]any{
		"state": map[string]any{
			"s": map[string]any{
				"mode":     "init",
				"prom":     false,
				"planned":  false,
				"term":     0,
				"tver":     0,
				"act":      0,
				"slot":     0,
				"pend":     0,
				"ptrunc":   false,
				"cat":      false,
				"deposing": false,
				"retry":    false,
				"...":      0,
			},
			"rep": "none",
		},
	})
	obs = append(obs, string(first))

	events := make([]string, 0, len(dispatches))
	for _, ev := range dispatches {
		name, _ := ev.Params[0].(string)
		op, _ := ev.Params[1].(uint64)
		term, _ := ev.Params[3].(uint64)
		ok, _ := ev.Params[4].(bool)
		renews, _ := ev.Params[5].(bool)
		var x, v, tv uint64
		okNum := uint64(0)
		if ok {
			okNum = 1
		}
		switch name {
		case "evApplyTable", "evRevokeIfDeposed", "evAdoptCommittedTable":
			x = uint64(denseOf(ev.State, "event_table"))
		case "evHigherTermDepose":
			x = term
		case "evReportAck":
			// the handler renewed, so the report came after the last lease
			// floor.  the trace does not know fl, so v is above any fl.
			if renews {
				x, v = term, 1_000_000_000
			}
		case "evStop":
			x = 1
		case "evCatchupFinish":
			x, v = term, okNum
		case "evTruncateDone":
			x, v = op, okNum
		case "evPromoteComplete":
			x, v, tv = op, term, uint64(denseOf(ev.State, "event_table"))
		case "evPromoteHandoff":
			x, v = op, okNum
		case "evPromoteReplicatorReady", "evPromoteFailed",
			"evTransferPreFenceAbort", "evTransferEnterFollower":
			x, v = op, term
		case "evTransferCommitted":
			x, v = op, uint64(denseOf(ev.State, "event_table"))
		case "evTransferRejected":
			x = op
			// the loop reads the newest table.  a restore leaves it in r.table.
			if prom, _ := ev.State["promoting"].(bool); prom {
				v = uint64(denseOf(ev.State, "table"))
			}
		case "evTransferDone":
			x = op
		}
		events = append(events, fmt.Sprintf("[ty |-> %q, x |-> %d, v |-> %d, ab |-> FALSE, tv |-> %d]", name, x, v, tv))
		line, _ := json.Marshal(map[string]any{
			"action": "Dispatch",
			"state": map[string]any{
				"s":   sState(ev.State),
				"rep": repState(ev.State),
			},
		})
		obs = append(obs, string(line))
	}
	module := "---- MODULE ActorSchedule ----\n" +
		"Events == <<" + strings.Join(events, ",\n  ") + ">>\n" +
		"Rows == <<" + strings.Join(rowText, ",\n  ") + ">>\n" +
		"====\n"
	return module, obs, len(dispatches)
}

func actorSpecDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "spec")
}

func actorEverystate(t *testing.T) string {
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

// checkActorConform checks tr with everystate conform against
// spec/ReplicaActorTrace.tla.  it returns the number of handled events.
func checkActorConform(t *testing.T, everystateBin string, tr actorTrace) int {
	t.Helper()
	checkActorTraceTasks(t, tr)
	module, obs, n := actorConformFiles(tr)
	src := actorSpecDir(t)
	dir := t.TempDir()
	for _, name := range []string{"ReplicaActor.tla", "ReplicaActorTrace.tla", "ReplicaActor_Conformance.cfg"} {
		b, err := os.ReadFile(filepath.Join(src, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), b, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ActorSchedule.tla"), []byte(module), 0o600))
	tracePath := filepath.Join(dir, "actor.jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(strings.Join(obs, "\n")+"\n"), 0o600))
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", fmt.Sprint(actorConformHidden),
		"-limit", fmt.Sprint(actorConformLimit),
		"-trace", tracePath,
		"-config", filepath.Join(dir, "ReplicaActor_Conformance.cfg"),
		filepath.Join(dir, "ReplicaActorTrace.tla"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("replica %s/%d: everystate conform failed (%v):\n%s\nActorSchedule.tla:\n%s",
			tr.nodeID, tr.shardID, err, string(out), module)
	}
	t.Logf("replica %s/%d: %d events conform: %s", tr.nodeID, tr.shardID, n, strings.TrimSpace(string(out)))
	if os.Getenv("STATESTORE_ACTOR_TRACE_DUMP") != "" {
		t.Logf("replica %s/%d trace:\n%s\n%s", tr.nodeID, tr.shardID, module, strings.Join(obs, "\n"))
	}
	return n
}

type actorNode struct {
	addr     string
	walCoord *wal.NodeWALCoordinator
	eng      *engine.Engine
	replica  *cluster.Replica
}

func (n *actorNode) close() {
	n.replica.Stop()
	_ = n.eng.Close()
	_ = n.walCoord.Close()
}

// newActorNode builds one replica of shard 1 as newTestReplicaNode does, with
// the trace sink of rec.
func newActorNode(
	t *testing.T,
	nodeID, bootID string,
	seed uint64,
	clk sys.Clock,
	coord cluster.Coordinator,
	mt *cluster.MemTransport,
	rec *actorTraceRecorder,
	propose func(ctx context.Context, cmd cluster.Command) (*cluster.Table, error),
) *actorNode {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)),
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
	)
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := cluster.NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1024),
		engine.WithAuxMaxEntries(2048),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(seed+100)), cold.WithSyncIO(true)),
		engine.WithAuxSpillStore(sim.NewSimFS(sim.NewRand(seed+200))),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
		engine.WithClaimTTL(24*time.Hour),
	)
	require.NoError(t, err)
	addr := nodeID + ":9000"
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            nodeID,
		BootID:            bootID,
		SelfAddr:          addr,
		Clock:             clk,
		WALCoord:          walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(addr),
		Engine:            eng,
		DeferredReclaimer: reclaimer,
		AckTimeout:        150 * time.Millisecond,
		ProposeFunc:       propose,
		TraceSink:         rec.sink,
	})
	require.NoError(t, err)
	mt.Register(addr, rep.HandleRPC)
	return &actorNode{
		addr:     addr,
		walCoord: walCoord,
		eng:      eng,
		replica:  rep,
	}
}

// actorTwoNodes builds n1 and n2 for shard 1, applies the first table with
// primary on prim, and waits until prim is the open primary.
func actorTwoNodes(
	t *testing.T,
	clk *sim.SimClock,
	coord *cluster.MemCoordinator,
	mt *cluster.MemTransport,
	rec *actorTraceRecorder,
	seed uint64,
	prim string,
	propose1 func(ctx context.Context, cmd cluster.Command) (*cluster.Table, error),
) (*actorNode, *actorNode, *cluster.Table) {
	t.Helper()
	ctx := context.Background()
	n1 := newActorNode(t, "n1", "b1", seed, clk, coord, mt, rec, propose1)
	n2 := newActorNode(t, "n2", "b2", seed+1, clk, coord, mt, rec, nil)
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	if sr, _ := tbl.Shard(1); sr.Primary != prim {
		boot := map[string]string{"n1": "b1", "n2": "b2"}[prim]
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          prim,
			CandidateBootID: boot,
			NewInSync:       []string{"n1", "n2"},
			Force:           true,
		})
		require.NoError(t, err)
	}
	return n1, n2, tbl
}

func actorOpen(t *testing.T, clk *sim.SimClock, n *actorNode) {
	t.Helper()
	waitWallClock(t, "the primary opens", func() bool {
		clk.Advance(5 * time.Millisecond)
		grantLease(n.replica, clk, 30*time.Second)
		return n.replica.Mode() == cluster.ModePrimary && n.replica.IsOpen()
	})
}

// actorStopAll stops every node, marks the stops and checks the trace of
// every replica.
func actorStopAll(t *testing.T, rec *actorTraceRecorder, nodes ...*actorNode) {
	t.Helper()
	bin := actorEverystate(t)
	for _, n := range nodes {
		n.close()
		rec.markStopped(n.replica)
	}
	for _, n := range nodes {
		checkActorConform(t, bin, rec.of(n.replica))
	}
}

// a higher-term batch deposes a replica whose promotion task still runs.  the
// deposition sets deposeWaitCh, and the follower path stays shut until the
// cancelled task posts its result.
func TestActorConformDepositionDuringPromotion(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_100_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	releaseTask := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseTask()
	n1 := newActorNode(t, "n1", "b1", 9701, clk, coord, mt, rec, func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
		if cmd.Type == cluster.CmdConfirmTermBarrier {
			enterOnce.Do(func() { close(entered) })
			<-pctx.Done()
			<-release
			return nil, pctx.Err()
		}
		return coord.Propose(pctx, cmd)
	})
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        []cluster.NodeRow{{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"}},
		RF:           1,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	applyDone := make(chan struct{})
	go func() {
		defer close(applyDone)
		_ = n1.replica.ApplyTable(ctx, tbl)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the promotion did not reach its confirm")
	}
	sr, _ := tbl.Shard(1)
	batch := cluster.EncodeReplBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   sr.Epoch + 1,
		Term:    sr.Term + 1,
		Records: []wal.Record{{ShardID: 1, Term: sr.Term + 1, LSN: 2, Type: wal.RecTermBarrier}},
	})
	deposeDone := make(chan struct{})
	go func() {
		defer close(deposeDone)
		_, _, _ = n1.replica.HandleRPC(ctx, cluster.MsgReplBatch, batch)
	}()
	waitWallClock(t, "the higher-term batch deposes the replica", func() bool {
		return n1.replica.Mode() == cluster.ModeFollower
	})
	releaseTask()
	<-applyDone
	<-deposeDone
	actorStopAll(t, rec, n1)
}

// a truncate request from a batch that passed the HandleRPC mode check
// reaches the follower while a catchup runs.  the loop refuses it, because
// the catchup owns the task slot.
func TestActorConformCatchupAndTruncate(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()
	n1, n2, tbl := actorTwoNodes(t, clk, coord, mt, rec, 9711, "n1", nil)
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	actorOpen(t, clk, n1)
	for i := uint64(1); i <= 3; i++ {
		_, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(97_100+i), fmt.Sprintf("c-%d", i)))
		require.NoError(t, err)
	}
	committed := n1.eng.CommittedLSN()
	waitWallClock(t, "n2 applies the writes", func() bool { return n2.eng.AppliedLSN() >= committed })

	var dropRepl, blockStart atomic.Bool
	dropRepl.Store(true)
	startEntered := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseStart := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStart()
	mt.SetDropHook(func(from, _ string, msgID uint8, _ []byte, _ bool) error {
		if dropRepl.Load() && msgID == cluster.MsgReplBatch {
			return errors.New("dropped")
		}
		if blockStart.Load() && msgID == cluster.MsgCatchupStartReq && from == n1.addr {
			startOnce.Do(func() { close(startEntered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_, _ = extCreate(wctx, n1.eng, makeClusterCreateState(makeClusterRunID(97_200), "uncommitted"))
	cancel()
	var anchor wal.Record
	require.NoError(t, n1.walCoord.WAL().ReplayShardRange(1, committed, committed, func(rec wal.Record) error {
		anchor = rec
		return nil
	}))

	sr, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n2",
		CandidateBootID: "b2",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n2"},
	})
	require.NoError(t, err)
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl2))
	actorOpen(t, clk, n2)
	sr2, _ := coord.Table().Shard(1)

	blockStart.Store(true)
	catchErr := make(chan error, 1)
	go func() { catchErr <- n1.replica.RunCatchup(ctx, n2.addr, sim.NewSimFS(sim.NewRand(9713))) }()
	select {
	case <-startEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the catchup did not send its start request")
	}
	ack := n1.replica.Follower().HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              sr2.Epoch,
		Term:               sr2.Term,
		LeaderCommittedLSN: committed,
		TruncateToLSN:      anchor.LSN,
		TruncateToTerm:     anchor.Term,
		TruncateToHash:     anchor.PrefixHash,
	})
	require.False(t, ack.OK)
	releaseStart()
	blockStart.Store(false)
	dropRepl.Store(false)
	waitWallClock(t, "the catchup ends", func() bool {
		clk.Advance(time.Millisecond)
		select {
		case err := <-catchErr:
			require.NoError(t, err)
			return true
		default:
			return false
		}
	})
	actorStopAll(t, rec, n1, n2)
}

// RevokeIfDeposedBy with the table that elects this node at a later term
// keeps that table in the task slot.  a later revoke with an older table
// changes nothing.
func TestActorConformStaleRevoke(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_300_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var firstTerm atomic.Uint64
	n1, n2, tbl := actorTwoNodes(t, clk, coord, mt, rec, 9721, "n1", func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
		if cmd.Type == cluster.CmdConfirmTermBarrier && cmd.Term == firstTerm.Load() {
			enterOnce.Do(func() { close(entered) })
			<-release
			return nil, cluster.ErrTermStale
		}
		return coord.Propose(pctx, cmd)
	})
	row, _ := tbl.Shard(1)
	firstTerm.Store(row.Term)
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	first := make(chan error, 1)
	go func() { first <- n1.replica.ApplyTable(ctx, tbl) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first promotion did not reach its confirm")
	}
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		NodeID:          "n1",
		CandidateBootID: "b1",
		CandidateTerm:   row.Term,
		NewInSync:       []string{"n1", "n2"},
	})
	require.NoError(t, err)
	second := make(chan error, 1)
	go func() { second <- n1.replica.ApplyTable(ctx, tbl2) }()
	require.ErrorIs(t, <-first, cluster.ErrTermStale)
	require.True(t, n1.replica.RevokeIfDeposedBy(tbl2))
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, <-second)
	actorOpen(t, clk, n1)
	require.False(t, n1.replica.RevokeIfDeposedBy(tbl), "an older table deposed the primary")
	require.Equal(t, cluster.ModePrimary, n1.replica.Mode())
	actorStopAll(t, rec, n1, n2)
}

// callers stop waiting before the reply.  the loop still finishes each
// transition, and a catchup whose caller left still frees the task slot.
func TestActorConformAbandonedCaller(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_400_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()
	n1, n2, tbl := actorTwoNodes(t, clk, coord, mt, rec, 9731, "n2", nil)
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	actorOpen(t, clk, n2)

	startEntered := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	releaseStart := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseStart()
	mt.SetDropHook(func(from, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupStartReq && from == n1.addr {
			startOnce.Do(func() { close(startEntered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	cctx, cancelCatchup := context.WithCancel(ctx)
	catchErr := make(chan error, 1)
	go func() { catchErr <- n1.replica.RunCatchup(cctx, n2.addr, sim.NewSimFS(sim.NewRand(9733))) }()
	select {
	case <-startEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the catchup did not send its start request")
	}
	cancelCatchup()
	releaseStart()
	select {
	case err := <-catchErr:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled catchup did not return")
	}

	// elect n1.  the ApplyTable callers on both nodes leave before the reply.
	sr, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n1",
		CandidateBootID: "b1",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n1", "n2"},
	})
	require.NoError(t, err)
	for _, n := range []*actorNode{n2, n1} {
		actx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = n.replica.ApplyTable(actx, tbl2)
		}()
		cancel()
		<-done
	}
	// a second caller of each node waits for the reply.
	for _, n := range []*actorNode{n2, n1} {
		applied := make(chan struct{})
		go func() {
			defer close(applied)
			_ = n.replica.ApplyTable(ctx, tbl2)
		}()
		waitWallClock(t, "ApplyTable returns", func() bool {
			clk.Advance(20 * time.Millisecond)
			select {
			case <-applied:
				return true
			default:
				return false
			}
		})
	}
	waitWallClock(t, "n2 is a follower and n1 promotes", func() bool {
		clk.Advance(20 * time.Millisecond)
		grantLease(n1.replica, clk, 30*time.Second)
		return n2.replica.Mode() == cluster.ModeFollower && n2.replica.Replicator() == nil &&
			n1.replica.Mode() == cluster.ModePrimary
	})
	actorStopAll(t, rec, n1, n2)
}

// two callers stop the primary.  the second Stop returns only after the
// first, and no task runs and no event comes after that.
func TestActorConformDoubleStop(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_500_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()
	n1, n2, tbl := actorTwoNodes(t, clk, coord, mt, rec, 9741, "n1", nil)
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	actorOpen(t, clk, n1)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	releaseBatch := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBatch()
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgReplBatch && to == n2.addr {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
		return nil
	})
	defer mt.SetDropHook(nil)
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _ = extCreate(wctx, n1.eng, makeClusterCreateState(makeClusterRunID(97_400), "stop")) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no batch reached the follower")
	}
	stops := make(chan struct{}, 2)
	for range 2 {
		go func() {
			n1.replica.Stop()
			stops <- struct{}{}
		}()
	}
	waitWallClock(t, "the event loop stops", func() bool { return n1.replica.Mode() == cluster.ModeStopped })
	releaseBatch()
	<-stops
	<-stops
	rec.markStopped(n1.replica)
	actorStopAll(t, rec, n1, n2)
}

// a planned transfer moves the primary from n1 to n2.
func TestActorConformTransfer(t *testing.T) {
	actorEverystate(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_600_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	rec := newActorTraceRecorder()
	n1, n2, tbl := actorTwoNodes(t, clk, coord, mt, rec, 9751, "n1", nil)
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl))
	actorOpen(t, clk, n1)
	_, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(97_500), "xfer"))
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- n1.replica.ExecuteTransferPrimary(ctx, "n2", n1.replica.CurrentTerm()) }()
	var xferErr error
	waitWallClock(t, "the transfer ends", func() bool {
		clk.Advance(2 * time.Millisecond)
		select {
		case xferErr = <-done:
			return true
		default:
			return false
		}
	})
	require.NoError(t, xferErr)
	require.NoError(t, n2.replica.ApplyTable(ctx, coord.Table()))
	actorOpen(t, clk, n2)
	actorStopAll(t, rec, n1, n2)
}

// TestActorConformChaos runs chaos seeds on a 3-node cluster and checks the
// event loop trace of every replica with everystate conform.  it runs only
// with -statestore.actor.conform.chaos=N.
func TestActorConformChaos(t *testing.T) {
	seeds := *flagActorConformChaos
	if seeds <= 0 {
		t.Skip("set -statestore.actor.conform.chaos=N to run N seeds")
	}
	bin := actorEverystate(t)
	for seedIdx := range seeds {
		seed := uint64(seedIdx + 1)
		t.Run(fmt.Sprintf("seed_%04d", seed), func(t *testing.T) {
			start := time.Now()
			rec := newActorTraceRecorder()
			runActorChaosSeed(t, seed, rec)
			events := 0
			for _, tr := range rec.all() {
				events += checkActorConform(t, bin, tr)
			}
			t.Logf("seed %d: %d replicas, %d events, %s", seed, len(rec.all()), events, time.Since(start))
		})
	}
}

func runActorChaosSeed(t *testing.T, seed uint64, rec *actorTraceRecorder) {
	t.Helper()
	ctx := context.Background()
	rng := sim.NewRand(seed*104_729 + 7)
	gc := newGateCluster(t, gateClusterOpts{
		baseMS:         1_770_000_000_000 + int64(seed)*100_000,
		nodes:          []gateNodeSpec{{ID: "n1", AZ: "az-a"}, {ID: "n2", AZ: "az-b"}, {ID: "n3", AZ: "az-c"}},
		rf:             3,
		numRunShards:   1,
		numIdemShards:  1,
		reportInterval: 300 * time.Millisecond,
		traceSink:      rec.sink,
		engineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(4 << 20),
			engine.WithMaxRuns(256),
			engine.WithAuxMaxEntries(512),
		},
	})
	gc.waitAllShardsOpen(30 * time.Second)
	shardID := gc.coord.Table().RunShardIDs[0]
	boots := map[string]int{}
	settle := func(d time.Duration) {
		for range int(d / (20 * time.Millisecond)) {
			gc.advanceClock(20 * time.Millisecond)
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
	}
	withClock := func(fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		deadline := time.Now().Add(20 * time.Second)
		for {
			select {
			case <-done:
				return
			default:
			}
			require.False(t, time.Now().After(deadline), "a chaos step did not end")
			gc.advanceClock(2 * time.Millisecond)
			time.Sleep(100 * time.Microsecond)
		}
	}
	var seq uint64
	for range 12 {
		sr, _ := gc.coord.Table().Shard(shardID)
		switch rng.IntN(4) {
		case 0:
			for range 3 {
				seq++
				id := gateRunID(uint64(gc.clk.NowMS()), seq)
				withClock(func() {
					opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					_, _ = extCreate(opCtx, gc.client, gateCreateState(id, fmt.Sprintf("actor-%d-%d", seed, seq), 64))
				})
			}
		case 1:
			var targets []string
			for _, id := range sr.InSync {
				if id != sr.Primary {
					targets = append(targets, id)
				}
			}
			if sr.Primary != "" && gc.nodes[sr.Primary] != nil && len(targets) > 0 {
				to := targets[rng.IntN(len(targets))]
				withClock(func() {
					opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					_ = gc.sendTransferPrimary(opCtx, sr.Primary, shardID, to, sr.Term)
				})
			}
		case 2:
			id := gc.nodeOrder[rng.IntN(len(gc.nodeOrder))]
			if gc.nodes[id] != nil {
				gc.crashNode(id, sim.PowerLossDropAll)
				rec.markNodeStopped(id)
				settle(time.Duration(200+rng.IntN(1500)) * time.Millisecond)
				boots[id]++
				gc.restartNode(id, fmt.Sprintf("%s-boot-%d", id, boots[id]+1))
			}
		default:
			settle(time.Duration(100+rng.IntN(2000)) * time.Millisecond)
		}
		settle(400 * time.Millisecond)
	}
	gc.close()
	for _, id := range gc.nodeOrder {
		rec.markNodeStopped(id)
	}
}
