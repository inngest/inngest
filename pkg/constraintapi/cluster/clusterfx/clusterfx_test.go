package clusterfx

import (
	"context"
	"errors"
	"os"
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

// TestFirstSignalDrains stops one of three nodes with one signal.  run
// returns nil only when the drain moved every primary seat and left every
// in-sync set, and the other nodes then see that.  two nodes stay, so they
// keep a Raft majority and see the last command of the drain also when the
// drained node was the Raft leader.
func TestFirstSignalDrains(t *testing.T) {
	cfgs := testConfigs(t, 3, 3, 3, 2)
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

// TestPprof starts two clusters of one node, one with /debug/pprof and one
// without.  only the first one serves it.
func TestPprof(t *testing.T) {
	cfgs := testConfigs(t, 2, 1, 1, 1)
	cfgs[0].Pprof = true
	cfgs[0].Seeds = cfgs[0].Seeds[:1]
	cfgs[1].Seeds = cfgs[1].Seeds[1:]
	on := startNode(t, cfgs[0])
	off := startNode(t, cfgs[1])
	require.Eventually(t, func() bool {
		return on.probe("/health") == "" && off.probe("/health") == ""
	}, testWait, 10*time.Millisecond, "the health servers did not start")

	require.Empty(t, on.probe("/debug/pprof/"))
	require.Empty(t, on.probe("/debug/pprof/cmdline"))
	require.Equal(t, "404 404 page not found", off.probe("/debug/pprof/"))
}

// TestSingleSignalNeverCutsDrain sends a real SIGTERM to Run and verifies
// that a single OS signal always enters Drain() instead of triggering
// cutDrain() through a duplicate signal.Notify registration.
func TestSingleSignalNeverCutsDrain(t *testing.T) {
	for i := range 3 {
		cfg := testConfigs(t, 1, 1, 1, 1)[0]
		cfg.AckTimeout = 30 * time.Second
		cfg.DrainTimeout = time.Minute

		done := make(chan error, 1)
		go func() {
			done <- Run(context.Background(), cfg)
		}()
		n := &testNode{
			t:    t,
			cfg:  cfg,
			name: cfg.NamePrefix,
		}
		waitReady(t, "start", []*testNode{n})

		// First SIGTERM must start Drain and NOT cut it.
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		require.Eventually(t, func() bool {
			return n.probe("/ready") == "503 the node drains"
		}, testWait, 10*time.Millisecond, "iteration %d: first SIGTERM did not enter drain", i)

		select {
		case err := <-done:
			t.Fatalf("iteration %d: Run exited after a single SIGTERM (cutDrain triggered): %v", i, err)
		case <-time.After(150 * time.Millisecond):
		}

		// Second SIGTERM cuts the drain and stops Run promptly.
		cut := time.Now()
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		select {
		case err := <-done:
			require.NoError(t, err, "iteration %d", i)
		case <-time.After(testWait):
			t.Fatalf("iteration %d: Run did not stop after second SIGTERM", i)
		}
		require.Less(t, time.Since(cut), 5*time.Second, "iteration %d: second SIGTERM did not cut drain", i)
	}
}
