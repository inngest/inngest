package clusterfx

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/stretchr/testify/require"
)

// oldRelease and newRelease are the ranges of two releases.  the new release
// speaks the version after this one.
var (
	oldRelease = cluster.ProtocolRange{
		Min: cluster.ProtocolVersion,
		Max: cluster.ProtocolVersion,
	}
	newRelease = cluster.ProtocolRange{
		Min: cluster.ProtocolVersion,
		Max: cluster.ProtocolVersion + 1,
	}
)

// activeProtocol returns the active protocol version in the table of the
// first of nodes that answers.
func activeProtocol(t *testing.T, nodes []*testNode) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return tableOf(ctx, t, nodes).ActiveProtocol()
}

// TestOldReleaseExitsAfterRaise starts a node of the new release, which
// raises the version, and then a node of the old release.  run of the old
// node returns ErrIncompatible, and the node of the new release stays ready.
func TestOldReleaseExitsAfterRaise(t *testing.T) {
	cfgs := testConfigs(t, 2, 1, 1, 1)
	cfgs[0].protocols = newRelease
	cfgs[1].protocols = oldRelease
	a := startNode(t, cfgs[0])
	waitReady(t, "start", []*testNode{a})
	require.Eventually(t, func() bool {
		return activeProtocol(t, []*testNode{a}) == newRelease.Max
	}, testWait, 10*time.Millisecond, "the leader did not raise the version")

	old := startNode(t, cfgs[1])
	require.ErrorIs(t, old.wait(), ErrIncompatible)
	waitReady(t, "after the old node", []*testNode{a})
}

// TestPinKeepsRollbackPossible starts a node of the new release with
// MaxActiveProtocol at the current version.  the version stays, and a node
// of the old release registers.
func TestPinKeepsRollbackPossible(t *testing.T) {
	cfgs := testConfigs(t, 2, 1, 1, 1)
	cfgs[0].protocols = newRelease
	cfgs[0].MaxActiveProtocol = cluster.ProtocolVersion
	cfgs[1].protocols = oldRelease
	a := startNode(t, cfgs[0])
	waitReady(t, "start", []*testNode{a})
	time.Sleep(time.Second)
	require.Equal(t, cluster.ProtocolVersion, activeProtocol(t, []*testNode{a}))

	old := startNode(t, cfgs[1])
	require.Eventually(t, func() bool {
		return old.probe("/ready") == "503 the node has no seat"
	}, testWait, 10*time.Millisecond, "the node of the old release did not register")
	require.Equal(t, cluster.ProtocolVersion, activeProtocol(t, []*testNode{a, old}))
}
