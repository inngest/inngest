package admin

import (
	"context"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

func (c *Client) controlClient() (*cluster.Client, error) {
	if c == nil || c.tr == nil {
		return nil, errors.New("admin: client transport is nil")
	}
	if len(c.seeds) == 0 {
		return nil, errors.New("admin: no node address or seeds configured")
	}
	c.ccMu.Lock()
	defer c.ccMu.Unlock()
	if c.cc != nil {
		return c.cc, nil
	}
	cc, err := cluster.NewClient(cluster.ClientConfig{
		Transport: c.tr,
		Seeds:     c.seeds,
	})
	if err != nil {
		return nil, err
	}
	c.cc = cc
	return c.cc, nil
}

func (c *Client) latestTable(ctx context.Context, cc *cluster.Client) *cluster.Table {
	if tbl := cc.Table(); tbl != nil {
		return tbl
	}
	tbl, _ := cc.RefreshTable(ctx)
	return tbl
}

// DrainNode toggles the drain flag for nodeID in the routing table via
// MsgAdminDrainNode (following coordinator leader redirects over CallBulk) and
// returns the refreshed routing table.
func (c *Client) DrainNode(ctx context.Context, nodeID string, drain bool) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.DrainNode(callCtx, nodeID, drain); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// TransferPrimary executes a zero-RF-dip planned primary transfer for shardID
// onto toNodeID via MsgAdminTransferPrimary (following coordinator leader
// redirects over CallBulk) and returns the refreshed routing table.
func (c *Client) TransferPrimary(ctx context.Context, shardID uint32, toNodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.TransferPrimary(callCtx, shardID, toNodeID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// MoveShard performs a zero-RF-dip RF+1 replica move of shardID from fromNodeID
// to toNodeID via MsgAdminMoveShard (following coordinator leader redirects
// over CallBulk) and returns the refreshed routing table.
func (c *Client) MoveShard(ctx context.Context, shardID uint32, fromNodeID, toNodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.MoveShard(callCtx, shardID, fromNodeID, toNodeID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// MovePartition initiates a live migration of partID onto targetGroupID via
// MsgAdminMovePartition (following coordinator leader redirects over CallBulk)
// and returns the refreshed routing table.
func (c *Client) MovePartition(ctx context.Context, partID partition.PartitionID, targetGroupID uint32) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.AdminMovePartition(callCtx, partID, targetGroupID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// ForceRemoveMember forcibly removes a dead non-primary member from shardID's
// InSync set via MsgAdminForceRemoveMember (following coordinator leader
// redirects over CallBulk) and returns the refreshed routing table.
func (c *Client) ForceRemoveMember(ctx context.Context, shardID uint32, nodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.ForceRemoveMember(callCtx, shardID, nodeID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// ForceElect forcibly elects candidateNodeID (which must be in InSync or
// PreBarrierInSync) as primary for shardID via MsgAdminForceElect (following
// coordinator leader redirects over CallBulk) and returns the refreshed routing
// table.
func (c *Client) ForceElect(ctx context.Context, shardID uint32, candidateNodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.ForceElect(callCtx, shardID, candidateNodeID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// ForceElectAllowDataLoss forcibly elects any non-removed replica
// candidateNodeID (explicitly permitting data loss) as primary for shardID via
// MsgAdminForceElect (following coordinator leader redirects over CallBulk) and
// returns the refreshed routing table.
func (c *Client) ForceElectAllowDataLoss(ctx context.Context, shardID uint32, candidateNodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	if err := cc.ForceElectAllowDataLoss(callCtx, shardID, candidateNodeID); err != nil {
		return nil, err
	}
	return c.latestTable(callCtx, cc), nil
}

// AddEpoch schedules a new future placement epoch starting at startMS via
// MsgAdminAddEpoch (following coordinator leader redirects over CallBulk) and
// returns the updated routing table.
func (c *Client) AddEpoch(ctx context.Context, startMS int64, shards []cluster.WeightedShard) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	return cc.AddEpoch(callCtx, startMS, shards)
}

// RemoveNode marks an empty node as removed in the routing table via
// MsgAdminRemoveNode (following coordinator leader redirects over CallBulk) and
// returns the updated routing table.
func (c *Client) RemoveNode(ctx context.Context, nodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	return cc.RemoveNode(callCtx, nodeID)
}

// ClearNodeDegraded clears the Degraded flag for nodeID in the routing table
// (idempotent; preserves Drain and DrainBootID) via MsgAdminClearNodeDegraded
// (following coordinator leader redirects over CallBulk) and returns the
// updated routing table.
func (c *Client) ClearNodeDegraded(ctx context.Context, nodeID string) (*cluster.Table, error) {
	cc, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	callCtx, cancel := withTimeout(ctx, c.timeout())
	defer cancel()
	return cc.ClearNodeDegraded(callCtx, nodeID)
}
