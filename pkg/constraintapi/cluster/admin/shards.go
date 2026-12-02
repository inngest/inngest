package admin

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

const (
	shardsTimeout     = 5 * time.Second
	defaultShardsTopN = 20
	maxShardsTopN     = 256
)

// DebugShardsRequest asks one node for the per-shard health and load summary of
// every open primary shard it owns.
type DebugShardsRequest struct{}

// DebugShardsReply is the answer to a DebugShardsRequest.
type DebugShardsReply struct {
	Node   string                 `json:"node"`
	Shards []cluster.ShardSummary `json:"shards"`
	Error  string                 `json:"error,omitempty"`
}

func (r DebugShardsReply) replyError() string { return r.Error }

func init() {
	registerJSON[DebugShardsRequest](cluster.MessageIDAdmin+20, 1)
	registerJSON[DebugShardsReply](cluster.MessageIDAdmin+21, 1)
}

func (s *Server) onDebugShards(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	_ = st.Send(DebugShardsReply{
		Node:   s.node.Status().Name,
		Shards: s.node.ShardsSummary(),
	})
}

// ShardsOptions configures (*Client).Shards.
type ShardsOptions struct {
	// TopN limits the number of shards returned.  Values <= 0 default to 20;
	// values > 256 are capped to 256.
	TopN int `json:"top_n,omitempty"`
	// SortBy selects the descending sort key: "rps" (default/empty),
	// "limited_rps", "leases", "sets", "tail", "pending", or "lag".
	SortBy string `json:"sort_by,omitempty"`
	// SingleNode queries only the first reachable seed without fetching the
	// cluster table or fanning out across nodes.
	SingleNode bool `json:"single_node,omitempty"`
}

// ShardsResult is the merged, sorted hot-shard skew view.
type ShardsResult struct {
	Nodes       int                    `json:"nodes"`
	TotalShards int                    `json:"total_shards"`
	SortBy      string                 `json:"sort_by"`
	NodeErrors  map[string]string      `json:"node_errors,omitempty"`
	Shards      []cluster.ShardSummary `json:"shards"`
}

func normalizeShardsSort(sortBy string) (string, error) {
	switch sortBy {
	case "", "rps":
		return "rps", nil
	case "limited_rps", "leases", "sets", "tail", "pending", "lag":
		return sortBy, nil
	default:
		return "", fmt.Errorf("admin: invalid sort %q (valid: rps, limited_rps, leases, sets, tail, pending, lag)", sortBy)
	}
}

func normalizeShardsTopN(n int) int {
	if n <= 0 {
		return defaultShardsTopN
	}
	if n > maxShardsTopN {
		return maxShardsTopN
	}
	return n
}

func sortShardSummaries(shards []cluster.ShardSummary, sortBy string) {
	slices.SortFunc(shards, func(a, b cluster.ShardSummary) int {
		var c int
		switch sortBy {
		case "rps":
			c = cmp.Compare(b.EstRPS, a.EstRPS)
		case "limited_rps":
			c = cmp.Compare(b.EstLimitedRPS, a.EstLimitedRPS)
		case "leases":
			c = cmp.Compare(b.LiveLeases, a.LiveLeases)
		case "sets":
			c = cmp.Compare(b.LiveSets, a.LiveSets)
		case "tail":
			c = cmp.Compare(b.TailBytes, a.TailBytes)
		case "pending":
			c = cmp.Compare(b.Pending, a.Pending)
		case "lag":
			c = cmp.Compare(b.MaxLag, a.MaxLag)
		}
		if c != 0 {
			return c
		}
		if c := cmp.Compare(b.EstRPS, a.EstRPS); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LiveLeases, a.LiveLeases); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LiveSets, a.LiveSets); c != 0 {
			return c
		}
		return cmp.Compare(a.Shard, b.Shard)
	})
}

// Shards fetches per-shard load, live-state, and replication summaries across
// the cluster (or from a single seed when opts.SingleNode is true), sorts them
// descending by opts.SortBy, and truncates to opts.TopN.
func (c *Client) Shards(ctx context.Context, opts ShardsOptions) (ShardsResult, error) {
	sortBy, err := normalizeShardsSort(opts.SortBy)
	if err != nil {
		return ShardsResult{}, err
	}
	topN := normalizeShardsTopN(opts.TopN)

	if opts.SingleNode {
		reply, err := askFirst[DebugShardsReply](ctx, c, DebugShardsRequest{}, shardsTimeout)
		if err != nil {
			return ShardsResult{}, err
		}
		shards := slices.Clone(reply.Shards)
		total := len(shards)
		sortShardSummaries(shards, sortBy)
		if len(shards) > topN {
			shards = shards[:topN]
		}
		return ShardsResult{
			Nodes:       1,
			TotalShards: total,
			SortBy:      sortBy,
			Shards:      shards,
		}, nil
	}

	tbl, err := c.table(ctx)
	if err != nil {
		return ShardsResult{}, err
	}

	names := slices.Sorted(maps.Keys(tbl.Nodes))
	if len(names) == 0 {
		return ShardsResult{SortBy: sortBy}, nil
	}

	type nodeOutcome struct {
		name  string
		reply DebugShardsReply
		err   error
	}
	outcomes := make([]nodeOutcome, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		addr := tbl.Nodes[name].Addr
		wg.Add(1)
		go func(idx int, nodeName, nodeAddr string) {
			defer wg.Done()
			reply, err := askOne[DebugShardsReply](ctx, c, nodeAddr, DebugShardsRequest{}, shardsTimeout)
			outcomes[idx] = nodeOutcome{
				name:  nodeName,
				reply: reply,
				err:   err,
			}
		}(i, name, addr)
	}
	wg.Wait()

	byShard := map[int]cluster.ShardSummary{}
	var nodeErrors map[string]string
	nodesOK := 0
	for _, o := range outcomes {
		if o.err != nil {
			if nodeErrors == nil {
				nodeErrors = map[string]string{}
			}
			nodeErrors[o.name] = o.err.Error()
			continue
		}
		nodesOK++
		for _, s := range o.reply.Shards {
			if cur, exists := byShard[s.Shard]; !exists || s.Term > cur.Term {
				byShard[s.Shard] = s
			}
		}
	}

	var shards []cluster.ShardSummary
	if len(byShard) > 0 {
		shards = make([]cluster.ShardSummary, 0, len(byShard))
		for _, s := range byShard {
			shards = append(shards, s)
		}
		sortShardSummaries(shards, sortBy)
	}
	total := len(shards)
	if len(shards) > topN {
		shards = shards[:topN]
	}

	res := ShardsResult{
		Nodes:       nodesOK,
		TotalShards: total,
		SortBy:      sortBy,
		NodeErrors:  nodeErrors,
		Shards:      shards,
	}
	if nodesOK == 0 && len(nodeErrors) > 0 {
		return res, fmt.Errorf("admin: all %d nodes failed to answer shards", len(nodeErrors))
	}
	return res, nil
}
