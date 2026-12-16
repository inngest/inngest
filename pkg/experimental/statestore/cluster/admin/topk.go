package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
)

// ClusterTopKResult is the merged Top-K traffic snapshot across queried nodes
// and shards.
type ClusterTopKResult struct {
	Nodes          int               `json:"nodes"`
	ShardsIncluded int               `json:"shards_included"`
	NodeErrors     map[string]string `json:"node_errors,omitempty"`
	Snapshot       topk.TopKSnapshot `json:"snapshot"`
}

// ClusterTenantResult is the merged tenant inspection result across queried
// nodes and shards.
type ClusterTenantResult struct {
	QueueLatency   *cluster.QueueLatency `json:"queue_latency,omitempty"`
	Tenant         string                `json:"tenant"`
	Nodes          int                   `json:"nodes"`
	ShardsIncluded int                   `json:"shards_included"`
	NodeErrors     map[string]string     `json:"node_errors,omitempty"`
	Summary        TenantSummary         `json:"summary"`
	Snapshot       topk.TopKSnapshot     `json:"snapshot"`
}

// BuildTenantSummary aggregates per-shard-kind metrics for tenant from a
// tenant-filtered TopKSnapshot without double-counting across the four heavy
// hitter ranking sketches.
func BuildTenantSummary(tenant string, snap topk.TopKSnapshot) TenantSummary {
	type kindAcc struct {
		entry       topk.TenantTrafficEntry
		hasOps      bool
		hasWriteB   bool
		hasReadB    bool
		hasErrors   bool
		seenAnyList bool
	}

	byKind := make(map[string]*kindAcc)
	getOrCreate := func(kind string) *kindAcc {
		acc := byKind[kind]
		if acc == nil {
			acc = &kindAcc{
				entry: topk.TenantTrafficEntry{
					Tenant:    tenant,
					ShardKind: kind,
				},
			}
			byKind[kind] = acc
		}
		return acc
	}

	absorbFallback := func(acc *kindAcc, e topk.TenantTrafficEntry) {
		if !acc.hasOps {
			acc.entry.EstReads = max(acc.entry.EstReads, e.EstReads)
			acc.entry.EstWrites = max(acc.entry.EstWrites, e.EstWrites)
			acc.entry.EstOps = max(acc.entry.EstOps, e.EstOps)
			// When a tenant was evicted from the ops sketch and only appears in
			// disjoint byte/error sketches (e.g., write-only and read-only),
			// keep EstOps consistent with observed reads + writes.
			if sum := acc.entry.EstReads + acc.entry.EstWrites; sum > acc.entry.EstOps {
				acc.entry.EstOps = sum
			}
			acc.entry.EstOpsError = max(acc.entry.EstOpsError, e.EstOpsError)
		}
		if !acc.hasWriteB {
			acc.entry.EstWriteBytes = max(acc.entry.EstWriteBytes, e.EstWriteBytes)
			acc.entry.EstWriteBytesError = max(acc.entry.EstWriteBytesError, e.EstWriteBytesError)
		}
		if !acc.hasReadB {
			acc.entry.EstReadBytes = max(acc.entry.EstReadBytes, e.EstReadBytes)
			acc.entry.EstReadBytesError = max(acc.entry.EstReadBytesError, e.EstReadBytesError)
		}
		if !acc.hasErrors {
			acc.entry.EstErrors = max(acc.entry.EstErrors, e.EstErrors)
			acc.entry.EstErrorsError = max(acc.entry.EstErrorsError, e.EstErrorsError)
		}
		if e.MaxPayloadBytes > acc.entry.MaxPayloadBytes {
			acc.entry.MaxPayloadBytes = e.MaxPayloadBytes
		}
		if e.Samples > acc.entry.Samples {
			acc.entry.Samples = e.Samples
		}
		if e.LastErrReason != "" && acc.entry.LastErrReason == "" {
			acc.entry.LastErrReason = e.LastErrReason
		}
		acc.seenAnyList = true
	}

	for _, e := range snap.TopTenantsByOps {
		if tenant != "" && e.Tenant != tenant {
			continue
		}
		acc := getOrCreate(e.ShardKind)
		acc.entry.EstOps = e.EstOps
		acc.entry.EstOpsError = e.EstOpsError
		acc.entry.EstReads = e.EstReads
		acc.entry.EstWrites = e.EstWrites
		acc.hasOps = true
		absorbFallback(acc, e)
	}
	for _, e := range snap.TopTenantsByWriteBytes {
		if tenant != "" && e.Tenant != tenant {
			continue
		}
		acc := getOrCreate(e.ShardKind)
		acc.entry.EstWriteBytes = e.EstWriteBytes
		acc.entry.EstWriteBytesError = e.EstWriteBytesError
		acc.hasWriteB = true
		absorbFallback(acc, e)
	}
	for _, e := range snap.TopTenantsByReadBytes {
		if tenant != "" && e.Tenant != tenant {
			continue
		}
		acc := getOrCreate(e.ShardKind)
		acc.entry.EstReadBytes = e.EstReadBytes
		acc.entry.EstReadBytesError = e.EstReadBytesError
		acc.hasReadB = true
		absorbFallback(acc, e)
	}
	for _, e := range snap.TopTenantsByErrors {
		if tenant != "" && e.Tenant != tenant {
			continue
		}
		acc := getOrCreate(e.ShardKind)
		acc.entry.EstErrors = e.EstErrors
		acc.entry.EstErrorsError = e.EstErrorsError
		if e.LastErrReason != "" {
			acc.entry.LastErrReason = e.LastErrReason
		}
		acc.hasErrors = true
		absorbFallback(acc, e)
	}

	rateWindow := snap.WindowSeconds
	if rateWindow < 1.0 {
		rateWindow = 1.0
	}

	summary := TenantSummary{
		Tenant:           tenant,
		WindowSeconds:    snap.WindowSeconds,
		PayloadBytesBins: snap.PayloadBytesBins,
	}

	if len(byKind) > 0 {
		summary.ByKind = make([]topk.TenantTrafficEntry, 0, len(byKind))
		for _, acc := range byKind {
			e := acc.entry
			e.EstRPS = float64(e.EstOps) / rateWindow
			e.EstWriteRPS = float64(e.EstWrites) / rateWindow
			e.EstReadRPS = float64(e.EstReads) / rateWindow
			e.EstErrorRPS = float64(e.EstErrors) / rateWindow
			e.EstWriteBytesPerSec = float64(e.EstWriteBytes) / rateWindow
			e.EstReadBytesPerSec = float64(e.EstReadBytes) / rateWindow
			summary.ByKind = append(summary.ByKind, e)

			summary.TotalOps += e.EstOps
			summary.TotalOpsError += e.EstOpsError
			summary.TotalReads += e.EstReads
			summary.TotalWrites += e.EstWrites
			summary.TotalErrors += e.EstErrors
			summary.TotalErrorsError += e.EstErrorsError
			summary.TotalReadBytes += e.EstReadBytes
			summary.TotalReadBytesError += e.EstReadBytesError
			summary.TotalWriteBytes += e.EstWriteBytes
			summary.TotalWriteBytesError += e.EstWriteBytesError
			if e.MaxPayloadBytes > summary.MaxPayloadBytes {
				summary.MaxPayloadBytes = e.MaxPayloadBytes
			}
			if e.LastErrReason != "" {
				summary.LastErrReason = e.LastErrReason
			}
		}
		slices.SortFunc(summary.ByKind, func(a, b topk.TenantTrafficEntry) int {
			if c := cmp.Compare(b.EstOps, a.EstOps); c != 0 {
				return c
			}
			return cmp.Compare(a.ShardKind, b.ShardKind)
		})
	}

	summary.EstRPS = float64(summary.TotalOps) / rateWindow
	summary.EstWriteBytesPerSec = float64(summary.TotalWriteBytes) / rateWindow
	summary.EstReadBytesPerSec = float64(summary.TotalReadBytes) / rateWindow
	summary.EstErrorRPS = float64(summary.TotalErrors) / rateWindow

	for _, hk := range snap.TopHotKeys {
		if tenant != "" && hk.Tenant != tenant {
			continue
		}
		summary.TopHotKeys = append(summary.TopHotKeys, hk)
	}

	return summary
}

// TopK queries rolling heavy hitters across the cluster (or one target node /
// shard primary). When req.SingleNode is true, addr is queried directly. When
// req.ShardID > 0 (and SingleNode is false), TopK routes directly to that
// shard's primary in the routing table. Otherwise, TopK fans out across all
// cluster nodes with bounded concurrency and merges snapshots via topk.MergeTopK.
func (c *Client) TopK(ctx context.Context, addr string, req TopKRequest) (ClusterTopKResult, error) {
	if err := topk.ValidateLatencyGroup(req.LatencyGroup, req.WatchID); err != nil {
		return ClusterTopKResult{}, err
	}
	req.IncludeLatency = req.IncludeLatency || req.LatencyGroup != "" || req.WatchID != ""
	if err := validateShardKind(req.Kind); err != nil {
		return ClusterTopKResult{}, fmt.Errorf("admin: %w", err)
	}

	if req.SingleNode {
		target, err := c.resolveTarget(addr)
		if err != nil {
			return ClusterTopKResult{}, err
		}
		resp, err := c.topKOne(ctx, target, req)
		if err != nil {
			return ClusterTopKResult{}, err
		}
		return ClusterTopKResult{
			Nodes:          1,
			ShardsIncluded: resp.ShardsIncluded,
			Snapshot:       resp.Snapshot,
		}, nil
	}

	if req.ShardID > 0 {
		target, err := c.resolveShardTarget(ctx, addr, uint32(req.ShardID))
		if err != nil {
			return ClusterTopKResult{}, err
		}
		resp, err := c.topKOne(ctx, target, req)
		if err != nil {
			return ClusterTopKResult{}, err
		}
		return ClusterTopKResult{
			Nodes:          1,
			ShardsIncluded: resp.ShardsIncluded,
			Snapshot:       resp.Snapshot,
		}, nil
	}

	peers, _, err := c.discoverPeers(ctx, addr)
	if err != nil {
		return ClusterTopKResult{}, err
	}
	if len(peers) == 0 {
		return ClusterTopKResult{}, nil
	}

	nodeReq := req
	nodeReq.SingleNode = true
	nodeReq.PrimariesOnly = true
	outcomes := fanoutPeers(ctx, c.concurrencyLimit(), peers, func(callCtx context.Context, p peerTarget) (TopKResponse, error) {
		return c.topKOne(callCtx, p.Addr, nodeReq)
	})

	var (
		snaps          []topk.TopKSnapshot
		nodeErrors     map[string]string
		nodesOK        int
		shardsIncluded int
	)
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = make(map[string]string)
			}
			nodeErrors[o.peer.NodeID] = o.err.Error()
			continue
		}
		nodesOK++
		shardsIncluded += o.val.ShardsIncluded
		snaps = append(snaps, o.val.Snapshot)
	}

	res := ClusterTopKResult{
		Nodes:          nodesOK,
		ShardsIncluded: shardsIncluded,
		NodeErrors:     nodeErrors,
		Snapshot: topk.MergeTopK(snaps, topk.TopKOptions{
			IncludeLatency: req.IncludeLatency,
			LatencyGroup:   req.LatencyGroup,
			WatchID:        req.WatchID,
			FunctionID:     req.FunctionID,
			AppID:          req.AppID,
			TopN:           req.TopN,
			Tenant:         req.Tenant,
			ShardKind:      req.Kind,
		}),
	}
	if len(nodeErrors) > 0 && (req.IncludeLatency || req.WatchID != "") {
		res.Snapshot.LatencyPartial = true
	}
	if nodesOK == 0 && len(nodeErrors) > 0 {
		return res, fmt.Errorf("admin: all %d nodes failed to answer topk", len(nodeErrors))
	}
	return res, nil
}

// InspectTenant queries tenant-scoped rolling traffic across the cluster (or a
// single node / shard primary when req.SingleNode is true or req.ShardID > 0),
// merges tenant-filtered snapshots, and aggregates tenant ops, read/write bytes,
// error count, payload histogram, and hot keys.
func (c *Client) InspectTenant(ctx context.Context, addr string, req TenantRequest) (ClusterTenantResult, error) {
	tenant := strings.TrimSpace(req.Tenant)
	if tenant == "" {
		return ClusterTenantResult{}, errors.New("admin: tenant is required")
	}
	if err := validateShardKind(req.Kind); err != nil {
		return ClusterTenantResult{}, fmt.Errorf("admin: %w", err)
	}
	req.Tenant = tenant

	if req.SingleNode {
		target, err := c.resolveTarget(addr)
		if err != nil {
			return ClusterTenantResult{}, err
		}
		resp, err := c.tenantOne(ctx, target, req)
		if err != nil {
			return ClusterTenantResult{}, err
		}
		return ClusterTenantResult{
			Tenant:         tenant,
			Nodes:          1,
			ShardsIncluded: resp.ShardsIncluded,
			Summary:        resp.Summary,
			QueueLatency:   resp.QueueLatency,
			Snapshot:       resp.Snapshot,
		}, nil
	}

	if req.ShardID > 0 {
		target, err := c.resolveShardTarget(ctx, addr, uint32(req.ShardID))
		if err != nil {
			return ClusterTenantResult{}, err
		}
		resp, err := c.tenantOne(ctx, target, req)
		if err != nil {
			return ClusterTenantResult{}, err
		}
		return ClusterTenantResult{
			Tenant:         tenant,
			Nodes:          1,
			ShardsIncluded: resp.ShardsIncluded,
			Summary:        resp.Summary,
			QueueLatency:   resp.QueueLatency,
			Snapshot:       resp.Snapshot,
		}, nil
	}

	peers, _, err := c.discoverPeers(ctx, addr)
	if err != nil {
		return ClusterTenantResult{}, err
	}
	if len(peers) == 0 {
		return ClusterTenantResult{
			Tenant:  tenant,
			Summary: TenantSummary{Tenant: tenant},
		}, nil
	}

	nodeReq := req
	nodeReq.SingleNode = true
	nodeReq.PrimariesOnly = true
	outcomes := fanoutPeers(ctx, c.concurrencyLimit(), peers, func(callCtx context.Context, p peerTarget) (TenantResponse, error) {
		return c.tenantOne(callCtx, p.Addr, nodeReq)
	})

	var (
		snaps          []topk.TopKSnapshot
		nodeErrors     map[string]string
		nodesOK        int
		shardsIncluded int
	)
	var queueLatency *cluster.QueueLatency
	missing := false
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = make(map[string]string)
			}
			nodeErrors[o.peer.NodeID] = o.err.Error()
			continue
		}
		if q := o.val.QueueLatency; q != nil {
			if queueLatency == nil {
				queueLatency = &cluster.QueueLatency{}
			}
			queueLatency.Merge(*q)
		}
		missing = missing || !o.val.Snapshot.LatencySupported
		nodesOK++
		shardsIncluded += o.val.ShardsIncluded
		snaps = append(snaps, o.val.Snapshot)
	}

	merged := topk.MergeTopK(snaps, topk.TopKOptions{
		IncludeLatency: req.IncludeLatency || req.WatchID != "", WatchID: req.WatchID,
		FunctionID: req.FunctionID,
		AppID:      req.AppID,
		TopN:       req.TopN,
		Tenant:     tenant,
		ShardKind:  req.Kind,
	})
	if queueLatency != nil && (missing || len(nodeErrors) > 0) {
		queueLatency.Partial = true
	}
	res := ClusterTenantResult{
		QueueLatency:   queueLatency,
		Tenant:         tenant,
		Nodes:          nodesOK,
		ShardsIncluded: shardsIncluded,
		NodeErrors:     nodeErrors,
		Summary:        BuildTenantSummary(tenant, merged),
		Snapshot:       merged,
	}
	if len(nodeErrors) > 0 && (req.IncludeLatency || req.WatchID != "") {
		res.Snapshot.LatencyPartial = true
	}
	if nodesOK == 0 && len(nodeErrors) > 0 {
		return res, fmt.Errorf("admin: all %d nodes failed to answer tenant inspect", len(nodeErrors))
	}
	return res, nil
}

func (c *Client) topKOne(ctx context.Context, addr string, req TopKRequest) (TopKResponse, error) {
	resp, err := callJSON[TopKResponse](ctx, c, addr, cluster.MsgAdminDebugTopK, req, c.timeout())
	if err != nil {
		return TopKResponse{}, err
	}
	if resp.Error != "" {
		return TopKResponse{}, fmt.Errorf("admin: topk %s: %s", addr, resp.Error)
	}
	if (req.IncludeLatency || req.WatchID != "") && !resp.Snapshot.LatencySupported {
		resp.Snapshot.LatencyPartial = true
	}
	return resp, nil
}

func (c *Client) tenantOne(ctx context.Context, addr string, req TenantRequest) (TenantResponse, error) {
	resp, err := callJSON[TenantResponse](ctx, c, addr, cluster.MsgAdminDebugTenant, req, c.timeout())
	if err != nil {
		return TenantResponse{}, err
	}
	if resp.Error != "" {
		return TenantResponse{}, fmt.Errorf("admin: tenant %s: %s", addr, resp.Error)
	}
	if (req.IncludeLatency || req.WatchID != "") && !resp.Snapshot.LatencySupported {
		resp.Snapshot.LatencyPartial = true
	}
	return resp, nil
}

func (c *Client) resolveShardTarget(ctx context.Context, addr string, shardID uint32) (string, error) {
	target, err := c.resolveTarget(addr)
	if err != nil {
		return "", err
	}
	tbl, tblErr := c.Table(ctx, target)
	if tblErr != nil || tbl == nil {
		return target, nil
	}
	sr, ok := tbl.Shard(shardID)
	if !ok {
		return "", fmt.Errorf("admin: %w: shard %d not in routing table", cluster.ErrShardNotFound, shardID)
	}
	if sr.Primary == "" {
		return "", fmt.Errorf("admin: shard %d has no primary", shardID)
	}
	row, ok := tbl.Node(sr.Primary)
	if !ok || row.Addr == "" {
		return "", fmt.Errorf("admin: primary node %q of shard %d has no address", sr.Primary, shardID)
	}
	return row.Addr, nil
}
