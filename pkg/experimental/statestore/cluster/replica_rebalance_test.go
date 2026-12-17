package cluster_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

type replicaMoveRecord struct {
	at      time.Duration
	shardID uint32
	kind    cluster.ShardKind
	from    string
	to      string
}

type replicaRebalanceHarness struct {
	t            *testing.T
	ctx          context.Context
	clk          *fakeClock
	coord        *cluster.MemCoordinator
	nodes        []cluster.NodeRow
	bootByID     map[string]string
	addedNodes   map[uint32]string // shardID -> newly added replica awaiting catch-up
	movesStarted []replicaMoveRecord
	movesDone    []replicaMoveRecord
	shrinkCalls  int
	transfers    int
}

func newReplicaRebalanceHarness(
	t *testing.T,
	nodes []cluster.NodeRow,
	rf int,
	numRun, numIdem, numKV int,
) *replicaRebalanceHarness {
	t.Helper()
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	bootByID := make(map[string]string, len(nodes))
	for _, n := range nodes {
		bootByID[n.ID] = n.BootID
	}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		RF:            rf,
		NumRunShards:  numRun,
		NumIdemShards: numIdem,
		NumKVShards:   numKV,
		Nodes:         nodes,
	})
	require.NoError(t, err)

	// Confirm initial term barriers so all shards start fully healthy.
	tbl := coord.Table()
	for sid, sh := range tbl.Shards {
		_, cErr := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, cErr)
	}

	return &replicaRebalanceHarness{
		t:          t,
		ctx:        ctx,
		clk:        clk,
		coord:      coord,
		nodes:      slices.Clone(nodes),
		bootByID:   bootByID,
		addedNodes: map[uint32]string{},
	}
}

func (h *replicaRebalanceHarness) joinNode(n cluster.NodeRow) {
	h.t.Helper()
	_, err := h.coord.Propose(h.ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: n,
	})
	require.NoError(h.t, err)
	h.nodes = append(h.nodes, n)
	h.bootByID[n.ID] = n.BootID
}

func (h *replicaRebalanceHarness) newController(cfg cluster.ControllerConfig) *cluster.Controller {
	if cfg.Clock == nil {
		cfg.Clock = h.clk
	}
	if cfg.PrimaryShrinkFunc == nil {
		cfg.PrimaryShrinkFunc = func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			sh, ok := h.coord.Table().Shard(shardID)
			if !ok {
				return cluster.ErrShardNotFound
			}
			_, err := h.coord.Propose(callCtx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: primaryNodeID,
				ProposerBootID: sh.PrimaryBootID,
				NodeID:         targetNodeID,
			})
			if err == nil {
				h.shrinkCalls++
			}
			return err
		}
	}
	if cfg.TransferPrimaryFunc == nil {
		cfg.TransferPrimaryFunc = makeConfirmingTransferFunc(h.coord, h.bootByID, func(_ string, _ uint32, _ string) {
			h.transfers++
		})
	}
	return cluster.NewController(h.coord, cfg)
}

func (h *replicaRebalanceHarness) reportNodes(skipNodeIDs ...string) {
	h.t.Helper()
	tbl := h.coord.Table()
	for _, n := range h.nodes {
		if slices.Contains(skipNodeIDs, n.ID) {
			continue
		}
		sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
		for sid, sh := range tbl.Shards {
			if !slices.Contains(sh.Replicas, n.ID) {
				continue
			}
			role := "follower"
			open := false
			if sh.Primary == n.ID {
				role = "primary"
				open = true
			}
			needsCatchup := !slices.Contains(sh.InSync, n.ID)
			sr[sid] = cluster.ShardReport{
				ShardID:         sid,
				Term:            sh.Term,
				LastTerm:        sh.Term,
				Role:            role,
				Open:            open,
				NeedsCatchup:    needsCatchup,
				DurableLSN:      100,
				CommittedLSN:    100,
				AppliedLSN:      100,
				LocalApplyP99US: 400,
				DiskReadP99US:   400,
			}
		}
		_, err := h.coord.Report(h.ctx, cluster.NodeReport{
			NodeID: n.ID,
			BootID: h.bootByID[n.ID],
			Shards: sr,
		})
		require.NoError(h.t, err)
	}
}

// catchUpNewReplicas simulates newly added RF+1 replicas completing snapshot
// catch-up and joining InSync via CmdBeginExpand + CmdExpandInSync.
func (h *replicaRebalanceHarness) catchUpNewReplicas() {
	h.t.Helper()
	tbl := h.coord.Table()
	for sid, sh := range tbl.Shards {
		if len(sh.Replicas) <= tbl.RF {
			delete(h.addedNodes, sid)
			continue
		}
		target := h.addedNodes[sid]
		if target == "" || !slices.Contains(sh.Replicas, target) || slices.Contains(sh.InSync, target) {
			continue
		}
		_, err := h.coord.Propose(h.ctx, cluster.Command{
			Type:            cluster.CmdBeginExpand,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			NodeID:          target,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			CandidateBootID: h.bootByID[target],
		})
		require.NoError(h.t, err)
		sh, _ = h.coord.Table().Shard(sid)
		_, err = h.coord.Propose(h.ctx, cluster.Command{
			Type:            cluster.CmdExpandInSync,
			ShardID:         sid,
			ExpectedEpoch:   sh.Epoch,
			ExpectedTerm:    sh.Term,
			NodeID:          target,
			ProposerNodeID:  sh.Primary,
			ProposerBootID:  sh.PrimaryBootID,
			CandidateBootID: h.bootByID[target],
		})
		require.NoError(h.t, err)
	}
}

// stepWithTracking runs one Controller.Step and records any newly added or
// removed replicas while asserting zero RF dip across all shards.
func (h *replicaRebalanceHarness) stepWithTracking(ctrl *cluster.Controller) {
	h.t.Helper()
	before := h.coord.Table()
	require.NoError(h.t, ctrl.Step(h.ctx))
	after := h.coord.Table()

	for sid, afterSh := range after.Shards {
		require.GreaterOrEqual(h.t, len(afterSh.InSync), after.RF,
			"shard %d dipped below RF=%d (InSync=%v)", sid, after.RF, afterSh.InSync)
		require.LessOrEqual(h.t, len(afterSh.Replicas), after.RF+1,
			"shard %d exceeded RF+1 replicas (%v)", sid, afterSh.Replicas)

		beforeSh := before.Shards[sid]
		for _, rid := range afterSh.Replicas {
			if !slices.Contains(beforeSh.Replicas, rid) {
				h.addedNodes[sid] = rid
				h.movesStarted = append(h.movesStarted, replicaMoveRecord{
					at:      h.clk.MonoNow(),
					shardID: sid,
					kind:    afterSh.Kind,
					to:      rid,
				})
			}
		}
		for _, rid := range beforeSh.Replicas {
			if !slices.Contains(afterSh.Replicas, rid) {
				to := h.addedNodes[sid]
				delete(h.addedNodes, sid)
				h.movesDone = append(h.movesDone, replicaMoveRecord{
					at:      h.clk.MonoNow(),
					shardID: sid,
					kind:    afterSh.Kind,
					from:    rid,
					to:      to,
				})
			}
		}
	}
}

func replicaCountsByKind(tbl *cluster.Table, kind cluster.ShardKind) map[string]int {
	counts := map[string]int{}
	for id, n := range tbl.Nodes {
		if !n.Removed && n.ShardKinds.Accepts(kind) {
			counts[id] = 0
		}
	}
	for _, sh := range tbl.Shards {
		if sh.Kind != kind {
			continue
		}
		for _, rid := range sh.Replicas {
			counts[rid]++
		}
	}
	return counts
}

func primaryCountsByKind(tbl *cluster.Table, kind cluster.ShardKind) map[string]int {
	counts := map[string]int{}
	for id, n := range tbl.Nodes {
		if !n.Removed && n.ShardKinds.Accepts(kind) {
			counts[id] = 0
		}
	}
	for _, sh := range tbl.Shards {
		if sh.Kind != kind {
			continue
		}
		counts[sh.Primary]++
	}
	return counts
}

func shardDistinctAZs(tbl *cluster.Table, sh cluster.ShardRow) int {
	seen := map[string]struct{}{}
	for _, rid := range sh.Replicas {
		if n, ok := tbl.Nodes[rid]; ok && n.AZ != "" {
			seen[n.AZ] = struct{}{}
		}
	}
	return len(seen)
}

func TestReplicaRebalanceScaleOutRunIdemKV(t *testing.T) {
	initialNodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9101", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9102", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9103", AZ: "az-c", BootID: "b3", Voter: true},
	}
	h := newReplicaRebalanceHarness(t, initialNodes, 3, 12, 12, 12)
	h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9104", AZ: "az-d", BootID: "b4", Voter: true})

	// Leave ReplicaRebalanceSettle, ReplicaRebalanceInterval, and
	// MaxConcurrentReplicaMoves unset to exercise production defaults.
	ctrl := h.newController(cluster.ControllerConfig{})

	// 1. Inside DefaultReplicaRebalanceSettle (15s): zero voluntary moves start.
	for range 15 {
		h.clk.Advance(time.Second)
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}
	require.Empty(t, h.movesStarted, "must not start voluntary replica moves before default 15s settle elapses")

	// 2. Drive reconciliation until both replicas and primaries converge across
	//    Run, Idem, and KV. Assert <= 1 in-flight move per kind and zero RF dip.
	for range 90 {
		h.clk.Advance(time.Second)
		h.catchUpNewReplicas()
		h.reportNodes()
		h.stepWithTracking(ctrl)

		tbl := h.coord.Table()
		inFlightByKind := map[cluster.ShardKind]int{}
		for _, sh := range tbl.Shards {
			if len(sh.Replicas) > tbl.RF {
				inFlightByKind[sh.Kind]++
			}
		}
		for kind, cnt := range inFlightByKind {
			require.LessOrEqual(t, cnt, cluster.DefaultMaxConcurrentReplicaMoves,
				"kind %s exceeded DefaultMaxConcurrentReplicaMoves", kind)
		}
	}

	tbl := h.coord.Table()
	expectedReplicas := map[string]int{"n1": 9, "n2": 9, "n3": 9, "n4": 9}
	expectedPrimaries := map[string]int{"n1": 3, "n2": 3, "n3": 3, "n4": 3}
	for _, kind := range []cluster.ShardKind{cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV} {
		require.Equal(t, expectedReplicas, replicaCountsByKind(tbl, kind), "replica counts for %s", kind)
		require.Equal(t, expectedPrimaries, primaryCountsByKind(tbl, kind), "primary counts for %s", kind)
	}

	for sid, sh := range tbl.Shards {
		require.Len(t, sh.Replicas, 3, "shard %d should return to RF=3", sid)
		require.Len(t, sh.InSync, 3, "shard %d should have full ISR", sid)
		require.Equal(t, 3, shardDistinctAZs(tbl, sh), "shard %d should span 3 distinct AZs across 4-AZ cluster", sid)
	}

	// Minimum theoretical moves: 9 per kind * 3 kinds = 27.
	require.Len(t, h.movesStarted, 27, "expected exact minimum 27 replica moves (9 per kind)")
	require.Len(t, h.movesDone, 27)

	// 3. Once balanced, further steps produce zero moves and zero transfers.
	movesBefore := len(h.movesStarted)
	transfersBefore := h.transfers
	for range 30 {
		h.clk.Advance(3 * time.Second)
		h.catchUpNewReplicas()
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}
	require.Equal(t, movesBefore, len(h.movesStarted), "balanced cluster must not start further replica moves")
	require.Equal(t, transfersBefore, h.transfers, "balanced cluster must not start further primary transfers")
}

func TestReplicaRebalanceAZPreference(t *testing.T) {
	t.Run("4 nodes across 3 AZs prefers 3-AZ preserving moves first and converges to 9/9/9/9", func(t *testing.T) {
		initialNodes := []cluster.NodeRow{
			{ID: "a1", Addr: "127.0.0.1:9201", AZ: "us-east-2a", BootID: "ba1", Voter: true},
			{ID: "b1", Addr: "127.0.0.1:9202", AZ: "us-east-2b", BootID: "bb1", Voter: true},
			{ID: "c1", Addr: "127.0.0.1:9203", AZ: "us-east-2c", BootID: "bc1", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, initialNodes, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "a2", Addr: "127.0.0.1:9204", AZ: "us-east-2a", BootID: "ba2", Voter: true})

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   2 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		for range 40 {
			h.clk.Advance(time.Second)
			h.catchUpNewReplicas()
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}

		require.Len(t, h.movesDone, 9, "expected exact minimum 9 moves from 12/12/12/0 to 9/9/9/9")
		// First 3 moves MUST all be a1 -> a2 (preserving 3 distinct AZs on every shard).
		for i := range 3 {
			require.Equal(t, "a1", h.movesDone[i].from, "move %d must drain a1 (same AZ as a2) before degrading any 3-AZ shard", i+1)
			require.Equal(t, "a2", h.movesDone[i].to)
		}

		tbl := h.coord.Table()
		require.Equal(t, map[string]int{"a1": 9, "b1": 9, "c1": 9, "a2": 9}, replicaCountsByKind(tbl, cluster.ShardKindRun))

		threeAZ, twoAZ := 0, 0
		for _, sh := range tbl.Shards {
			switch shardDistinctAZs(tbl, sh) {
			case 3:
				threeAZ++
			case 2:
				twoAZ++
			default:
				t.Fatalf("unexpected AZ count %d on shard %d (%v)", shardDistinctAZs(tbl, sh), sh.ShardID, sh.Replicas)
			}
		}
		require.Equal(t, 6, threeAZ, "pigeonhole-optimal 3-AZ count on 12 shards / 4 nodes / 3 AZs is 6")
		require.Equal(t, 6, twoAZ)

		// Zero further moves once balanced.
		for range 15 {
			h.clk.Advance(2 * time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Len(t, h.movesDone, 9)
	})

	t.Run("AZ-improving move preferred over AZ-preserving move", func(t *testing.T) {
		// 4 nodes in 3 AZs: a1(az-a), a2(az-a), b1(az-b), c1(az-c).
		// Start with 6 shards on (a1, b1, c1) [3 AZs] and move 6 other shards onto
		// (a1, a2, b1) [2 AZs] so counts are a1=12, b1=12, c1=6, a2=6.
		// Moving a1 -> c1 on a 2-AZ shard (a1, a2, b1) improves AZs 2 -> 3 (+1)
		// and must be chosen ahead of moving a1 -> a2 on a 3-AZ shard (0 delta).
		nodes := []cluster.NodeRow{
			{ID: "a1", Addr: "127.0.0.1:9211", AZ: "az-a", BootID: "ba1", Voter: true},
			{ID: "b1", Addr: "127.0.0.1:9212", AZ: "az-b", BootID: "bb1", Voter: true},
			{ID: "c1", Addr: "127.0.0.1:9213", AZ: "az-c", BootID: "bc1", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "a2", Addr: "127.0.0.1:9214", AZ: "az-a", BootID: "ba2", Voter: true})

		// Manually move c1 -> a2 on the first 6 shards to create 6 2-AZ shards
		// (a1, b1, a2) and 6 3-AZ shards (a1, b1, c1): counts a1=12, b1=12, c1=6, a2=6.
		sids := slices.Clone(h.coord.Table().RunShardIDs)
		twoAZShards := map[uint32]bool{}
		for _, sid := range sids[:6] {
			twoAZShards[sid] = true
			sh, _ := h.coord.Table().Shard(sid)
			_, err := h.coord.Propose(h.ctx, cluster.Command{
				Type:          cluster.CmdAddReplica,
				ShardID:       sid,
				ExpectedEpoch: sh.Epoch,
				NodeID:        "a2",
			})
			require.NoError(t, err)
			h.addedNodes[sid] = "a2"
			h.catchUpNewReplicas()
			sh, _ = h.coord.Table().Shard(sid)
			if sh.Primary == "c1" {
				_, err = h.coord.Propose(h.ctx, cluster.Command{
					Type:            cluster.CmdTransferPrimary,
					ShardID:         sid,
					ExpectedEpoch:   sh.Epoch,
					ExpectedTerm:    sh.Term,
					ProposerNodeID:  "c1",
					ProposerBootID:  sh.PrimaryBootID,
					FromNode:        "c1",
					ToNode:          "a1",
					CandidateBootID: h.bootByID["a1"],
				})
				require.NoError(t, err)
				sh, _ = h.coord.Table().Shard(sid)
				_, err = h.coord.Propose(h.ctx, cluster.Command{
					Type:           cluster.CmdConfirmTermBarrier,
					ShardID:        sid,
					ExpectedEpoch:  sh.Epoch,
					ExpectedTerm:   sh.Term,
					NodeID:         sh.Primary,
					ProposerNodeID: sh.Primary,
					ProposerBootID: sh.PrimaryBootID,
					Term:           sh.Term,
				})
				require.NoError(t, err)
			}
			sh, _ = h.coord.Table().Shard(sid)
			_, err = h.coord.Propose(h.ctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				NodeID:         "c1",
			})
			require.NoError(t, err)
			sh, _ = h.coord.Table().Shard(sid)
			_, err = h.coord.Propose(h.ctx, cluster.Command{
				Type:          cluster.CmdRemoveReplica,
				ShardID:       sid,
				ExpectedEpoch: sh.Epoch,
				NodeID:        "c1",
			})
			require.NoError(t, err)
			delete(h.addedNodes, sid)
		}

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   2 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		// Advance past settle and trigger the first 3 moves.
		for range 12 {
			h.clk.Advance(time.Second)
			h.catchUpNewReplicas()
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}

		require.GreaterOrEqual(t, len(h.movesDone), 3)
		// The first 3 moves MUST all be a1 -> c1 on the 2-AZ shards (improving 2 AZ -> 3 AZ).
		for i := range 3 {
			require.True(t, twoAZShards[h.movesDone[i].shardID], "move %d must target a 2-AZ shard to improve AZ diversity", i+1)
			require.Equal(t, "a1", h.movesDone[i].from)
			require.Equal(t, "c1", h.movesDone[i].to)
		}
	})
}

func TestReplicaRebalanceAfterEvacuation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drain bool
	}{
		{name: "hard stop"},
		{name: "shutdown drain", drain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := []cluster.NodeRow{
				{ID: "n1", BootID: "b1"},
				{ID: "n2", BootID: "b2"},
				{ID: "n3", BootID: "b3"},
				{ID: "n4", BootID: "b4"},
			}
			h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 12)
			cfg := cluster.ControllerConfig{
				NodeDeadAfter:             time.Second,
				ReplaceAfter:              10 * time.Second,
				ReplicaRebalanceSettle:    3 * time.Second,
				ReplicaRebalanceInterval:  time.Second,
				MaxConcurrentReplicaMoves: 2,
				DisablePrimaryRebalance:   true,
			}
			ctrl := h.newController(cfg)
			step := func(elapsed time.Duration, skip ...string) {
				t.Helper()
				h.clk.Advance(elapsed)
				h.catchUpNewReplicas()
				h.reportNodes(skip...)
				h.stepWithTracking(ctrl)
			}

			// move the primaries first so a primary election cannot reduce
			// InSync below RF during the test.
			transfer := makeConfirmingTransferFunc(h.coord, h.bootByID, nil)
			for sid, sh := range h.coord.Table().Shards {
				if sh.Primary == "n4" {
					require.NoError(t, transfer(h.ctx, "n4", sid, sh.InSync[1], sh.Term))
				}
			}
			step(time.Second)
			if tc.drain {
				_, err := h.coord.Propose(h.ctx, cluster.Command{
					Type:        cluster.CmdSetNodeDegraded,
					NodeID:      "n4",
					Drain:       new(true),
					DrainBootID: "b4",
				})
				require.NoError(t, err)
			}
			step(cfg.NodeDeadAfter+time.Second, "n4")
			require.Empty(t, h.movesStarted)
			step(cfg.ReplaceAfter, "n4")

			// delay one run replica so n4 still holds it when KV finishes.
			// the second move slot leaves room for a voluntary move.
			var stalled replicaMoveRecord
			for _, move := range h.movesStarted {
				if move.kind == cluster.ShardKindRun {
					stalled = move
					break
				}
			}
			require.NotEmpty(t, stalled.to)
			delete(h.addedNodes, stalled.shardID)
			for range 3 {
				step(time.Second, "n4")
			}
			counts := func(kind cluster.ShardKind) map[string]int {
				return replicaCountsByKind(h.coord.Table(), kind)
			}
			require.Equal(t, 1, counts(cluster.ShardKindRun)["n4"])
			require.Equal(t, map[string]int{"n1": 12, "n2": 12, "n3": 12, "n4": 0}, counts(cluster.ShardKindKV))
			require.Zero(t, ctrl.DebugSnapshot().ReplicaBalance["kv"].LastSuccessTimestampSeconds)

			h.joinNode(cluster.NodeRow{ID: "n5", BootID: "b5"})
			step(time.Second, "n4")
			step(cfg.ReplicaRebalanceSettle-time.Second, "n4")
			require.Zero(t, counts(cluster.ShardKindKV)["n5"])
			step(time.Second, "n4")
			require.Equal(t, 1, counts(cluster.ShardKindKV)["n5"])
			require.Zero(t, counts(cluster.ShardKindRun)["n5"])

			h.addedNodes[stalled.shardID] = stalled.to
			for range 40 {
				step(time.Second, "n4")
			}
			balanced := map[string]int{"n1": 9, "n2": 9, "n3": 9, "n4": 0, "n5": 9}
			require.Equal(t, balanced, counts(cluster.ShardKindRun))
			require.Equal(t, balanced, counts(cluster.ShardKindKV))

			_, err := h.coord.Propose(h.ctx, cluster.Command{
				Type: cluster.CmdRegisterNode,
				Node: cluster.NodeRow{ID: "n4", BootID: "b4-new"},
			})
			require.NoError(t, err)
			h.bootByID["n4"] = "b4-new"
			before := len(h.movesStarted)
			step(time.Second)
			step(cfg.ReplicaRebalanceSettle - time.Second)
			require.Len(t, h.movesStarted, before)
			step(time.Second)
			require.Equal(t, 1, counts(cluster.ShardKindRun)["n4"])
			require.Equal(t, 1, counts(cluster.ShardKindKV)["n4"])
			for range 40 {
				step(time.Second)
			}
			tbl := h.coord.Table()
			for _, sh := range tbl.Shards {
				require.Len(t, sh.Replicas, tbl.RF)
				require.ElementsMatch(t, sh.Replicas, sh.InSync)
			}
			for _, kind := range []cluster.ShardKind{cluster.ShardKindRun, cluster.ShardKindKV} {
				finalCounts := counts(kind)
				require.Len(t, finalCounts, 5)
				for _, count := range finalCounts {
					require.GreaterOrEqual(t, count, 7)
					require.LessOrEqual(t, count, 8)
				}
			}
		})
	}
}

func TestReplicaRebalanceSafetyGates(t *testing.T) {
	t.Run("DisableReplicaRebalance suppresses all voluntary moves", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9301", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:9302", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:9303", AZ: "az-c", BootID: "b3", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9304", AZ: "az-d", BootID: "b4", Voter: true})

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   1 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisableReplicaRebalance:  true,
			DisablePrimaryRebalance:  true,
		})

		for range 20 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted)
		require.Equal(t, map[string]int{"n1": 12, "n2": 12, "n3": 12, "n4": 0}, replicaCountsByKind(h.coord.Table(), cluster.ShardKindRun))
		require.Equal(t, cluster.ReplicaBalanceDebug{Skew: 12, ImbalancedSeconds: 19, BlockedReason: "disabled"}, ctrl.DebugSnapshot().ReplicaBalance["run"])
	})

	t.Run("does not start moves while any node is dead, degraded, or draining", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9311", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:9312", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:9313", AZ: "az-c", BootID: "b3", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9314", AZ: "az-d", BootID: "b4", Voter: true})
		h.joinNode(cluster.NodeRow{ID: "n5", Addr: "127.0.0.1:9315", AZ: "az-e", BootID: "b5", Voter: true})

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   3 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		// 1. n5 is silent/dead: no voluntary moves even onto live n4.
		for range 10 {
			h.clk.Advance(time.Second)
			h.reportNodes("n5")
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted, "must not start voluntary moves while any eligible node is dead")
		require.Equal(t, "node_dead", ctrl.DebugSnapshot().ReplicaBalance["run"].BlockedReason)

		// 2. Mark n5 degraded (0 replicas): still blocks voluntary moves.
		_, err := h.coord.Propose(h.ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   "n5",
			Degraded: new(true),
		})
		require.NoError(t, err)
		for range 10 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted, "must not start voluntary moves while a pool node is degraded")
		require.Equal(t, "node_degraded", ctrl.DebugSnapshot().ReplicaBalance["run"].BlockedReason)

		// 3. Switch n5 from degraded to draining: still blocks voluntary moves.
		_, err = h.coord.Propose(h.ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   "n5",
			Degraded: new(false),
			Drain:    new(true),
		})
		require.NoError(t, err)
		for range 10 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted, "must not start voluntary moves while a pool node is draining")
		require.Equal(t, "node_draining", ctrl.DebugSnapshot().ReplicaBalance["run"].BlockedReason)

		// 4. Clear drain on n5: must wait the full 3s settle window before first move.
		_, err = h.coord.Propose(h.ctx, cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: "n5",
			Drain:  new(false),
		})
		require.NoError(t, err)
		for range 3 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted, "settle timer must restart from zero once pool becomes healthy")

		h.clk.Advance(time.Second)
		h.reportNodes()
		h.stepWithTracking(ctrl)
		require.Len(t, h.movesStarted, 1, "first move must start once ReplicaRebalanceSettle elapses")
	})

	t.Run("a dead node with no replicas blocks settling until ReplaceAfter", func(t *testing.T) {
		h := newReplicaRebalanceHarness(t, []cluster.NodeRow{
			{ID: "n1", BootID: "b1"},
			{ID: "n2", BootID: "b2"},
			{ID: "n3", BootID: "b3"},
		}, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "n4", BootID: "b4"})
		h.joinNode(cluster.NodeRow{ID: "n5", BootID: "b5"})
		cfg := cluster.ControllerConfig{
			ReplaceAfter:            10 * time.Second,
			ReplicaRebalanceSettle:  3 * time.Second,
			DisablePrimaryRebalance: true,
		}
		ctrl := h.newController(cfg)
		step := func(elapsed time.Duration) {
			t.Helper()
			h.clk.Advance(elapsed)
			h.reportNodes("n4")
			h.stepWithTracking(ctrl)
		}
		step(time.Second)
		step(cfg.ReplaceAfter - time.Second)
		step(time.Second)
		step(cfg.ReplicaRebalanceSettle - time.Second)
		require.Empty(t, h.movesStarted)
		step(time.Second)
		require.Len(t, h.movesStarted, 1)
		require.Equal(t, "n5", h.movesStarted[0].to)
	})

	t.Run("under-replicated shard blocks only its own ShardKind", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9321", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:9322", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:9323", AZ: "az-c", BootID: "b3", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 12)
		h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9324", AZ: "az-d", BootID: "b4", Voter: true})

		// Shrink a follower on one Run shard so Run is under-replicated while KV is healthy.
		underSID := h.coord.Table().RunShardIDs[0]
		sh, _ := h.coord.Table().Shard(underSID)
		var victim string
		for _, rid := range sh.InSync {
			if rid != sh.Primary {
				victim = rid
				break
			}
		}
		_, err := h.coord.Propose(h.ctx, cluster.Command{
			Type:           cluster.CmdShrinkInSync,
			ShardID:        underSID,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			NodeID:         victim,
		})
		require.NoError(t, err)

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   2 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		for range 30 {
			h.clk.Advance(time.Second)
			h.catchUpNewReplicas()
			h.reportNodes()
			// Note: underSID intentionally has len(InSync)==2, so step directly.
			require.NoError(t, ctrl.Step(h.ctx))
			tbl := h.coord.Table()
			for sid, s := range tbl.Shards {
				if len(s.Replicas) > tbl.RF {
					for _, rid := range s.Replicas {
						if !slices.Contains(s.InSync, rid) {
							h.addedNodes[sid] = rid
						}
					}
				}
			}
		}

		// Run must remain untouched at 12/12/12/0 while KV rebalances independently to 9/9/9/9.
		tbl := h.coord.Table()
		balance := ctrl.DebugSnapshot().ReplicaBalance
		require.Equal(t, cluster.ReplicaBalanceDebug{Skew: 12, ImbalancedSeconds: 29, BlockedReason: "under_replicated"}, balance["run"])
		require.Zero(t, balance["kv"].Skew)
		require.Zero(t, balance["kv"].ImbalancedSeconds)
		require.Empty(t, balance["kv"].BlockedReason)
		require.Positive(t, balance["kv"].LastSuccessTimestampSeconds)
		require.Equal(t, map[string]int{"n1": 12, "n2": 12, "n3": 12, "n4": 0}, replicaCountsByKind(tbl, cluster.ShardKindRun))
		require.Equal(t, map[string]int{"n1": 9, "n2": 9, "n3": 9, "n4": 9}, replicaCountsByKind(tbl, cluster.ShardKindKV))
	})

	t.Run("respects MaxConcurrentReplicaMoves cap while catch-up is stalled", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9331", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:9332", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:9333", AZ: "az-c", BootID: "b3", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9334", AZ: "az-d", BootID: "b4", Voter: true})

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:    2 * time.Second,
			ReplicaRebalanceInterval:  2 * time.Second,
			MaxConcurrentReplicaMoves: 2,
			DisablePrimaryRebalance:   true,
		})

		// Do NOT call catchUpNewReplicas so in-flight moves remain at RF+1.
		for range 15 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}

		require.Len(t, h.movesStarted, 2, "must cap concurrent in-flight moves at MaxConcurrentReplicaMoves=2")
		require.Equal(t, 2*time.Second, h.movesStarted[1].at-h.movesStarted[0].at,
			"concurrent moves must still be paced by ReplicaRebalanceInterval")

		// Once catch-up unblocks, both complete and rebalancing finishes cleanly to 9/9/9/9.
		for range 40 {
			h.clk.Advance(time.Second)
			h.catchUpNewReplicas()
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Equal(t, map[string]int{"n1": 9, "n2": 9, "n3": 9, "n4": 9}, replicaCountsByKind(h.coord.Table(), cluster.ShardKindRun))
		require.Len(t, h.movesDone, 9)
	})

	t.Run("completes in-flight RF+1 move cleanly after coordinator leader restart", func(t *testing.T) {
		for _, phase := range []string{"during_catchup", "after_catchup", "after_shrink"} {
			t.Run(phase, func(t *testing.T) {
				nodes := []cluster.NodeRow{
					{ID: "a1", Addr: "127.0.0.1:9341", AZ: "az-a", BootID: "ba1", Voter: true},
					{ID: "b1", Addr: "127.0.0.1:9342", AZ: "az-b", BootID: "bb1", Voter: true},
					{ID: "c1", Addr: "127.0.0.1:9343", AZ: "az-c", BootID: "bc1", Voter: true},
				}
				h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
				h.joinNode(cluster.NodeRow{ID: "a2", Addr: "127.0.0.1:9344", AZ: "az-a", BootID: "ba2", Voter: true})

				ctrl1 := h.newController(cluster.ControllerConfig{
					ReplicaRebalanceSettle:   2 * time.Second,
					ReplicaRebalanceInterval: 2 * time.Second,
					DisablePrimaryRebalance:  true,
				})

				// Start 1 voluntary move (a1 -> a2) without completing catch-up yet.
				for len(h.movesStarted) == 0 {
					h.clk.Advance(time.Second)
					h.reportNodes()
					h.stepWithTracking(ctrl1)
				}
				movingSID := h.movesStarted[0].shardID
				require.Len(t, h.coord.Table().Shards[movingSID].Replicas, 4)

				switch phase {
				case "during_catchup":
					// a2 is in Replicas but not yet in InSync.
				case "after_catchup":
					h.catchUpNewReplicas()
					require.Len(t, h.coord.Table().Shards[movingSID].InSync, 4)
				case "after_shrink":
					h.catchUpNewReplicas()
					sh, _ := h.coord.Table().Shard(movingSID)
					// Shrink a1 out of InSync (if a1 is primary, shrink b1 instead to test
					// already-shrunk fallback when a non-primary replica was shrunk).
					shrinkTarget := "a1"
					if sh.Primary == "a1" {
						shrinkTarget = "b1"
					}
					_, err := h.coord.Propose(h.ctx, cluster.Command{
						Type:           cluster.CmdShrinkInSync,
						ShardID:        movingSID,
						ExpectedEpoch:  sh.Epoch,
						ExpectedTerm:   sh.Term,
						ProposerNodeID: sh.Primary,
						ProposerBootID: sh.PrimaryBootID,
						NodeID:         shrinkTarget,
					})
					require.NoError(t, err)
					require.Len(t, h.coord.Table().Shards[movingSID].InSync, 3)
				}

				// Simulate coordinator leader failover: construct a brand-new Controller
				// with an empty activeReplicaMoves map.
				ctrl2 := h.newController(cluster.ControllerConfig{
					ReplicaRebalanceSettle:   10 * time.Minute, // prevent Step B from starting new moves
					ReplicaRebalanceInterval: 10 * time.Minute,
					DisablePrimaryRebalance:  true,
				})

				for range 5 {
					h.clk.Advance(time.Second)
					if phase == "during_catchup" {
						h.catchUpNewReplicas()
					}
					h.reportNodes()
					h.stepWithTracking(ctrl2)
				}

				sh := h.coord.Table().Shards[movingSID]
				require.Len(t, sh.Replicas, 3, "new leader must finish in-flight RF+1 move")
				require.Zero(t, ctrl2.DebugSnapshot().ReplicaBalance["run"].LastSuccessTimestampSeconds)
				require.Len(t, sh.InSync, 3, "new leader must maintain full RF=3 ISR")
				require.True(t, slices.Contains(sh.Replicas, "a2"), "newly added node a2 must remain in Replicas")
				if phase != "after_shrink" {
					// Fallback must tie-break by AZ diversity and remove a1 (keeping 3 AZs: a2, b1, c1).
					require.Equal(t, 3, shardDistinctAZs(h.coord.Table(), sh),
						"fallback must preserve 3 distinct AZs when choosing which overloaded replica to remove")
				}
			})
		}
	})
}

func TestReplicaRebalanceNonOscillation(t *testing.T) {
	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9401", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9402", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9403", AZ: "az-c", BootID: "b3", Voter: true},
	}
	h := newReplicaRebalanceHarness(t, nodes, 3, 10, 0, 0)
	h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9404", AZ: "az-d", BootID: "b4", Voter: true})

	ctrl := h.newController(cluster.ControllerConfig{
		ReplicaRebalanceSettle:   2 * time.Second,
		ReplicaRebalanceInterval: 1 * time.Second,
		DisablePrimaryRebalance:  true,
	})

	for range 30 {
		h.clk.Advance(time.Second)
		h.catchUpNewReplicas()
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}

	counts := replicaCountsByKind(h.coord.Table(), cluster.ShardKindRun)
	sortedCounts := make([]int, 0, len(counts))
	for _, c := range counts {
		sortedCounts = append(sortedCounts, c)
	}
	slices.Sort(sortedCounts)
	require.Equal(t, []int{7, 7, 8, 8}, sortedCounts, "10 shards RF=3 across 4 nodes must converge to 8/8/7/7")
	require.Len(t, h.movesDone, 7, "expected exact minimum 7 moves from 10/10/10/0 to 8/8/7/7")

	// 50 further steps must trigger ZERO additional moves (no oscillation).
	for range 50 {
		h.clk.Advance(2 * time.Second)
		h.catchUpNewReplicas()
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}
	require.Len(t, h.movesStarted, 7, "must never oscillate once maxCount-minCount == 1")
	require.Len(t, h.movesDone, 7)
}

func TestReplicaRebalancePrimaryMoveAndSettleResetOnJoin(t *testing.T) {
	t.Run("settled 3-node pool waits full ReplicaRebalanceSettle after 4th node joins", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9501", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "127.0.0.1:9502", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "127.0.0.1:9503", AZ: "az-c", BootID: "b3", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 3, 12, 0, 0)
		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   5 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		// Run 3-node cluster healthy well past ReplicaRebalanceSettle.
		for range 20 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted)

		// Join n4 and immediately report all 4 nodes live before the next Step.
		h.joinNode(cluster.NodeRow{ID: "n4", Addr: "127.0.0.1:9504", AZ: "az-d", BootID: "b4", Voter: true})
		for range 5 {
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}
		require.Empty(t, h.movesStarted, "newly joined 4th node must still observe full ReplicaRebalanceSettle")

		h.clk.Advance(time.Second)
		h.reportNodes()
		h.stepWithTracking(ctrl)
		require.Len(t, h.movesStarted, 1)
	})

	t.Run("voluntary move transfers primary cleanly when fromNode is shard primary (RF=1)", func(t *testing.T) {
		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "127.0.0.1:9511", AZ: "az-a", BootID: "b1", Voter: true},
		}
		h := newReplicaRebalanceHarness(t, nodes, 1, 6, 0, 0)
		h.joinNode(cluster.NodeRow{ID: "n2", Addr: "127.0.0.1:9512", AZ: "az-b", BootID: "b2", Voter: true})

		ctrl := h.newController(cluster.ControllerConfig{
			ReplicaRebalanceSettle:   2 * time.Second,
			ReplicaRebalanceInterval: 1 * time.Second,
			DisablePrimaryRebalance:  true,
		})

		for range 25 {
			h.clk.Advance(time.Second)
			h.catchUpNewReplicas()
			h.reportNodes()
			h.stepWithTracking(ctrl)
		}

		tbl := h.coord.Table()
		require.Equal(t, map[string]int{"n1": 3, "n2": 3}, replicaCountsByKind(tbl, cluster.ShardKindRun))
		require.Equal(t, map[string]int{"n1": 3, "n2": 3}, primaryCountsByKind(tbl, cluster.ShardKindRun))
		require.Equal(t, 3, h.transfers, "each RF=1 move must transfer primary cleanly before shrink+remove")
		require.Len(t, h.movesDone, 3)
	})
}

func TestReplicaRebalanceStalledCopyKeepsSkew(t *testing.T) {
	h := newReplicaRebalanceHarness(t, []cluster.NodeRow{
		{ID: "n1", BootID: "b1"},
		{ID: "n2", BootID: "b2"},
		{ID: "n3", BootID: "b3"},
	}, 3, 6, 0, 0)
	h.joinNode(cluster.NodeRow{ID: "n4", BootID: "b4"})
	ctrl := h.newController(cluster.ControllerConfig{
		ReplicaRebalanceSettle:   time.Second,
		ReplicaRebalanceInterval: 2 * time.Second,
		ReplicaMoveTimeout:       5 * time.Second,
		ReplicaMoveAbortCooldown: 10 * time.Second,
		DisablePrimaryRebalance:  true,
	})
	// after three moves the counts are 5, 5, 5 and 3.  the next copy
	// raises the last count to 4 but cannot serve until it catches up.
	for range 30 {
		h.clk.Advance(time.Second)
		if len(h.movesStarted) <= 3 {
			h.catchUpNewReplicas()
		}
		h.reportNodes()
		h.stepWithTracking(ctrl)
		if len(h.movesStarted) == 4 {
			break
		}
	}
	require.Len(t, h.movesStarted, 4)
	require.Equal(t, 4, replicaCountsByKind(h.coord.Table(), cluster.ShardKindRun)["n4"])
	before := ctrl.DebugSnapshot().ReplicaBalance["run"]
	require.Equal(t, int64(2), before.Skew)
	require.Positive(t, before.LastSuccessTimestampSeconds)
	require.Equal(t, "move_in_flight", before.BlockedReason)
	for range 15 {
		h.clk.Advance(time.Second)
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}
	require.Greater(t, len(h.movesStarted), 4)
	after := ctrl.DebugSnapshot().ReplicaBalance["run"]
	require.Equal(t, before.LastSuccessTimestampSeconds, after.LastSuccessTimestampSeconds)
	require.Equal(t, int64(2), after.Skew)
	require.Equal(t, before.ImbalancedSeconds+15, after.ImbalancedSeconds)
}

func TestReplicaRebalanceProgressAfterBudgetCutoff(t *testing.T) {
	h := newReplicaRebalanceHarness(t, []cluster.NodeRow{
		{ID: "n1", BootID: "b1"},
		{ID: "n2", BootID: "b2"},
		{ID: "n3", BootID: "b3"},
	}, 3, 6, 0, 0)
	h.joinNode(cluster.NodeRow{ID: "n4", BootID: "b4"})
	ctrl := h.newController(cluster.ControllerConfig{
		ReplicaRebalanceSettle:   time.Second,
		ReplicaRebalanceInterval: time.Minute,
		DisablePrimaryRebalance:  true,
		PrimaryShrinkFunc: func(ctx context.Context, primary string, sid uint32, target string, term, epoch uint64) error {
			// a slow shrink leaves the donor in Replicas until the next step.
			h.clk.Advance(3 * time.Second)
			_, err := h.coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        sid,
				ExpectedEpoch:  epoch,
				ExpectedTerm:   term,
				NodeID:         target,
				ProposerNodeID: primary,
				ProposerBootID: h.bootByID[primary],
			})
			return err
		},
	})
	step := func() {
		t.Helper()
		h.clk.Advance(time.Second)
		h.catchUpNewReplicas()
		h.reportNodes()
		h.stepWithTracking(ctrl)
	}
	for range 5 {
		step()
		if ctrl.DebugSnapshot().SyncBudgetExceededTotal > 0 {
			break
		}
	}
	snapshot := ctrl.DebugSnapshot()
	require.Positive(t, snapshot.SyncBudgetExceededTotal)
	require.Equal(t, "sync_budget", snapshot.ReplicaBalance["run"].BlockedReason)
	require.Equal(t, int64(6), snapshot.ReplicaBalance["run"].Skew)
	require.Zero(t, snapshot.ReplicaBalance["run"].LastSuccessTimestampSeconds)
	step()
	require.Len(t, h.movesDone, 1)
	require.Equal(t, h.clk.Now().Unix(), ctrl.DebugSnapshot().ReplicaBalance["run"].LastSuccessTimestampSeconds)
}
