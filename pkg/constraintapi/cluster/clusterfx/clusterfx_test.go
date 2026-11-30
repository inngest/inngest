package clusterfx

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// TestSecondSignalCutsTheDrain stops a node whose drain cannot end.  the
// node is the only replica of its shard, so the drain waits two ack
// timeouts for a follower.  a second signal ends the drain at once.
func TestSecondSignalCutsTheDrain(t *testing.T) {
	cfg := testConfigs(t, 1, 1, 1, 1)[0]
	cfg.AckTimeout = 30 * time.Second
	cfg.DrainTimeout = time.Minute
	n := startNode(t, cfg)
	waitReady(t, "start", []*testNode{n})

	n.signals <- syscall.SIGTERM
	require.Eventually(t, func() bool {
		return n.probe("/ready") == "503 the node drains"
	}, testWait, 10*time.Millisecond, "the first signal did not start the drain")
	cut := time.Now()
	n.signals <- syscall.SIGTERM
	require.NoError(t, n.wait())
	require.Less(t, time.Since(cut), 5*time.Second, "the second signal did not cut the drain")
	require.NotEmpty(t, n.probe("/health"), "the health server still answers")
}

// TestFirstSignalDrains stops one of two nodes with one signal.  run returns
// nil only when the drain moved every primary seat and left every in-sync
// set, and the other node then sees that.
func TestFirstSignalDrains(t *testing.T) {
	cfgs := testConfigs(t, 2, 2, 2, 2)
	var nodes []*testNode
	for _, cfg := range cfgs {
		nodes = append(nodes, startNode(t, cfg))
	}
	waitReady(t, "start", nodes)

	require.NoError(t, nodes[0].stop(1))
	waitDrained(t, "drain", nodes[1:], nodes[0].name)
}

// TestReplacedNodeExits drains a node and gives its seats to a spare
// through the admin client.  run of the replaced node returns ErrReplaced.
func TestReplacedNodeExits(t *testing.T) {
	cfgs := testConfigs(t, 3, 2, 2, 2)
	a := startNode(t, cfgs[0])
	b := startNode(t, cfgs[1])
	waitReady(t, "start", []*testNode{a, b})
	spare := startNode(t, cfgs[2])
	require.Eventually(t, func() bool {
		return spare.probe("/ready") == "503 the node has no seat"
	}, testWait, 10*time.Millisecond, "the spare did not register")

	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cl := admin.NewClient(tcp.New(), seedsOf([]*testNode{a, b, spare}))
	require.NoError(t, cl.Drain(ctx, a.name, 0))
	var err error
	require.Eventually(t, func() bool {
		err = cl.Replace(ctx, a.name, spare.name)
		return !errors.Is(err, cluster.ErrUnavailable)
	}, testWait, 10*time.Millisecond)
	require.NoError(t, err)

	require.ErrorIs(t, a.wait(), ErrReplaced)
	waitReady(t, "replace", []*testNode{b, spare})
}

// TestModuleInAnApp runs the module in an Fx app with servicefx.Module and
// one more task, as a server that embeds the store does.
func TestModuleInAnApp(t *testing.T) {
	cfg := testConfigs(t, 1, 1, 1, 1)[0]
	var store *Store
	other := make(chan struct{})
	app := fx.New(
		fx.NopLogger,
		Module(cfg),
		servicefx.ProvideTasks(func(s *Store) servicefx.Task {
			return servicefx.Task{
				Name: "other",
				Run: func(ctx context.Context) error {
					close(other)
					<-ctx.Done()
					return nil
				},
			}
		}),
		servicefx.Module(t.Context()),
		fx.Populate(&store),
	)
	require.NoError(t, app.Err())
	require.Nil(t, store.Node())
	require.NoError(t, app.Start(t.Context()))
	<-other
	require.NotNil(t, store.Node())
	require.NotNil(t, store.Coordinator())
	n := &testNode{
		t:    t,
		cfg:  cfg,
		name: store.Name(),
	}
	waitReady(t, "start", []*testNode{n})
	// the only node of a cluster has no follower to take its seats, so the
	// drain fails and the stop reports it.
	require.ErrorContains(t, app.Stop(t.Context()), "no in-sync follower")
	require.NotEmpty(t, n.probe("/health"))
}

func TestUnready(t *testing.T) {
	tbl := &cluster.Table{
		Nodes: map[string]cluster.NodeInfo{
			"a": {
				BootID: "a1",
			},
			"b": {
				BootID: "b1",
			},
			"c": {
				BootID: "c1",
			},
		},
		Shards: []cluster.ShardRow{
			{
				Primary:  "a",
				Replicas: []string{"a", "b"},
				InSync:   []string{"a", "b"},
			},
			{
				Primary:  "b",
				Replicas: []string{"b", "a"},
				InSync:   []string{"b"},
			},
		},
	}
	tests := []struct {
		name       string
		st         cluster.NodeStatus
		tbl        *cluster.Table
		voters     int
		wantVoters int
		want       string
	}{
		{
			name: "ready",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     3,
			wantVoters: 3,
		},
		{
			name: "voter check skipped",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl: tbl,
		},
		{
			name: "replaced",
			st: cluster.NodeStatus{
				Name:    "b",
				BootID:  "b1",
				Removed: true,
			},
			tbl:  tbl,
			want: "the node was replaced",
		},
		{
			name: "draining",
			st: cluster.NodeStatus{
				Name:     "b",
				BootID:   "b1",
				Draining: true,
			},
			tbl:  tbl,
			want: "the node drains",
		},
		{
			name: "other boot ID",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b2",
			},
			tbl:  tbl,
			want: "the node is not registered",
		},
		{
			name: "no table",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			want: "the node is not registered",
		},
		{
			name: "no shards",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl: &cluster.Table{
				Nodes: tbl.Nodes,
			},
			want: "the table has no shards",
		},
		{
			name: "no seat",
			st: cluster.NodeStatus{
				Name:   "c",
				BootID: "c1",
			},
			tbl:  tbl,
			want: "the node has no seat",
		},
		{
			name: "out of sync",
			st: cluster.NodeStatus{
				Name:   "a",
				BootID: "a1",
			},
			tbl:  tbl,
			want: "the node is not in sync in shard 1",
		},
		{
			name: "too few voters",
			st: cluster.NodeStatus{
				Name:   "b",
				BootID: "b1",
			},
			tbl:        tbl,
			voters:     2,
			wantVoters: 3,
			want:       "Raft has 2 of 3 voters",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, Unready(tt.st, tt.tbl, tt.voters, tt.wantVoters))
		})
	}
}
