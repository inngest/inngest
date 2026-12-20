package admin

import (
	"bytes"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestWALStripeAdminReadiness(t *testing.T) {
	st := cluster.NodeStatus{
		TableVersion: 1, TotalShards: 2, MountedShards: 2, OpenPrimaries: 1, PrimariesByKind: map[string]int{"kv": 2},
		WAL: wal.Stats{Halted: true}, WALStripes: []wal.Stats{{RecordsWritten: 3}, {Halted: true}},
	}
	shards := []cluster.ShardDebug{
		{Role: "primary", ShardID: 1, Open: true},
		{Role: "primary", ShardID: 2, WALStripe: 1, WALHalted: true, Fenced: true, UnhealthyErr: "I/O error"},
	}
	ready, reason, details := defaultReadiness(st, shards, nil)
	require.True(t, ready, reason)
	require.Equal(t, []int{1}, details["halted_wal_stripes"])
	require.Equal(t, 2, details["wal_stripes"])

	shards[0].ApplyStalled = true
	ready, reason, _ = defaultReadiness(st, shards, nil)
	require.False(t, ready)
	require.Contains(t, reason, "apply is stalled")
	shards[0].ApplyStalled = false
	ready, reason, _ = defaultReadiness(st, shards[1:], nil)
	require.False(t, ready)
	require.Contains(t, reason, "all assigned shards")

	resp := StatusResponse{Status: st}
	res := ClusterStatusResult{Nodes: []NodeStatusView{{NodeID: "node", Status: &resp}}}
	var out bytes.Buffer
	require.NoError(t, RenderStatus(&out, resp, false))
	require.Contains(t, out.String(), "2 stripes")
	require.Contains(t, out.String(), "3 records")
	require.Contains(t, out.String(), "stripe 1")
	out.Reset()
	require.NoError(t, RenderClusterStatus(&out, res, false))
	require.Contains(t, out.String(), "wal_degraded (1/2 halted)")
	out.Reset()
	require.NoError(t, RenderShard(&out, ShardDebugResponse{Shard: shards[1]}, false))
	require.Contains(t, out.String(), "1 (halted=yes)")

	st.WALStripes[0].Halted = true
	ready, reason, _ = defaultReadiness(st, shards, nil)
	require.False(t, ready)
	require.Equal(t, "shared WAL is halted", reason)
	out.Reset()
	require.NoError(t, RenderClusterStatus(&out, res, false))
	require.Contains(t, out.String(), "wal_halted")
	st.WALStripes = nil
	ready, reason, _ = defaultReadiness(st, shards, nil)
	require.False(t, ready)
	require.Equal(t, "shared WAL is halted", reason)
}
