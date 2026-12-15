package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
)

// NodeStatusView contains one node's StatusResponse or the error encountered while
// querying it during ClusterStatus fan-out.
type NodeStatusView struct {
	NodeID string          `json:"node_id"`
	Addr   string          `json:"addr"`
	Status *StatusResponse `json:"status,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// ClusterStatusResult is the aggregated cluster-wide status collected from a
// seed and fanned out to every node in the routing table.
type ClusterStatusResult struct {
	Seed         string             `json:"seed"`
	TableVersion uint64             `json:"table_version"`
	Table        *cluster.Table     `json:"table,omitempty"`
	RaftLeader   string             `json:"raft_leader,omitempty"`
	RaftTerm     uint64             `json:"raft_term,omitempty"`
	RaftMembers  []raftcoord.Member `json:"raft_members,omitempty"`
	Nodes        []NodeStatusView   `json:"nodes"`
	NodeErrors   map[string]string  `json:"node_errors,omitempty"`
}

// NodeShardDebug pairs a ShardDebug snapshot with the node that reported it.
type NodeShardDebug struct {
	NodeID string             `json:"node_id"`
	Addr   string             `json:"addr,omitempty"`
	Shard  cluster.ShardDebug `json:"shard"`
}

// ClusterShardsResult is the shard debug table from a single node or fanned
// out across the entire cluster.
type ClusterShardsResult struct {
	Nodes        int               `json:"nodes"`
	TableVersion uint64            `json:"table_version"`
	ClusterWide  bool              `json:"cluster_wide"`
	NodeErrors   map[string]string `json:"node_errors,omitempty"`
	Shards       []NodeShardDebug  `json:"shards"`
}

// Status queries a single node's operational status via MsgAdminStatus.
func (c *Client) Status(ctx context.Context, addr string) (StatusResponse, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return StatusResponse{}, err
	}
	resp, err := callJSON[StatusResponse](ctx, c, target, cluster.MsgAdminStatus, StatusRequest{}, c.timeout())
	if err != nil {
		return StatusResponse{}, err
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("admin: status %s: %s", target, resp.Error)
	}
	return resp, nil
}

// ClusterStatus queries seeds in order until one responds, discovers all nodes
// in the cluster routing table (or Raft membership), and fans out Status RPCs
// across all nodes with bounded concurrency. Partial node failures are recorded
// in NodeErrors without discarding healthy nodes' responses.
func (c *Client) ClusterStatus(ctx context.Context, seeds []string) (ClusterStatusResult, error) {
	if c == nil || c.tr == nil {
		return ClusterStatusResult{}, errors.New("admin: client transport is nil")
	}
	candidates := dedupeNonEmpty(seeds)
	if len(candidates) == 0 {
		candidates = slices.Clone(c.seeds)
	}
	if len(candidates) == 0 {
		return ClusterStatusResult{}, errors.New("admin: no seeds configured")
	}

	var (
		answeringSeed string
		firstStatus   StatusResponse
		lastErr       error
	)
	for _, seed := range candidates {
		st, err := c.Status(ctx, seed)
		if err == nil {
			answeringSeed = seed
			firstStatus = st
			break
		}
		lastErr = err
	}
	if answeringSeed == "" {
		return ClusterStatusResult{}, lastErr
	}

	tbl, _ := c.fetchTableOne(ctx, answeringSeed)

	byAddr := make(map[string]peerTarget)
	if tbl != nil {
		for _, id := range slices.Sorted(maps.Keys(tbl.Nodes)) {
			row := tbl.Nodes[id]
			if row.Removed || row.Addr == "" {
				continue
			}
			byAddr[row.Addr] = peerTarget{NodeID: id, Addr: row.Addr}
		}
	}
	if len(byAddr) == 0 {
		for _, m := range firstStatus.RaftMembers {
			if m.Addr == "" {
				continue
			}
			byAddr[m.Addr] = peerTarget{NodeID: m.ID, Addr: m.Addr}
		}
	}
	// Always include the answering seed even if not yet registered in the table.
	if _, ok := byAddr[answeringSeed]; !ok {
		nodeID := cmp.Or(firstStatus.Status.NodeID, answeringSeed)
		byAddr[answeringSeed] = peerTarget{NodeID: nodeID, Addr: answeringSeed}
	}
	// If no table was available, also probe any remaining explicit seeds.
	if tbl == nil {
		for _, seed := range candidates {
			if _, ok := byAddr[seed]; !ok {
				byAddr[seed] = peerTarget{NodeID: seed, Addr: seed}
			}
		}
	}

	var (
		peersToQuery []peerTarget
		views        []NodeStatusView
	)
	for _, p := range byAddr {
		if p.Addr == answeringSeed {
			cp := firstStatus
			views = append(views, NodeStatusView{
				NodeID: cmp.Or(p.NodeID, cp.Status.NodeID),
				Addr:   p.Addr,
				Status: &cp,
			})
			continue
		}
		peersToQuery = append(peersToQuery, p)
	}

	outcomes := fanoutPeers(ctx, c.concurrencyLimit(), peersToQuery, func(callCtx context.Context, p peerTarget) (StatusResponse, error) {
		return c.Status(callCtx, p.Addr)
	})

	var nodeErrors map[string]string
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = make(map[string]string)
			}
			nodeErrors[o.peer.NodeID] = o.err.Error()
			views = append(views, NodeStatusView{
				NodeID: o.peer.NodeID,
				Addr:   o.peer.Addr,
				Error:  o.err.Error(),
			})
			continue
		}
		cp := o.val
		views = append(views, NodeStatusView{
			NodeID: cmp.Or(o.peer.NodeID, cp.Status.NodeID),
			Addr:   o.peer.Addr,
			Status: &cp,
		})
	}

	slices.SortFunc(views, func(a, b NodeStatusView) int {
		if c := cmp.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return cmp.Compare(a.Addr, b.Addr)
	})

	out := ClusterStatusResult{
		Seed:         answeringSeed,
		TableVersion: firstStatus.TableVersion,
		Table:        tbl,
		Nodes:        views,
		NodeErrors:   nodeErrors,
	}
	if tbl != nil && tbl.Version > out.TableVersion {
		out.TableVersion = tbl.Version
	}

	// Prefer the Raft leader's view of Raft state and membership, falling back
	// to the first node that reports Raft metadata.
	for _, v := range views {
		if v.Status == nil {
			continue
		}
		if v.Status.TableVersion > out.TableVersion {
			out.TableVersion = v.Status.TableVersion
		}
		if v.Status.RaftLeader == "" && len(v.Status.RaftMembers) == 0 {
			continue
		}
		if v.Status.RaftLeader != "" && v.Status.RaftLeader == v.Status.Status.NodeID {
			out.RaftLeader = v.Status.RaftLeader
			out.RaftTerm = v.Status.RaftTerm
			out.RaftMembers = v.Status.RaftMembers
			break
		}
		if out.RaftLeader == "" && len(out.RaftMembers) == 0 {
			out.RaftLeader = v.Status.RaftLeader
			out.RaftTerm = v.Status.RaftTerm
			out.RaftMembers = v.Status.RaftMembers
		}
	}

	return out, nil
}

// Raft queries HashiCorp Raft stats and membership from addr via MsgAdminDebugRaft.
func (c *Client) Raft(ctx context.Context, addr string) (RaftDebugResponse, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return RaftDebugResponse{}, err
	}
	resp, err := callJSON[RaftDebugResponse](ctx, c, target, cluster.MsgAdminDebugRaft, RaftDebugRequest{}, c.timeout())
	if err != nil {
		return RaftDebugResponse{}, err
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("admin: raft %s: %s", target, resp.Error)
	}
	return resp, nil
}

// Reports queries coordinator heartbeat reports (and optionally runs one
// non-mutating discovery probe) via MsgAdminDebugReports. Because only the
// active Raft leader collects node heartbeat reports, if the queried node is
// not the leader and knows the leader's address, Reports automatically follows
// up with the leader while preserving any discovery probe run on addr.
func (c *Client) Reports(ctx context.Context, addr string, discover bool) (ReportsDebugResponse, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return ReportsDebugResponse{}, err
	}
	timeout := c.timeout()
	if discover && defaultDiscoverTimeout > timeout {
		timeout = defaultDiscoverTimeout
	}
	resp, err := callJSON[ReportsDebugResponse](ctx, c, target, cluster.MsgAdminDebugReports, ReportsDebugRequest{
		Discover: discover,
	}, timeout)
	if err != nil {
		return ReportsDebugResponse{}, err
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("admin: reports %s: %s", target, resp.Error)
	}
	if resp.Reports.IsLeader || resp.Reports.LeaderAddr == "" || resp.Reports.LeaderAddr == target {
		return resp, nil
	}

	leaderResp, err := callJSON[ReportsDebugResponse](ctx, c, resp.Reports.LeaderAddr, cluster.MsgAdminDebugReports, ReportsDebugRequest{
		Discover: false,
	}, c.timeout())
	if err != nil {
		return resp, fmt.Errorf("admin: ask raft leader %s (%s): %w", resp.Reports.LeaderID, resp.Reports.LeaderAddr, err)
	}
	if leaderResp.Error != "" {
		return resp, fmt.Errorf("admin: ask raft leader %s (%s): %s", resp.Reports.LeaderID, resp.Reports.LeaderAddr, leaderResp.Error)
	}
	leaderResp.Discovery = resp.Discovery
	return leaderResp, nil
}

// Shard queries detailed debug state for shardID via MsgAdminDebugShard. It
// asks addr first; if addr does not host shardID, it consults the routing table
// and queries the shard's primary (falling back to other replicas).
func (c *Client) Shard(ctx context.Context, addr string, shardID uint32) (ShardDebugResponse, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return ShardDebugResponse{}, err
	}

	req := ShardDebugRequest{ShardID: shardID}
	resp, callErr := callJSON[ShardDebugResponse](ctx, c, target, cluster.MsgAdminDebugShard, req, c.timeout())
	if callErr == nil && resp.Found && resp.Error == "" {
		return resp, nil
	}

	tbl, tblErr := c.Table(ctx, target)
	if tblErr == nil && tbl != nil {
		if sr, ok := tbl.Shard(shardID); ok {
			candidates := make([]string, 0, len(sr.Replicas)+1)
			if sr.Primary != "" {
				if row, exists := tbl.Node(sr.Primary); exists && row.Addr != "" {
					candidates = append(candidates, row.Addr)
				}
			}
			for _, id := range sr.Replicas {
				if row, exists := tbl.Node(id); exists && row.Addr != "" {
					candidates = append(candidates, row.Addr)
				}
			}
			for _, cand := range dedupeNonEmpty(candidates) {
				if cand == target {
					continue
				}
				r, err := callJSON[ShardDebugResponse](ctx, c, cand, cluster.MsgAdminDebugShard, req, c.timeout())
				if err == nil && r.Found && r.Error == "" {
					return r, nil
				}
			}
		}
	}

	if callErr != nil {
		return ShardDebugResponse{}, callErr
	}
	return ShardDebugResponse{}, fmt.Errorf("admin: %w: shard %d (%s)", cluster.ErrShardNotFound, shardID, cmp.Or(resp.Error, "not found"))
}

// Shards queries mounted shard debug summaries via MsgAdminDebugShards. When
// clusterWide is false, only addr is queried. When clusterWide is true, Shards
// discovers all cluster nodes and fans out concurrently with bounded
// concurrency, recording partial failures in NodeErrors.
func (c *Client) Shards(ctx context.Context, addr string, clusterWide bool) (ClusterShardsResult, error) {
	if !clusterWide {
		target, err := c.resolveTarget(addr)
		if err != nil {
			return ClusterShardsResult{}, err
		}
		resp, err := callJSON[ShardsDebugResponse](ctx, c, target, cluster.MsgAdminDebugShards, ShardsDebugRequest{}, c.timeout())
		if err != nil {
			return ClusterShardsResult{}, err
		}
		if resp.Error != "" {
			return ClusterShardsResult{}, fmt.Errorf("admin: shards %s: %s", target, resp.Error)
		}
		shards := make([]NodeShardDebug, 0, len(resp.Shards))
		for _, sd := range resp.Shards {
			shards = append(shards, NodeShardDebug{
				NodeID: resp.NodeID,
				Addr:   target,
				Shard:  sd,
			})
		}
		return ClusterShardsResult{
			Nodes:        1,
			TableVersion: resp.TableVersion,
			ClusterWide:  false,
			Shards:       shards,
		}, nil
	}

	peers, tbl, err := c.discoverPeers(ctx, addr)
	if err != nil {
		return ClusterShardsResult{}, err
	}
	if len(peers) == 0 {
		return ClusterShardsResult{ClusterWide: true}, nil
	}

	outcomes := fanoutPeers(ctx, c.concurrencyLimit(), peers, func(callCtx context.Context, p peerTarget) (ShardsDebugResponse, error) {
		resp, err := callJSON[ShardsDebugResponse](callCtx, c, p.Addr, cluster.MsgAdminDebugShards, ShardsDebugRequest{}, c.timeout())
		if err != nil {
			return ShardsDebugResponse{}, err
		}
		if resp.Error != "" {
			return ShardsDebugResponse{}, fmt.Errorf("admin: shards %s: %s", p.Addr, resp.Error)
		}
		return resp, nil
	})

	var (
		nodesOK    int
		tableVer   uint64
		nodeErrors map[string]string
		allShards  []NodeShardDebug
	)
	if tbl != nil {
		tableVer = tbl.Version
	}
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = make(map[string]string)
			}
			nodeErrors[o.peer.NodeID] = o.err.Error()
			continue
		}
		nodesOK++
		if o.val.TableVersion > tableVer {
			tableVer = o.val.TableVersion
		}
		nodeID := cmp.Or(o.val.NodeID, o.peer.NodeID)
		for _, sd := range o.val.Shards {
			allShards = append(allShards, NodeShardDebug{
				NodeID: nodeID,
				Addr:   o.peer.Addr,
				Shard:  sd,
			})
		}
	}

	slices.SortFunc(allShards, func(a, b NodeShardDebug) int {
		if c := cmp.Compare(a.Shard.ShardID, b.Shard.ShardID); c != 0 {
			return c
		}
		aPrimary := a.Shard.Role == "primary"
		bPrimary := b.Shard.Role == "primary"
		if aPrimary != bPrimary {
			if aPrimary {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.NodeID, b.NodeID)
	})

	res := ClusterShardsResult{
		Nodes:        nodesOK,
		TableVersion: tableVer,
		ClusterWide:  true,
		NodeErrors:   nodeErrors,
		Shards:       allShards,
	}
	if nodesOK == 0 && len(nodeErrors) > 0 {
		return res, fmt.Errorf("admin: all %d nodes failed to answer shards", len(nodeErrors))
	}
	return res, nil
}

// Ready queries a single node's readiness status and diagnostics via
// MsgAdminDebugReady.
func (c *Client) Ready(ctx context.Context, addr string) (ReadyResponse, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return ReadyResponse{}, err
	}
	resp, err := callJSON[ReadyResponse](ctx, c, target, cluster.MsgAdminDebugReady, ReadyRequest{}, c.timeout())
	if err != nil {
		return ReadyResponse{}, err
	}
	if resp.Error != "" {
		return resp, fmt.Errorf("admin: ready %s: %s", target, resp.Error)
	}
	return resp, nil
}
