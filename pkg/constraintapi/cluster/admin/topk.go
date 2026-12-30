package admin

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
)

// topKTimeout bounds one DebugTopKRequest to a single node.
const topKTimeout = 5 * time.Second

// DebugTopKRequest asks one node for Top-K traffic, rolling unique keys, and
// live active-set statistics across its open primary shards (or one shard when
// Shard is non-nil).
type DebugTopKRequest struct {
	TopN      int    `json:"top_n,omitempty"`
	Shard     *int   `json:"shard,omitempty"`
	AccountID string `json:"account_id,omitempty"`
}

// DebugTopKReply is the answer to a DebugTopKRequest.
type DebugTopKReply struct {
	Node     string              `json:"node"`
	Shards   int                 `json:"shards"`
	Snapshot memory.TopKSnapshot `json:"snapshot"`
	Error    string              `json:"error,omitempty"`
}

func (r DebugTopKReply) replyError() string { return r.Error }

func init() {
	registerJSON[DebugTopKRequest](cluster.MessageIDAdmin+16, 1)
	registerJSON[DebugTopKReply](cluster.MessageIDAdmin+17, 1)
}

func (s *Server) onDebugTopK(first cluster.Message, st cluster.Stream) {
	defer st.Close()
	req := first.(DebugTopKRequest)
	reply := DebugTopKReply{
		Node: s.node.Status().Name,
	}
	opts := memory.TopKOptions{
		TopN: req.TopN,
	}
	if req.AccountID != "" {
		id, err := uuid.Parse(req.AccountID)
		if err != nil {
			reply.Error = fmt.Sprintf("invalid account_id %q: %v", req.AccountID, err)
			_ = st.Send(reply)
			return
		}
		opts.AccountID = id
	}
	shard := -1
	if req.Shard != nil {
		if *req.Shard < 0 {
			reply.Error = fmt.Sprintf("invalid shard %d", *req.Shard)
			_ = st.Send(reply)
			return
		}
		shard = *req.Shard
	}
	snap, shards, err := s.node.TopK(opts, shard)
	if err != nil {
		reply.Error = err.Error()
		_ = st.Send(reply)
		return
	}
	reply.Shards = shards
	reply.Snapshot = snap
	_ = st.Send(reply)
}

// TopKOptions configures (*Client).TopK.
type TopKOptions struct {
	// TopN is the maximum number of entries returned in each Top-K list.
	// Values <= 0 default to 20; values > 100 are capped to 100.
	TopN int `json:"top_n,omitempty"`
	// Shard restricts the query to a single shard when non-nil.
	Shard *int `json:"shard,omitempty"`
	// AccountID filters results to a single account when non-nil and routes
	// directly to that account's primary shard when SingleNode is false.
	AccountID uuid.UUID `json:"account_id,omitempty"`
	// SingleNode queries the first reachable seed directly without fetching
	// the cluster table or fanning out across nodes.
	SingleNode bool `json:"single_node,omitempty"`
}

// TopKResult is the merged Top-K snapshot across queried nodes and shards.
type TopKResult struct {
	Nodes      int                 `json:"nodes"`
	Shards     int                 `json:"shards"`
	NodeErrors map[string]string   `json:"node_errors,omitempty"`
	Snapshot   memory.TopKSnapshot `json:"snapshot"`
}

// TopK queries rolling heavy hitters, rolling unique keys, and live active-set
// statistics from the cluster (or a single seed when opts.SingleNode is true).
//
// When opts.SingleNode is false and opts.Shard or opts.AccountID is specified,
// TopK fetches the shard table, finds the primary of that shard, and sends a
// single RPC directly to that primary.  Otherwise it fans out concurrently to
// every node in the table and merges all snapshots via memory.MergeTopK.
func (c *Client) TopK(ctx context.Context, opts TopKOptions) (TopKResult, error) {
	if opts.Shard != nil && *opts.Shard < 0 {
		return TopKResult{}, fmt.Errorf("admin: invalid shard %d", *opts.Shard)
	}

	req := DebugTopKRequest{
		TopN:  opts.TopN,
		Shard: opts.Shard,
	}
	if opts.AccountID != uuid.Nil {
		req.AccountID = opts.AccountID.String()
	}

	if opts.SingleNode {
		reply, err := askFirst[DebugTopKReply](ctx, c, req, topKTimeout)
		if err != nil {
			return TopKResult{}, err
		}
		return TopKResult{
			Nodes:    1,
			Shards:   reply.Shards,
			Snapshot: reply.Snapshot,
		}, nil
	}

	tbl, err := c.table(ctx)
	if err != nil {
		return TopKResult{}, err
	}

	if opts.Shard != nil || opts.AccountID != uuid.Nil {
		var targetShard int
		if opts.Shard != nil {
			targetShard = *opts.Shard
			if targetShard >= len(tbl.Shards) {
				return TopKResult{}, fmt.Errorf("admin: shard %d out of range (table has %d shards)", targetShard, len(tbl.Shards))
			}
		} else {
			targetShard = tbl.ShardOf(opts.AccountID)
			if targetShard < 0 {
				return TopKResult{}, fmt.Errorf("admin: table has no shards")
			}
		}
		primary := tbl.Shards[targetShard].Primary
		if primary == "" {
			return TopKResult{}, fmt.Errorf("admin: shard %d has no primary", targetShard)
		}
		info, ok := tbl.Nodes[primary]
		if !ok || info.Addr == "" {
			return TopKResult{}, fmt.Errorf("admin: primary node %q of shard %d has no address", primary, targetShard)
		}
		req.Shard = &targetShard
		reply, err := askOne[DebugTopKReply](ctx, c, info.Addr, req, topKTimeout)
		if err != nil {
			return TopKResult{}, err
		}
		return TopKResult{
			Nodes:    1,
			Shards:   reply.Shards,
			Snapshot: reply.Snapshot,
		}, nil
	}

	names := slices.Sorted(maps.Keys(tbl.Nodes))
	if len(names) == 0 {
		return TopKResult{}, nil
	}

	type nodeOutcome struct {
		name  string
		reply DebugTopKReply
		err   error
	}
	outcomes := make([]nodeOutcome, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		addr := tbl.Nodes[name].Addr
		wg.Add(1)
		go func(idx int, nodeName, nodeAddr string) {
			defer wg.Done()
			reply, err := askOne[DebugTopKReply](ctx, c, nodeAddr, req, topKTimeout)
			outcomes[idx] = nodeOutcome{
				name:  nodeName,
				reply: reply,
				err:   err,
			}
		}(i, name, addr)
	}
	wg.Wait()

	var snaps []memory.TopKSnapshot
	var nodeErrors map[string]string
	nodesOK := 0
	totalShards := 0
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = map[string]string{}
			}
			nodeErrors[o.name] = o.err.Error()
			continue
		}
		nodesOK++
		totalShards += o.reply.Shards
		snaps = append(snaps, o.reply.Snapshot)
	}

	res := TopKResult{
		Nodes:      nodesOK,
		Shards:     totalShards,
		NodeErrors: nodeErrors,
		Snapshot:   memory.MergeTopK(snaps, opts.TopN),
	}
	if nodesOK == 0 && len(nodeErrors) > 0 {
		return res, fmt.Errorf("admin: all %d nodes failed to answer topk", len(nodeErrors))
	}
	return res, nil
}
