package cluster

import (
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// NodeOption configures a storage Node constructed by NewNodeWithOptions.
type NodeOption func(*NodeConfig)

// NewNodeWithOptions constructs a storage Node from nodeID, addr, and
// functional options.
func NewNodeWithOptions(nodeID, addr string, opts ...NodeOption) (*Node, error) {
	cfg := NodeConfig{
		NodeID: nodeID,
		Addr:   addr,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return NewNode(cfg)
}

// WithRF configures the node's default replication factor (must be 2 or 3).
func WithRF(rf int) NodeOption {
	return func(c *NodeConfig) {
		c.RF = rf
	}
}

// WithDataDir sets the root local data directory for shard cold/aux/catchup
// files (and default WAL directory when WALDir is unset).
func WithDataDir(dir string) NodeOption {
	return func(c *NodeConfig) {
		c.DataDir = dir
	}
}

// WithWALDir sets the directory used for the node's shared WAL.
func WithWALDir(dir string) NodeOption {
	return func(c *NodeConfig) {
		c.WALDir = dir
	}
}

// WithLZ4WAL enables or disables LZ4 compression on the shared WAL.
func WithLZ4WAL(enabled bool) NodeOption {
	return func(c *NodeConfig) {
		c.LZ4WAL = enabled
		c.DisableLZ4WAL = !enabled
	}
}

// WithWireLZ4Threshold configures the wire payload compression threshold in
// bytes for transport frames.
func WithWireLZ4Threshold(bytes int) NodeOption {
	return func(c *NodeConfig) {
		c.WireLZ4Threshold = bytes
	}
}

// WithAZ sets the availability zone advertised for this node.
func WithAZ(az string) NodeOption {
	return func(c *NodeConfig) {
		c.AZ = az
	}
}

// WithBootID sets the process boot identifier for this node instance.
func WithBootID(bootID string) NodeOption {
	return func(c *NodeConfig) {
		c.BootID = bootID
	}
}

// WithVoter marks whether this node participates as a coordinator Raft voter.
func WithVoter(voter bool) NodeOption {
	return func(c *NodeConfig) {
		c.Voter = voter
	}
}

// WithClock injects the sys.Clock used by the node and its mounted shards.
func WithClock(clk sys.Clock) NodeOption {
	return func(c *NodeConfig) {
		c.Clock = clk
	}
}

// WithCoordinator binds the control-plane Coordinator used by the node.
func WithCoordinator(coord Coordinator) NodeOption {
	return func(c *NodeConfig) {
		c.Coordinator = coord
	}
}

// WithTransport binds the RPCTransport used for peer and coordinator RPCs.
func WithTransport(tr RPCTransport) NodeOption {
	return func(c *NodeConfig) {
		c.Transport = tr
	}
}

// WithKeyTTL configures the retention TTL for idempotency keys and tombstones
// on every mounted run and idempotency shard.
func WithKeyTTL(d time.Duration) NodeOption {
	return func(c *NodeConfig) {
		c.KeyTTL = d
	}
}

// WithClaimTTL is deprecated and retained as a no-op for configuration
// compatibility; durable per-run claim leases were removed from the Run engine.
func WithClaimTTL(d time.Duration) NodeOption {
	return func(c *NodeConfig) {
		c.ClaimTTL = d
	}
}

// WithEngineOptions appends engine options applied to every mounted run shard.
func WithEngineOptions(opts ...engine.Option) NodeOption {
	return func(c *NodeConfig) {
		c.EngineOpts = append(c.EngineOpts, opts...)
	}
}
