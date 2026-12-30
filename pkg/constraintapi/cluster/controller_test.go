package cluster

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func liveSet(nodes ...string) func(string) bool {
	return func(node string) bool {
		for _, n := range nodes {
			if n == node {
				return true
			}
		}
		return false
	}
}

func lsnTable(lsn map[string]map[int]uint64) func(string, int) uint64 {
	return func(node string, shard int) uint64 {
		return lsn[node][shard]
	}
}

func TestPlanLivePrimaryNeedsNothing(t *testing.T) {
	tbl := newTable(t, 3)
	require.Empty(t, Plan(tbl, liveSet("a", "b", "c"), lsnTable(nil)))
}

func TestPlanElectsHighestLSN(t *testing.T) {
	// a is primary of shard 0 only.
	tbl := newTable(t, 3)
	cmds := Plan(tbl, liveSet("b", "c"), lsnTable(map[string]map[int]uint64{
		"a": {0: 99},
		"b": {0: 10},
		"c": {0: 11},
	}))
	require.Equal(t, []Command{
		ElectPrimary{
			Shard: 0,
			Epoch: 1,
			Node:  "c",
		},
	}, cmds)
}

func TestPlanTieGoesToEarliestInSync(t *testing.T) {
	tbl := newTable(t, 3)
	// shard 2 has the in-sync order c, a, b.
	cmds := Plan(tbl, liveSet("a", "b"), lsnTable(map[string]map[int]uint64{
		"a": {2: 7},
		"b": {2: 7},
	}))
	require.Equal(t, []Command{
		ElectPrimary{
			Shard: 2,
			Epoch: 1,
			Node:  "a",
		},
	}, cmds)

	// with no report at all the LSN is 0 for every member.
	cmds = Plan(tbl, liveSet("a", "b"), lsnTable(nil))
	require.Equal(t, "a", cmds[0].(ElectPrimary).Node)
}

func TestPlanSkipsDeadAndOutOfSyncMembers(t *testing.T) {
	tbl := newTable(t, 1)
	// c is ahead and live, and it is not in sync.
	require.NoError(t, tbl.Apply(ShrinkInSync{
		Shard: 0,
		Epoch: 1,
		Node:  "c",
	}))
	lsn := lsnTable(map[string]map[int]uint64{
		"b": {0: 5},
		"c": {0: 50},
	})
	require.Equal(t, []Command{
		ElectPrimary{
			Shard: 0,
			Epoch: 2,
			Node:  "b",
		},
	}, Plan(tbl, liveSet("b", "c"), lsn))

	// no live in-sync member means no command.
	require.Empty(t, Plan(tbl, liveSet("c"), lsn))
	require.Empty(t, Plan(tbl, liveSet(), lsn))
}

func TestPlanEmptySeat(t *testing.T) {
	tbl := newTable(t, 3)
	require.NoError(t, tbl.Apply(RegisterNode{
		ID:     "a",
		BootID: "a-boot-2",
	}))
	// every node is live.  only shard 0 lost its primary.
	cmds := Plan(tbl, liveSet("a", "b", "c"), lsnTable(map[string]map[int]uint64{
		"b": {0: 3},
		"c": {0: 2},
	}))
	require.Equal(t, []Command{
		ElectPrimary{
			Shard: 0,
			Epoch: 2,
			Node:  "b",
		},
	}, cmds)
}

func TestPlanCommandsApplyAndCoverEveryShard(t *testing.T) {
	tbl := newTable(t, 6)
	cmds := Plan(tbl, liveSet("b", "c"), lsnTable(nil))
	// a is primary of shards 0 and 3.  commands come in shard order.
	require.Len(t, cmds, 2)
	require.Equal(t, 0, cmds[0].(ElectPrimary).Shard)
	require.Equal(t, 3, cmds[1].(ElectPrimary).Shard)
	for _, cmd := range cmds {
		require.NoError(t, tbl.Apply(cmd))
	}
	require.Empty(t, Plan(tbl, liveSet("b", "c"), lsnTable(nil)))
}

// leaveInSync takes node out of every in-sync set.  a shard that has node as
// its primary gets move as its primary.
func leaveInSync(t *testing.T, tbl *Table, node, move string) {
	t.Helper()
	for i, row := range tbl.Shards {
		if row.Primary == node {
			require.NoError(t, tbl.Apply(MovePrimary{
				Shard: i,
				Epoch: row.Epoch,
				Node:  move,
			}))
			continue
		}
		require.NoError(t, tbl.Apply(ShrinkInSync{
			Shard: i,
			Epoch: row.Epoch,
			Node:  node,
		}))
	}
}

func deadSince(d map[string]time.Duration) func(string) time.Duration {
	return func(node string) time.Duration {
		return d[node]
	}
}

func registerSpares(t *testing.T, tbl *Table, nodes ...string) {
	t.Helper()
	for _, n := range nodes {
		require.NoError(t, tbl.Apply(RegisterNode{
			ID:     n,
			Addr:   n + "-addr",
			BootID: n + "-boot-1",
		}))
	}
}

func TestPlanReplaceSkipsAnInSyncNode(t *testing.T) {
	tbl := newTable(t, 3)
	registerSpares(t, tbl, "d")
	dead := deadSince(map[string]time.Duration{
		"a": time.Hour,
	})
	require.Empty(t, PlanReplace(tbl, liveSet("b", "c", "d"), dead, 10*time.Second))
}

func TestPlanReplaceWaitsForTheDelay(t *testing.T) {
	tbl := newTable(t, 3)
	registerSpares(t, tbl, "d")
	leaveInSync(t, tbl, "a", "b")
	live := liveSet("b", "c", "d")
	dead := map[string]time.Duration{
		"a": 9 * time.Second,
	}
	require.Empty(t, PlanReplace(tbl, live, deadSince(dead), 10*time.Second))

	dead["a"] = 10 * time.Second
	cmds := PlanReplace(tbl, live, deadSince(dead), 10*time.Second)
	require.Equal(t, []ReplaceNode{{
		Old: "a",
		New: "d",
	}}, cmds)
	require.NoError(t, tbl.Apply(cmds[0]))
}

func TestPlanReplaceNeedsASpare(t *testing.T) {
	tbl := newTable(t, 3)
	leaveInSync(t, tbl, "a", "b")
	dead := deadSince(map[string]time.Duration{
		"a": time.Hour,
	})
	require.Empty(t, PlanReplace(tbl, liveSet("b", "c"), dead, 10*time.Second))

	// a registered spare that is not live is not used.
	registerSpares(t, tbl, "d")
	require.Empty(t, PlanReplace(tbl, liveSet("b", "c"), dead, 10*time.Second))
}

func TestPlanReplaceOneSpareForTwoDeadNodes(t *testing.T) {
	tbl := newTable(t, 3)
	registerSpares(t, tbl, "e", "d")
	leaveInSync(t, tbl, "b", "c")
	leaveInSync(t, tbl, "a", "c")
	dead := deadSince(map[string]time.Duration{
		"a": time.Hour,
		"b": time.Hour,
	})
	// only d is live.  the dead nodes are taken in sorted order.
	cmds := PlanReplace(tbl, liveSet("c", "d"), dead, 10*time.Second)
	require.Equal(t, []ReplaceNode{{
		Old: "a",
		New: "d",
	}}, cmds)

	// with two spares each dead node gets one, both in sorted order.
	cmds = PlanReplace(tbl, liveSet("c", "d", "e"), dead, 10*time.Second)
	require.Equal(t, []ReplaceNode{
		{
			Old: "a",
			New: "d",
		},
		{
			Old: "b",
			New: "e",
		},
	}, cmds)
	for _, cmd := range cmds {
		require.NoError(t, tbl.Apply(cmd))
	}
	require.Empty(t, PlanReplace(tbl, liveSet("c", "d", "e"), dead, 10*time.Second))
}

// TestPlanReplaceRemovedSeatAtOnce checks that the seats Recover left with
// removed nodes go to spares with no wait.
func TestPlanReplaceRemovedSeatAtOnce(t *testing.T) {
	tbl := newTable(t, 3)
	require.NoError(t, tbl.Apply(Recover{
		Node: "a",
	}))
	registerSpares(t, tbl, "d", "e")
	never := deadSince(map[string]time.Duration{})
	cmds := PlanReplace(tbl, liveSet("a", "d", "e"), never, time.Hour)
	require.Equal(t, []ReplaceNode{
		{
			Old: "b",
			New: "d",
		},
		{
			Old: "c",
			New: "e",
		},
	}, cmds)
	for _, cmd := range cmds {
		require.NoError(t, tbl.Apply(cmd))
	}
	require.Empty(t, PlanReplace(tbl, liveSet("a", "d", "e"), never, time.Hour))
}

// TestPlanReplaceRemovesADeadNodeWithNoSeat checks that a node that died
// before it got a seat leaves Nodes after the delay, and that the command
// moves no seats.
func TestPlanReplaceRemovesADeadNodeWithNoSeat(t *testing.T) {
	tbl := newTable(t, 3)
	registerSpares(t, tbl, "e", "d")
	live := liveSet("c", "b")
	dead := map[string]time.Duration{
		"d": 9 * time.Second,
	}
	// e has not reported yet, and d has been dead for less than the delay.
	require.Empty(t, PlanReplace(tbl, live, deadSince(dead), 10*time.Second))

	// with no live node there is no New.
	dead["d"] = 10 * time.Second
	require.Empty(t, PlanReplace(tbl, liveSet(), deadSince(dead), 10*time.Second))

	cmds := PlanReplace(tbl, live, deadSince(dead), 10*time.Second)
	require.Equal(t, []ReplaceNode{{
		Old: "d",
		New: "b",
	}}, cmds)
	before := tbl.Clone()
	require.NoError(t, tbl.Apply(cmds[0]))
	require.NotContains(t, tbl.Nodes, "d")
	require.Equal(t, "b", tbl.Removed["d"])
	require.Equal(t, before.Nodes["b"], tbl.Nodes["b"])
	require.Equal(t, before.Shards, tbl.Shards)
	require.Empty(t, PlanReplace(tbl, live, deadSince(dead), 10*time.Second))
}

// TestPlanReplaceSeatedAndUnseated checks that a dead node with seats still
// goes to a spare when a dead node with no seat is removed in the same plan.
func TestPlanReplaceSeatedAndUnseated(t *testing.T) {
	tbl := newTable(t, 3)
	registerSpares(t, tbl, "e", "d")
	leaveInSync(t, tbl, "a", "b")
	dead := deadSince(map[string]time.Duration{
		"a": time.Hour,
		"d": time.Hour,
	})
	cmds := PlanReplace(tbl, liveSet("b", "c", "e"), dead, 10*time.Second)
	require.Equal(t, []ReplaceNode{
		{
			Old: "a",
			New: "e",
		},
		{
			Old: "d",
			New: "b",
		},
	}, cmds)
	for _, cmd := range cmds {
		require.NoError(t, tbl.Apply(cmd))
	}
	require.Equal(t, []string{"b", "c", "e"}, slices.Sorted(maps.Keys(tbl.Nodes)))
}

func TestPlanRecover(t *testing.T) {
	tbl := newTable(t, 3)
	leaveInSync(t, tbl, "c", "a")
	before := tbl.Clone()

	cmd, err := PlanRecover(tbl, "a")
	require.NoError(t, err)
	require.Equal(t, Recover{
		Node: "a",
	}, cmd)
	_, err = PlanRecover(tbl, "c")
	require.ErrorIs(t, err, ErrRejected)
	require.ErrorContains(t, err, "shards 0, 1, 2")
	require.Equal(t, before, tbl, "the plan does not change the table")
}

func TestPlanBreaksLSNTiesByFewestPrimaries(t *testing.T) {
	tbl := newTable(t, 6)
	// a is primary of shards 0 and 3; b of 1 and 4; c of 2 and 5.
	// When a dies with tied LSNs, its 2 shards split 1 to b and 1 to c.
	cmds := Plan(tbl, liveSet("b", "c"), lsnTable(nil))
	require.Len(t, cmds, 2)
	for _, cmd := range cmds {
		require.NoError(t, tbl.Apply(cmd))
	}
	counts := map[string]int{}
	for _, row := range tbl.Shards {
		counts[row.Primary]++
	}
	require.Equal(t, 3, counts["b"])
	require.Equal(t, 3, counts["c"])
}

func TestPlanBalanceConvergesSkewedFiveNodeCluster(t *testing.T) {
	tbl := &Table{}
	nodes := []string{"n1", "n2", "n3", "n4", "n5"}
	for _, id := range nodes {
		require.NoError(t, tbl.Apply(RegisterNode{ID: id, BootID: id + "-1"}))
	}
	require.NoError(t, tbl.Apply(Init{Shards: 256, RF: 3, Nodes: nodes}))

	// Already balanced: 51/51/51/51/52 -> no commands.
	require.Empty(t, PlanBalance(tbl, liveSet(nodes...), 16))

	// Skew primaries onto n1 and n2 (simulating a rolling deploy).
	for i := range tbl.Shards {
		row := &tbl.Shards[i]
		target := ""
		for _, candidate := range []string{"n1", "n2"} {
			if slices.Contains(row.InSync, candidate) {
				target = candidate
				break
			}
		}
		if target != "" && target != row.Primary {
			require.NoError(t, tbl.Apply(ElectPrimary{
				Shard: i,
				Epoch: row.Epoch,
				Node:  target,
			}))
		}
	}

	// If any shard is under-replicated or any node is dead, PlanBalance returns nil.
	degraded := tbl.Clone()
	shrinkTarget := degraded.Shards[0].InSync[len(degraded.Shards[0].InSync)-1]
	if shrinkTarget == degraded.Shards[0].Primary {
		shrinkTarget = degraded.Shards[0].InSync[0]
	}
	require.NoError(t, degraded.Apply(ShrinkInSync{
		Shard: 0,
		Epoch: degraded.Shards[0].Epoch,
		Node:  shrinkTarget,
	}))
	require.Empty(t, PlanBalance(degraded, liveSet(nodes...), 16))
	require.Empty(t, PlanBalance(tbl, liveSet("n1", "n2", "n3", "n4"), 16))

	// Apply waves of at most 16 moves until balanced, verifying each wave
	// deposes shards from at most one source node.
	waves := 0
	for {
		cmds := PlanBalance(tbl, liveSet(nodes...), 16)
		if len(cmds) == 0 {
			break
		}
		require.LessOrEqual(t, len(cmds), 16)
		sources := map[string]struct{}{}
		for _, cmd := range cmds {
			ep := cmd.(ElectPrimary)
			sources[tbl.Shards[ep.Shard].Primary] = struct{}{}
			require.NoError(t, tbl.Apply(cmd))
		}
		require.Len(t, sources, 1, "each balance wave must depose at most one source node")
		waves++
		require.Less(t, waves, 30, "rebalancing must converge quickly")
	}

	counts := map[string]int{}
	for _, row := range tbl.Shards {
		counts[row.Primary]++
	}
	minC, maxC := 256, 0
	for _, id := range nodes {
		minC = min(minC, counts[id])
		maxC = max(maxC, counts[id])
	}
	require.LessOrEqual(t, maxC-minC, 1, "primaries must converge to max-min <= 1: %v", counts)
}

func TestPlanBalanceSkipsRF2(t *testing.T) {
	nodes := []string{"n1", "n2", "n3"}
	tbl := &Table{}
	for _, id := range nodes {
		require.NoError(t, tbl.Apply(RegisterNode{ID: id, Addr: id, BootID: "boot-" + id}))
	}
	require.NoError(t, tbl.Apply(Init{Shards: 12, RF: 2, Nodes: nodes}))

	// Skew primaries heavily onto n1 (all shards where n1 is in-sync).
	for i := range tbl.Shards {
		row := tbl.Shards[i]
		if row.Primary != "n1" && slices.Contains(row.InSync, "n1") {
			require.NoError(t, tbl.Apply(ElectPrimary{
				Shard: i,
				Epoch: row.Epoch,
				Node:  "n1",
			}))
		}
	}

	// RF=2 shards only have 2 in-sync copies; automatic rebalancing must not
	// drop a healthy RF=2 shard to 1 in-sync copy while rebuilding.
	require.Empty(t, PlanBalance(tbl, liveSet(nodes...), 16))
}
