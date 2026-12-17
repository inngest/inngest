package cluster_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/stretchr/testify/require"
)

type deathTimerCoordinator struct {
	*cluster.MemCoordinator
	term           uint64
	beforeSnapshot func()
	beforeAdd      func()
}

func (c *deathTimerCoordinator) LeaderSnapshot() (uint64, *cluster.Table, cluster.LeaseBookSnapshot, bool) {
	if c.beforeSnapshot != nil {
		c.beforeSnapshot()
		c.beforeSnapshot = nil
	}
	return c.term, c.Table(), c.LeaseBook().Snapshot(), c.IsLeader()
}

func (c *deathTimerCoordinator) ProposeForTerm(ctx context.Context, term uint64, cmd cluster.Command) (*cluster.Table, error) {
	if term != c.term || !c.IsLeader() {
		return nil, cluster.ErrNotLeader
	}
	if cmd.Type == cluster.CmdAddReplica && c.beforeAdd != nil {
		c.beforeAdd()
		c.beforeAdd = nil
	}
	return c.Propose(ctx, cmd)
}

func TestReplicaRebalanceDeathTimers(t *testing.T) {
	t.Run("registration during replacement", func(t *testing.T) {
		runDeathTimerFault(t, "registration during replacement", true)
	})
	for _, fault := range []string{
		"term", "turnover", "follower step", "delayed snapshot", "boot",
		"turnover then boot", "missed heartbeat", "budget cutoff",
	} {
		t.Run(fault, func(t *testing.T) {
			t.Run("evacuated", func(t *testing.T) { runDeathTimerFault(t, fault, false) })
			t.Run("holding replicas", func(t *testing.T) { runDeathTimerFault(t, fault, true) })
		})
	}
}

func runDeathTimerFault(t *testing.T, fault string, holding bool) []conformObservation {
	const replaceAfter = 5 * time.Minute
	nodes := []cluster.NodeRow{
		{ID: "n1", BootID: "b1"}, {ID: "n2", BootID: "b2"},
		{ID: "n3", BootID: "b3"}, {ID: "n4", BootID: "b4"},
	}
	count := 3
	if holding {
		count = 4
	}
	h := newReplicaRebalanceHarness(t, nodes[:count], 3, 12, 0, 0)
	if holding {
		// a primary election can reduce InSync below RF.  keep n4 a
		// follower so only replica placement changes in this trace.
		transfer := makeConfirmingTransferFunc(h.coord, h.bootByID, nil)
		for id, sh := range h.coord.Table().Shards {
			if sh.Primary == "n4" {
				require.NoError(t, transfer(h.ctx, "n4", id, sh.InSync[1], sh.Term))
			}
		}
	} else {
		h.joinNode(nodes[3])
		h.joinNode(cluster.NodeRow{ID: "n5", BootID: "b5"})
	}

	coord := &deathTimerCoordinator{MemCoordinator: h.coord, term: 1}
	cfg := cluster.ControllerConfig{
		Clock:                   h.clk,
		DisablePrimaryRebalance: true,
		ReplaceAfter:            replaceAfter,
		PrimaryShrinkFunc: func(context.Context, string, uint32, string, uint64, uint64) error {
			t.Fatal("unexpected shrink before the first replica addition")
			return nil
		},
	}
	var coordinator cluster.Coordinator = coord
	if fault == "turnover" || fault == "follower step" {
		coordinator = h.coord
	}
	ctrl := cluster.NewController(coordinator, cfg)
	h.reportNodes()
	h.stepWithTracking(ctrl)
	h.clk.Advance(3 * time.Second)
	h.reportNodes("n4")
	h.stepWithTracking(ctrl)
	require.Empty(t, h.movesStarted)

	trace := []conformObservation{{State: map[string]any{"holding": holding, "added": false}}}
	last := h.clk.MonoNow()
	step := func(elapsed time.Duration, event string) {
		t.Helper()
		h.clk.Advance(elapsed)
		h.reportNodes("n4")
		h.stepWithTracking(ctrl)
		now := h.clk.MonoNow()
		trace = append(trace, conformObservation{
			Action: "Observe", Params: []any{int((now - last) / time.Second), event},
			State: map[string]any{"added": len(h.movesStarted) > 0},
		})
		last = now
	}
	start := last
	at := func(offset time.Duration) {
		t.Helper()
		step(start+offset-h.clk.MonoNow(), "tick")
	}
	register := func() {
		_, err := coord.Propose(h.ctx, cluster.Command{
			Type: cluster.CmdRegisterNode, Node: cluster.NodeRow{ID: "n4", BootID: "next"},
		})
		require.NoError(t, err)
		h.bootByID["n4"] = "next"
	}
	switch fault {
	case "registration during replacement":
		// the first proposal returns a table with the new BootID.
		// the other eight shards must wait for the new boot's reports.
		coord.beforeAdd = register
		at(replaceAfter)
		require.Equal(t, "next", coord.Table().Nodes["n4"].BootID)
		require.LessOrEqual(t, len(h.movesStarted), 1)
		return trace
	case "term", "turnover", "follower step", "delayed snapshot", "turnover then boot":
		turnover := func() {
			if fault != "term" {
				coord.SetLeader(false)
				if fault == "follower step" {
					require.NoError(t, ctrl.Step(h.ctx))
				}
			}
			h.clk.Advance(6 * time.Minute)
			coord.term += 2
			coord.SetLeader(true)
		}
		if fault == "delayed snapshot" {
			coord.beforeSnapshot = func() {
				turnover()
				h.reportNodes("n4")
			}
		} else {
			turnover()
		}
		step(0, "leader")
		start = last
		at(time.Second)
		at(3 * time.Second)
		at(18 * time.Second)
		require.Empty(t, h.movesStarted)
	case "missed heartbeat":
		h.clk.Advance(replaceAfter - 4*time.Second)
		h.reportNodes()
		require.Equal(t, h.clk.MonoNow(), coord.LatestReports()["n4"].ReceivedMono)
		step(3*time.Second, "report")
		start = last
		at(time.Second)
		at(16 * time.Second)
		require.Empty(t, h.movesStarted)
	}
	if fault == "boot" || fault == "turnover then boot" || fault == "budget cutoff" {
		// leave one second on the old replacement or settle timer.
		at(replaceAfter - time.Second)
		if !holding {
			at(replaceAfter)
			at(replaceAfter + cluster.DefaultReplicaRebalanceSettle - time.Second)
		}
		require.Empty(t, h.movesStarted)
		register()
		if fault == "budget cutoff" {
			coord.beforeSnapshot = func() {
				h.clk.Advance(3 * time.Second)
				h.reportNodes("n4")
			}
		}
		step(0, "boot")
		start = last
		if fault == "budget cutoff" {
			require.Positive(t, ctrl.DebugSnapshot().SyncBudgetExceededTotal)
		} else {
			at(time.Second)
			require.Empty(t, h.movesStarted)
		}
	}
	if fault != "budget cutoff" {
		at(replaceAfter - time.Second)
		require.Empty(t, h.movesStarted)
	}
	at(replaceAfter)
	if holding {
		require.Len(t, h.movesStarted, 9)
	} else {
		require.Empty(t, h.movesStarted)
		at(replaceAfter + cluster.DefaultReplicaRebalanceSettle - time.Second)
		require.Empty(t, h.movesStarted)
		at(replaceAfter + cluster.DefaultReplicaRebalanceSettle)
		require.Len(t, h.movesStarted, 1)
		require.Equal(t, "n5", h.movesStarted[0].to)
	}
	return trace
}

func TestReplicaRebalanceDeathTimerConformance(t *testing.T) {
	bin := findEverystateBinary(t)
	spec := filepath.Join(conformSpecDir(t), "ReplicaDeathTimer.tla")
	check := func(t *testing.T, trace []conformObservation, reject bool) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "trace.json")
		data, err := json.Marshal(trace)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		cmd := exec.Command(bin, "conform", "-trace", path, spec)
		out, err := cmd.CombinedOutput()
		if reject {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", out)
			require.Equal(t, 20, exit.ExitCode(), "%s", out)
			return
		}
		require.NoError(t, err, "%s\n%s", out, data)
	}
	for _, tc := range []struct {
		name    string
		holding bool
	}{{"replacement", true}, {"voluntary", false}} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fault := range []string{"turnover then boot", "missed heartbeat"} {
				trace := runDeathTimerFault(t, fault, tc.holding)
				check(t, trace, false)
				// replay an early copy after each interruption of silence.
				for i, obs := range trace {
					if obs.Action == "Observe" && obs.Params.([]any)[1] != "tick" {
						early := trace[:i+2]
						early[i+1].State["added"] = true
						check(t, early, true)
						early[i+1].State["added"] = false
					}
				}
			}
		})
	}
}

func newReproH6Harness(t *testing.T, unfenced bool) (*replicaRebalanceHarness, *deathTimerCoordinator, *cluster.Controller) {
	t.Helper()
	h := newReplicaRebalanceHarness(t, []cluster.NodeRow{
		{ID: "n1", BootID: "b1"},
		{ID: "n2", BootID: "b2"},
		{ID: "n3", BootID: "b3"},
	}, 3, 12, 0, 0)
	h.joinNode(cluster.NodeRow{ID: "n4", BootID: "b4"})
	coord := &deathTimerCoordinator{MemCoordinator: h.coord, term: 1}
	var coordinator cluster.Coordinator = coord
	if unfenced {
		coordinator = h.coord
	}
	ctrl := cluster.NewController(coordinator, cluster.ControllerConfig{
		Clock:                   h.clk,
		DisablePrimaryRebalance: true,
		PrimaryShrinkFunc: func(context.Context, string, uint32, string, uint64, uint64) error {
			return nil
		},
	})
	return h, coord, ctrl
}

func TestReproH6Backdate(t *testing.T) {
	for _, delay := range []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			h, coord, ctrl := newReproH6Harness(t, false)
			coord.beforeSnapshot = func() {
				h.clk.Advance(delay)
				h.reportNodes()
			}
			h.stepWithTracking(ctrl)
			seen := h.clk.MonoNow()
			for len(h.movesStarted) == 0 && h.clk.MonoNow()-seen < time.Minute {
				h.clk.Advance(time.Second)
				h.reportNodes()
				h.stepWithTracking(ctrl)
			}
			require.NotEmpty(t, h.movesStarted)
			waited := h.clk.MonoNow() - seen
			t.Logf("first move %s after the pool was first seen healthy", waited)
			require.GreaterOrEqual(t, waited, cluster.DefaultReplicaRebalanceSettle)
		})
	}
}

func TestReproH6Turnover(t *testing.T) {
	for _, tc := range []struct {
		name     string
		newTerm  bool
		unfenced bool
	}{
		{name: "control_new_term", newTerm: true},
		{name: "same_term"},
		{name: "unfenced_zero_term", unfenced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, coord, ctrl := newReproH6Harness(t, tc.unfenced)
			h.reportNodes()
			h.stepWithTracking(ctrl)
			h.clk.Advance(time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
			require.Empty(t, h.movesStarted)
			coord.SetLeader(false)
			if tc.newTerm {
				coord.term++
			}
			coord.SetLeader(true)
			grace := h.coord.LeaderGraceUntil() - h.clk.MonoNow()
			h.clk.Advance(max(grace, cluster.DefaultReplicaRebalanceSettle) + time.Second)
			h.reportNodes()
			h.stepWithTracking(ctrl)
			t.Logf("grace %s, moves on the first step of the new leadership %d", grace, len(h.movesStarted))
			require.Empty(t, h.movesStarted)
		})
	}
}
