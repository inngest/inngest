package raftcoord

import (
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/metricstest"
	"github.com/stretchr/testify/require"
)

// TestControllerGauges stops the reports of one node.  the leader counts it
// as a dead node with seats, and every other node reports zeros.
func TestControllerGauges(t *testing.T) {
	const interval, timeout = 20 * time.Millisecond, 300 * time.Millisecond
	tc := newTestCluster(t, 3, interval, timeout)
	tc.setup()
	tc.startReports(interval, nil)
	tc.reported()
	lead := tc.leader()

	eventually(t, func() bool {
		g := lead.coord.controllerGauges(time.Now())
		return g.live == 3 && g.deadSeated == 0 && g.spare == 0 && g.withoutPrimary == 0 && g.liveReportAgeMax < timeout
	})
	for _, node := range tc.nodes {
		if node != lead {
			require.Equal(t, controllerGauges{}, node.coord.controllerGauges(time.Now()), "node %s is not the leader", node.id)
		}
	}

	var stopped *testNode
	for _, node := range tc.nodes {
		if node != lead {
			stopped = node
			break
		}
	}
	stopped.stopReports()
	eventually(t, func() bool {
		g := lead.coord.controllerGauges(time.Now())
		return g.live == 2 && g.deadSeated == 1 && g.withoutPrimary == 0 && g.reportAgeMax > timeout
	})
}

// TestCoordinatorMetrics reads what the coordinators of a cluster sent to the
// meter provider.  every tag is one of a short list of keys and carries no
// node name or address.
func TestCoordinatorMetrics(t *testing.T) {
	metricstest.Reader()
	const (
		gained  = "inngest_constraintstore_raft_leader_changes_total"
		applied = "inngest_constraintstore_table_commands_total"
		applies = "inngest_constraintstore_raft_applies_total"
		reports = "inngest_constraintstore_controller_reports_total"
	)
	beforeGained := metricstest.Sum(t, gained, map[string]string{"kind": "gained"})
	beforeInit := metricstest.Sum(t, applied, map[string]string{
		"kind":   "init",
		"result": "applied",
	})

	const interval, timeout = 20 * time.Millisecond, 300 * time.Millisecond
	tc := newTestCluster(t, 3, interval, timeout)
	tc.setup()
	tc.startReports(interval, nil)
	tc.reported()
	tc.leader()

	deadline := time.Now().Add(waitFor)
	for {
		ok := metricstest.Sum(t, gained, map[string]string{"kind": "gained"}) > beforeGained &&
			// every node applies the Init from the Raft log.
			metricstest.Sum(t, applied, map[string]string{
				"kind":   "init",
				"result": "applied",
			})-beforeInit == 3 &&
			metricstest.Sum(t, applies, map[string]string{"status": "ok"}) > 0 &&
			metricstest.Sum(t, reports, nil) > 0
		if ok {
			break
		}
		require.False(t, time.Now().After(deadline), "the coordinator metrics did not arrive")
		time.Sleep(50 * time.Millisecond)
	}
	require.Equal(t, int64(3), metricstest.Sum(t, "inngest_constraintstore_raft_voters_target", nil))
	require.Equal(t, int64(cluster.ProtocolVersion), metricstest.Sum(t, "inngest_constraintstore_protocol_max", nil))

	metricstest.CheckTags(t, "inngest_constraintstore_", []string{
		"status",
		"result",
		"kind",
		"role",
		"stage",
		"reason",
	}, []string{"n0", "n1", "n2", "raft-"})
}

func TestRoleOf(t *testing.T) {
	var roles []string
	for _, s := range raftRoles {
		roles = append(roles, roleOf(s))
	}
	require.Equal(t, []string{"follower", "candidate", "leader", "shutdown"}, roles)
	require.Equal(t, "leader", roleOf(raft.Leader))
}
