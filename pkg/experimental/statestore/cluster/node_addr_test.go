package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveNodeAddr(t *testing.T) {
	tbl := &Table{Nodes: map[string]NodeRow{
		"a": {Addr: "table-addr", RetiredBootIDs: []string{"old"}},
		"b": {},
	}}
	client := &Client{}
	node := &Node{cfg: NodeConfig{NodeID: "a", Addr: "local-addr"}}
	replica := &Replica{}
	require.Equal(t, "a", client.resolveNodeAddr(nil, "a"))
	require.Equal(t, "b", client.resolveNodeAddr(tbl, "b"))
	require.Equal(t, "c", client.resolveNodeAddr(tbl, "c"))
	require.Equal(t, "local-addr", node.resolveNodeAddr(nil, "a"))
	require.Equal(t, "b", node.resolveNodeAddr(tbl, "b"))
	require.Equal(t, "a", replica.resolveNodeAddr("a"))
	replica.primarySnap.Store(&replicaPrimarySnap{table: tbl})

	var clientAddr, nodeAddr, replicaAddr string
	allocs := testing.AllocsPerRun(100, func() {
		clientAddr = client.resolveNodeAddr(tbl, "a")
		nodeAddr = node.resolveNodeAddr(tbl, "a")
		replicaAddr = replica.resolveNodeAddr("a")
	})
	require.Equal(t, "table-addr", clientAddr)
	require.Equal(t, "table-addr", nodeAddr)
	require.Equal(t, "table-addr", replicaAddr)
	require.Zero(t, allocs)

	replica.cfg.ResolveAddr = func(string) string { return "override" }
	require.Equal(t, "override", replica.resolveNodeAddr("a"))
}
