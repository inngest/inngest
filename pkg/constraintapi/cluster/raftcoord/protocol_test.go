package raftcoord

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/metricstest"
	"github.com/stretchr/testify/require"
)

// newSingle returns the coordinator of a cluster of one node once it leads.
func newSingle(t *testing.T) *Coordinator {
	t.Helper()
	tc := newTestCluster(t, 1, 20*time.Millisecond, 300*time.Millisecond)
	return tc.leader().coord
}

func requireStopped(t *testing.T, c *Coordinator, text string) {
	t.Helper()
	select {
	case <-c.Failed():
	case <-time.After(waitFor):
		t.Fatal("the coordinator did not stop")
	}
	require.ErrorContains(t, c.Err(), text)
	eventually(t, func() bool {
		return c.raft().State() == raft.Shutdown
	})
}

// TestApplyStopsOnUndecodableCommand gives the state machine Raft log
// entries that this release cannot read.  the coordinator stops, and its
// table does not change after that, also for a command it can read.
func TestApplyStopsOnUndecodableCommand(t *testing.T) {
	for name, data := range map[string]string{
		"unknown kind":  `{"type":"split_shard","cmd":{"Shard":1}}`,
		"unknown field": `{"type":"register_node","cmd":{"ID":"a","BootID":"b","Zone":"z"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newSingle(t)
			require.NoError(t, c.Err())
			before, _ := c.Table()
			f := (*fsm)(c)
			res := f.Apply(&raft.Log{
				Index: 9,
				Data:  []byte(data),
			})
			require.Error(t, res.(error))
			requireStopped(t, c, "Raft log entry 9")

			valid, err := cluster.EncodeCommand(cluster.RegisterNode{
				ID:     "a",
				BootID: "a-boot",
			})
			require.NoError(t, err)
			require.Error(t, f.Apply(&raft.Log{
				Index: 10,
				Data:  valid,
			}).(error))
			after, _ := c.Table()
			require.Same(t, before, after)
		})
	}
}

// TestRejectedCommandDoesNotStop proposes a command that the table rejects.
// every node rejects it the same way, so the coordinator goes on.
func TestRejectedCommandDoesNotStop(t *testing.T) {
	c := newSingle(t)
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	err := c.Propose(ctx, cluster.ShrinkInSync{
		Shard: 3,
		Node:  "a",
	})
	require.ErrorIs(t, err, cluster.ErrRejected)
	require.NoError(t, c.Err())
	require.NoError(t, c.Propose(ctx, cluster.RegisterNode{
		ID:     "a",
		BootID: "a-boot",
	}))
}

// TestRestoreStops gives the state machine snapshots that this release
// cannot follow.  the coordinator stops instead of serving a table that
// differs from the others.
func TestRestoreStops(t *testing.T) {
	for name, tc := range map[string]struct {
		snapshot string
		text     string
	}{
		"unknown field": {
			snapshot: `{"Version":3,"Nodes":{"a":{"Addr":"x","Zone":"y"}}}`,
			text:     "snapshot",
		},
		"newer protocol": {
			snapshot: fmt.Sprintf(`{"Version":3,"Protocol":%d}`, cluster.ProtocolVersion+1),
			text:     "the cluster uses protocol version",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newSingle(t)
			_ = (*fsm)(c).Restore(io.NopCloser(strings.NewReader(tc.snapshot)))
			requireStopped(t, c, tc.text)
		})
	}
}

// TestRestoreReadsSnapshot checks that a snapshot of this release restores
// with no stop.
func TestRestoreReadsSnapshot(t *testing.T) {
	c := newSingle(t)
	require.NoError(t, (*fsm)(c).Restore(io.NopCloser(strings.NewReader(`{"Version":3,"Protocol":1}`))))
	require.NoError(t, c.Err())
	tbl, _ := c.Table()
	require.Equal(t, uint64(3), tbl.Version)
}

// TestRaiseAboveReleaseStops raises the active version above the newest
// version of this release.  the command applies, and then the coordinator
// stops, because the next command can be one it cannot read.
func TestRaiseAboveReleaseStops(t *testing.T) {
	metricstest.Reader()
	const stops = "inngest_constraintstore_fail_stops_total"
	protocol := map[string]string{"reason": failProtocol}
	before := metricstest.Sum(t, stops, protocol)
	c := newSingle(t)
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	next := cluster.ProtocolVersion + 1
	require.NoError(t, c.Propose(ctx, cluster.RegisterNode{
		ID:     "a",
		BootID: "a-boot",
		Protocols: cluster.ProtocolRange{
			Min: cluster.ProtocolVersion,
			Max: next,
		},
	}))
	require.NoError(t, c.Propose(ctx, cluster.SetProtocol{Version: next}))
	requireStopped(t, c, fmt.Sprintf("the cluster uses protocol version %d", next))
	tbl, _ := c.Table()
	require.Equal(t, next, tbl.ActiveProtocol())
	eventually(t, func() bool {
		return metricstest.Sum(t, stops, protocol) == before+1
	})
	require.Equal(t, int64(next), metricstest.Sum(t, "inngest_constraintstore_protocol_active", nil))
}

// TestReplyKeepsUnsupportedProtocol sends the refusal of a registration
// through a Reply.  the node that forwarded the registration sees the
// refusal and stops.
func TestReplyKeepsUnsupportedProtocol(t *testing.T) {
	err := fmt.Errorf("%w.  node %q speaks 1", cluster.ErrUnsupportedProtocol, "a")
	got := replyOf(err).err()
	require.ErrorIs(t, got, cluster.ErrUnsupportedProtocol)
	require.ErrorIs(t, got, cluster.ErrRejected)
	require.Equal(t, err.Error(), got.Error())
}

// TestSnapshotFailsAfterFailStop checks that fsm.Snapshot refuses to persist
// a frozen/stale table once the coordinator has fail-stopped.
func TestSnapshotFailsAfterFailStop(t *testing.T) {
	c := newSingle(t)
	f := (*fsm)(c)
	res := f.Apply(&raft.Log{
		Index: 9,
		Data:  []byte(`{"type":"split_shard","cmd":{"Shard":1}}`),
	})
	require.Error(t, res.(error))
	requireStopped(t, c, "Raft log entry 9")

	snap, err := f.Snapshot()
	require.Nil(t, snap)
	require.ErrorIs(t, err, c.Err())
}

// TestNewShutsDownRaftOnSnapshotProtocolFailStop checks that when a node on an
// older protocol release restarts against a snapshot with a higher active
// protocol version, New() shuts down the Raft instance instead of leaving a
// fail-stopped voter running.
func TestNewShutsDownRaftOnSnapshotProtocolFailStop(t *testing.T) {
	dir := t.TempDir()
	tr := cluster.NewMemNetwork().Transport("a")
	next := cluster.ProtocolVersion + 1

	start := func(protocols cluster.ProtocolRange) (*Coordinator, func()) {
		mux := cluster.NewMux()
		ln, err := tr.Listen("a", mux.Accept)
		require.NoError(t, err)
		_, rtr := raft.NewInmemTransport("a-raft")
		c, err := New(Config{
			ID:        "a",
			Addr:      "a",
			DataDir:   dir,
			Protocols: protocols,
			Peers: []Peer{{
				ID:       "a",
				RaftAddr: "a-raft",
				Addr:     "a",
				Voter:    true,
			}},
			Transport:         tr,
			Mux:               mux,
			RaftTransport:     rtr,
			HeartbeatInterval: 20 * time.Millisecond,
			HeartbeatTimeout:  200 * time.Millisecond,
			tune:              fastRaft,
		})
		require.NoError(t, err)
		return c, func() {
			_ = c.Close()
			_ = ln.Close()
		}
	}

	// Start with protocol 1..next, raise protocol to next, and take a snapshot.
	c1, stop1 := start(cluster.ProtocolRange{Min: cluster.ProtocolVersion, Max: next})
	eventually(t, func() bool { return c1.Leader() == "a" })
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	require.NoError(t, c1.Propose(ctx, cluster.RegisterNode{
		ID:        "a",
		BootID:    "a-boot",
		Protocols: cluster.ProtocolRange{Min: cluster.ProtocolVersion, Max: next},
	}))
	require.NoError(t, c1.Propose(ctx, cluster.SetProtocol{Version: next}))
	require.NoError(t, c1.raft().Snapshot().Error())
	stop1()

	// Restart on the same DataDir speaking only protocol 1.
	c2, stop2 := start(cluster.ProtocolRange{Min: cluster.ProtocolVersion, Max: cluster.ProtocolVersion})
	t.Cleanup(stop2)

	requireStopped(t, c2, fmt.Sprintf("the cluster uses protocol version %d", next))
	require.Equal(t, raft.Shutdown, c2.raft().State(), "fail-stopped Raft instance must be shut down")
}
