package clusterfx

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestValidateBootstrapExpectNeedsPeersOrJoin checks that a voter node which
// expects more than one bootstrap voter also names how to find them.  without
// Peers or Join each such node bootstraps a cluster of one voter, and the
// nodes form as many separate clusters as there are nodes.
func TestValidateBootstrapExpectNeedsPeersOrJoin(t *testing.T) {
	base := func(t *testing.T) Config {
		return Config{
			NodeID:            "node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			HTTPAddr:          "127.0.0.1:8080",
			DataDir:           t.TempDir(),
			ShardCount:        4,
			IdemShardCount:    2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
		}
	}
	threePeers := []PeerConfig{
		{
			ID:       "node-1",
			RaftAddr: "127.0.0.1:9002",
			Addr:     "127.0.0.1:9001",
			Voter:    true,
		},
		{
			ID:       "node-2",
			RaftAddr: "127.0.0.2:9002",
			Addr:     "127.0.0.2:9001",
			Voter:    true,
		},
		{
			ID:       "node-3",
			RaftAddr: "127.0.0.3:9002",
			Addr:     "127.0.0.3:9001",
			Voter:    true,
		},
	}

	cases := []struct {
		name   string
		edit   func(*Config)
		reject bool
	}{
		{
			name: "expect 3 with no peers and no join",
			edit: func(c *Config) {
				c.BootstrapExpect = 3
			},
			reject: true,
		},
		{
			name: "expect 2 with no peers and no join",
			edit: func(c *Config) {
				c.BootstrapExpect = 2
			},
			reject: true,
		},
		{
			name: "expect 3 with no peers, no join, and no shards",
			edit: func(c *Config) {
				c.BootstrapExpect = 3
				c.ShardCount = 0
				c.IdemShardCount = 0
			},
			reject: true,
		},
		{
			name: "expect 3 with join",
			edit: func(c *Config) {
				c.BootstrapExpect = 3
				c.Join = []string{"statestore-headless.default.svc:9001"}
			},
		},
		{
			name: "expect 3 with three peers",
			edit: func(c *Config) {
				c.BootstrapExpect = 3
				c.Peers = threePeers
			},
		},
		{
			name: "expect 1 with no peers and no join",
			edit: func(c *Config) {
				c.BootstrapExpect = 1
			},
		},
		{
			name: "expect 0 with no peers and no join",
			edit: func(c *Config) {
				c.BootstrapExpect = 0
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base(t)
			tc.edit(&cfg)
			err := cfg.Validate()
			if tc.reject {
				require.ErrorContains(t, err, "BootstrapExpect")
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestBuildRaftPeersJoinGivesNoPeers checks that a node with Join and no
// Peers gives the coordinator no Peers.  a Peers list with only this node
// sets the voter target in the routing table to 1 when this node proposes
// CmdInit.
func TestBuildRaftPeersJoinGivesNoPeers(t *testing.T) {
	cfg := Config{
		NodeID:   "node-1",
		RaftAddr: "127.0.0.1:9002",
		Join:     []string{"seeds.statestore.local:9001"},
	}
	s := &Store{cfg: cfg}
	require.Nil(t, s.buildRaftPeers("127.0.0.1:9001"), "a node with Join must find its peers through discovery")

	cfg.Join = nil
	s = &Store{cfg: cfg}
	require.Len(t, s.buildRaftPeers("127.0.0.1:9001"), 1, "a node without Join and Peers bootstraps alone")
}

// TestValidateRejectsAtInNodeID checks that Validate refuses '@' in NodeID
// and in a peer ID.  a Raft server ID is the node ID, '@' and the store
// generation, so '@' in a node ID makes the node ID of a server unknown.
func TestValidateRejectsAtInNodeID(t *testing.T) {
	base := Config{
		NodeID:            "node-1",
		BindAddr:          "127.0.0.1:9001",
		RaftAddr:          "127.0.0.1:9002",
		HTTPAddr:          "127.0.0.1:8080",
		DataDir:           t.TempDir(),
		ShardCount:        4,
		IdemShardCount:    2,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
	}
	require.NoError(t, base.Validate())

	cfg := base
	cfg.NodeID = "node@1"
	require.ErrorContains(t, cfg.Validate(), "must not contain '@'")

	cfg = base
	cfg.Peers = []PeerConfig{
		{
			ID:       "node-1",
			RaftAddr: "127.0.0.1:9002",
			Addr:     "127.0.0.1:9001",
			Voter:    true,
		},
		{
			ID:       "node@2",
			RaftAddr: "127.0.0.2:9002",
			Addr:     "127.0.0.2:9001",
			Voter:    true,
		},
	}
	require.ErrorContains(t, cfg.Validate(), "must not contain '@'")
}

// TestValidateStaticPeersRequireRemoteAddr checks that a static Peers
// bootstrap, with Join empty and NoBootstrap false, needs Addr on each remote
// peer.  Addr can be empty on this node, or when Join or NoBootstrap is set.
func TestValidateStaticPeersRequireRemoteAddr(t *testing.T) {
	base := func(t *testing.T) Config {
		return Config{
			NodeID:            "node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			HTTPAddr:          "127.0.0.1:8080",
			DataDir:           t.TempDir(),
			ShardCount:        4,
			IdemShardCount:    2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Peers: []PeerConfig{
				{ID: "node-1", RaftAddr: "127.0.0.1:9002", Addr: "", Voter: true},
				{ID: "node-2", RaftAddr: "127.0.0.2:9002", Addr: "", Voter: true},
			},
		}
	}

	cfg := base(t)
	require.ErrorContains(t, cfg.Validate(), "Peers[1].Addr")

	// the remote peer has Addr, so Validate succeeds also when this node has no Addr.
	cfg = base(t)
	cfg.Peers[1].Addr = "127.0.0.2:9001"
	require.NoError(t, cfg.Validate())

	// a remote peer needs no Addr when NoBootstrap or Join is set.
	cfg = base(t)
	cfg.NoBootstrap = true
	require.NoError(t, cfg.Validate())

	cfg = base(t)
	cfg.Join = []string{"127.0.0.2:9001"}
	require.NoError(t, cfg.Validate())
}

// TestValidateAndBuildRaftPeersSelfRaftAddrFallback checks that Config.Validate
// allows omitting RaftAddr on this node's own entry in Peers when RaftAddr or
// RaftAdvertiseAddr is configured on Config, and that buildRaftPeers resolves
// the self entry to the node's Raft advertise/listen address.
func TestValidateAndBuildRaftPeersSelfRaftAddrFallback(t *testing.T) {
	base := func(t *testing.T) Config {
		return Config{
			NodeID:            "node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			HTTPAddr:          "127.0.0.1:8080",
			DataDir:           t.TempDir(),
			ShardCount:        4,
			IdemShardCount:    2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
			Peers: []PeerConfig{
				{ID: "node-1", RaftAddr: "", Addr: "", Voter: true},
				{ID: "node-2", RaftAddr: "127.0.0.2:9002", Addr: "127.0.0.2:9001", Voter: true},
			},
		}
	}

	// Self entry with empty RaftAddr is valid when Config.RaftAddr is set, and
	// buildRaftPeers falls back to Config.RaftAddr.
	cfg := base(t)
	require.NoError(t, cfg.Validate())
	peers := (&Store{cfg: cfg}).buildRaftPeers("127.0.0.1:9001")
	require.Len(t, peers, 2)
	require.Equal(t, "127.0.0.1:9002", peers[0].RaftAddr)
	require.Equal(t, "127.0.0.1:9001", peers[0].Addr)

	// When RaftAdvertiseAddr is set, buildRaftPeers prefers RaftAdvertiseAddr.
	cfg = base(t)
	cfg.RaftAdvertiseAddr = "10.0.0.1:9002"
	require.NoError(t, cfg.Validate())
	peers = (&Store{cfg: cfg}).buildRaftPeers("10.0.0.1:9001")
	require.Equal(t, "10.0.0.1:9002", peers[0].RaftAddr)

	// Remote peer with empty RaftAddr is still rejected.
	cfg = base(t)
	cfg.Peers[1].RaftAddr = ""
	require.ErrorContains(t, cfg.Validate(), "Peers[1].RaftAddr")

	// Self peer with empty RaftAddr is rejected when neither RaftAddr nor
	// RaftAdvertiseAddr is set.
	cfg = base(t)
	cfg.RaftAddr = ""
	cfg.RaftAdvertiseAddr = ""
	cfg.Seeds = []string{"127.0.0.2:9001"}
	require.ErrorContains(t, cfg.Validate(), "Peers[0].RaftAddr")
}
