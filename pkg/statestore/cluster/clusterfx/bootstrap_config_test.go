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
