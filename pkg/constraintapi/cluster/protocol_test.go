package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/metricstest"
	"github.com/stretchr/testify/require"
)

// oldRelease and newRelease are the ranges of two releases in one cluster
// during a rolling deploy.
var (
	oldRelease = ProtocolRange{
		Min: 1,
		Max: ProtocolVersion,
	}
	newRelease = ProtocolRange{
		Min: 1,
		Max: FutureVersion,
	}
)

func TestProtocolRange(t *testing.T) {
	var zero ProtocolRange
	require.True(t, zero.Speaks(1))
	require.False(t, zero.Speaks(2))
	require.Equal(t, "1", zero.String())
	require.Equal(t, Protocols(), zero.orBinary())
	require.Equal(t, ProtocolVersion, Protocols().High())
	require.Equal(t, max(ProtocolVersion-1, 1), Protocols().Low())

	r := ProtocolRange{
		Min: 2,
		Max: 3,
	}
	require.False(t, r.Speaks(1))
	require.True(t, r.Speaks(3))
	require.Equal(t, "2-3", r.String())
	require.Equal(t, r, r.orBinary())
}

// TestDecodeCommandIsStrict decodes commands with a field or a kind that
// this release does not know.  every one is an error, because a node that
// dropped the field would apply a different command than the others.
func TestDecodeCommandIsStrict(t *testing.T) {
	for _, cmd := range []Command{
		RegisterNode{
			ID:        "a",
			Addr:      "a-addr",
			BootID:    "a-boot",
			Protocols: newRelease,
		},
		SetProtocol{Version: 2},
		FutureSetAddr{
			Node: "a",
			Addr: "x",
		},
	} {
		b, err := EncodeCommand(cmd)
		require.NoError(t, err)
		got, err := DecodeCommand(b)
		require.NoError(t, err)
		require.Equal(t, cmd, got)
	}

	for name, b := range map[string]string{
		"unknown field":          `{"type":"register_node","cmd":{"ID":"a","BootID":"b","Weight":3}}`,
		"unknown nested field":   `{"type":"register_node","cmd":{"ID":"a","BootID":"b","Protocols":{"Min":1,"Pref":2}}}`,
		"unknown envelope field": `{"type":"set_protocol","cmd":{"Version":2},"v":2}`,
		"unknown kind":           `{"type":"split_shard","cmd":{}}`,
		"bytes after the value":  `{"type":"set_protocol","cmd":{"Version":2}} {}`,
	} {
		_, err := DecodeCommand([]byte(b))
		require.Error(t, err, name)
	}
}

// TestDecodeTableIsStrict decodes a table with a field that this release
// does not know at each level of the table.
func TestDecodeTableIsStrict(t *testing.T) {
	tbl := newTable(t, 2)
	tbl.Protocol = 1
	b, err := json.Marshal(tbl)
	require.NoError(t, err)
	got, err := DecodeTable(b)
	require.NoError(t, err)
	require.Equal(t, tbl, got)

	for name, b := range map[string]string{
		"table":     `{"Version":1,"Owner":"x"}`,
		"node":      `{"Nodes":{"a":{"Addr":"x","Zone":"y"}}}`,
		"protocols": `{"Nodes":{"a":{"Protocols":{"Max":2,"Pref":2}}}}`,
		"shard row": `{"Shards":[{"Primary":"a","Leader":"a"}]}`,
	} {
		_, err := DecodeTable([]byte(b))
		require.Error(t, err, name)
	}
}

func TestTableSetProtocol(t *testing.T) {
	tbl := &Table{}
	require.NoError(t, tbl.Apply(RegisterNode{
		ID:        "new",
		BootID:    "new-boot",
		Protocols: newRelease,
	}))
	require.NoError(t, tbl.Apply(RegisterNode{
		ID:        "old",
		BootID:    "old-boot",
		Protocols: oldRelease,
	}))
	require.Equal(t, 1, tbl.ActiveProtocol())
	if tbl.ActiveProtocol() < ProtocolVersion {
		require.NoError(t, tbl.Apply(SetProtocol{Version: ProtocolVersion}))
	}

	// the old node blocks the raise.
	requireRejected(t, tbl, SetProtocol{Version: FutureVersion})
	_, ok := PlanProtocol(tbl, FutureVersion)
	require.False(t, ok)
	// a command of the next version cannot apply before the raise.
	requireRejected(t, tbl, FutureSetAddr{
		Node: "new",
		Addr: "x",
	})

	require.NoError(t, tbl.Apply(ReplaceNode{
		Old: "old",
		New: "new",
	}))
	_, ok = PlanProtocol(tbl, tbl.ActiveProtocol())
	require.False(t, ok, "the limit stops the raise")
	cmd, ok := PlanProtocol(tbl, FutureVersion)
	require.True(t, ok)
	require.Equal(t, SetProtocol{Version: FutureVersion}, cmd)
	require.NoError(t, tbl.Apply(cmd))
	require.Equal(t, FutureVersion, tbl.ActiveProtocol())
	_, ok = PlanProtocol(tbl, FutureVersion)
	require.False(t, ok, "the version is already active")
	requireRejected(t, tbl, SetProtocol{Version: ProtocolVersion})

	require.NoError(t, tbl.Apply(FutureSetAddr{
		Node: "new",
		Addr: "x",
	}))
	require.Equal(t, "x", tbl.Nodes["new"].Addr)

	// a node of the old release cannot register after the raise.
	before := tbl.Clone()
	err := tbl.Apply(RegisterNode{
		ID:        "late",
		BootID:    "late-boot",
		Protocols: oldRelease,
	})
	require.ErrorIs(t, err, ErrUnsupportedProtocol)
	require.ErrorIs(t, err, ErrRejected)
	require.Equal(t, before, tbl)
}

func TestCheckSend(t *testing.T) {
	require.NoError(t, checkSend(Hello{}, oldRelease, newRelease))
	require.NoError(t, checkSend(FutureMessage{}, newRelease, newRelease))
	require.ErrorIs(t, checkSend(FutureMessage{}, newRelease, oldRelease), errPeerProtocol)
	require.ErrorIs(t, checkSend(FutureMessage{}, oldRelease, newRelease), errPeerProtocol)
	onlyFuture := ProtocolRange{
		Min: FutureVersion,
		Max: FutureVersion,
	}
	require.ErrorIs(t, checkSend(Hello{}, oldRelease, onlyFuture), errPeerProtocol, "no version in common")
}

// TestNodeDialChecksProtocol opens streams from a node of the next release
// to a node of each release.  a stream that starts with a message of the
// next version goes only to the node that speaks it.
func TestNodeDialChecksProtocol(t *testing.T) {
	network := NewMemNetwork()
	co := NewMemCoordinator(testHeartbeatInterval, time.Second)
	t.Cleanup(func() { _ = co.Close() })
	start := func(name string, r ProtocolRange) *Node {
		cfg := testNodeConfig(name, network.Transport(name), co.Node(name))
		cfg.Protocols = r
		n, err := NewNode(cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })
		return n
	}
	a := start("a", newRelease)
	start("old", oldRelease)
	start("new", newRelease)
	eventually(t, 5*time.Second, func() bool {
		return len(a.Table().Nodes) == 3
	}, "the nodes did not register")
	require.Equal(t, oldRelease, a.Table().Nodes["old"].Protocols)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := a.call(ctx, "old", FutureMessage{})
	require.ErrorIs(t, err, errPeerProtocol)
	// the node of the next release gets the stream.  it has no handler for
	// the message and closes the stream.
	_, err = a.call(ctx, "new", FutureMessage{})
	require.Error(t, err)
	require.False(t, errors.Is(err, errPeerProtocol), "%v", err)
}

// TestNodeRefusedAtRegistration starts a node of the old release after the
// table raised the version.  the node stops and says why.
func TestNodeRefusedAtRegistration(t *testing.T) {
	metricstest.Reader()
	const stops = "inngest_constraintstore_fail_stops_total"
	registration := map[string]string{"reason": "registration"}
	before := metricstest.Sum(t, stops, registration)
	network := NewMemNetwork()
	co := NewMemCoordinator(testHeartbeatInterval, time.Second)
	t.Cleanup(func() { _ = co.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, co.Node("a").Propose(ctx, RegisterNode{
		ID:        "a",
		BootID:    "a-boot",
		Protocols: newRelease,
	}))
	require.NoError(t, co.Node("a").Propose(ctx, SetProtocol{Version: FutureVersion}))

	cfg := testNodeConfig("old", network.Transport("old"), co.Node("old"))
	cfg.Protocols = oldRelease
	n, err := NewNode(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	eventually(t, 5*time.Second, func() bool {
		return n.Refused() != nil
	}, "the table did not refuse the node")
	require.ErrorIs(t, n.Refused(), ErrUnsupportedProtocol)
	require.False(t, n.Removed())
	tbl, _ := co.Node("a").Table()
	require.NotContains(t, tbl.Nodes, "old")
	// the node sends its counters when it closes.
	eventually(t, 5*time.Second, func() bool {
		return metricstest.Sum(t, stops, registration) == before+1
	}, "the stop was not counted")
}

// TestClientChecksProtocol opens a stream from a client of each release to
// a node that speaks only the next version.  the old client does not dial,
// and the new one does.
func TestClientChecksProtocol(t *testing.T) {
	network := NewMemNetwork()
	_, err := network.Transport("node").Listen("node", NewMux().Accept)
	require.NoError(t, err)
	next := ProtocolRange{
		Min: FutureVersion,
		Max: FutureVersion,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, tc := range []struct {
		client ProtocolRange
		dials  bool
	}{
		{
			client: oldRelease,
			dials:  false,
		},
		{
			client: newRelease,
			dials:  true,
		},
	} {
		c, err := NewClient(ClientConfig{
			Transport: network.Transport("client"),
			Seeds:     []string{"node"},
			Protocols: tc.client,
		})
		require.NoError(t, err)
		_, err = c.stream(ctx, "node", next)
		if !tc.dials {
			require.ErrorIs(t, err, errPeerProtocol)
			require.NoError(t, c.Close())
			continue
		}
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}
}
