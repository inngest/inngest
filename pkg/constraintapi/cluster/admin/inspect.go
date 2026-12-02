package admin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
)

// inspectTimeout bounds one DebugAccountRequest to a single node.
const inspectTimeout = 5 * time.Second

// DebugAccountRequest asks one node for the live constraint counter state of an
// account (optionally filtered to a single function) on its owning shard.
type DebugAccountRequest struct {
	AccountID  string `json:"account_id"`
	FunctionID string `json:"function_id,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// DebugAccountReply is the answer to a DebugAccountRequest.
type DebugAccountReply struct {
	Node     string                        `json:"node"`
	Shard    int                           `json:"shard"`
	Snapshot memory.AccountInspectSnapshot `json:"snapshot"`
	Error    string                        `json:"error,omitempty"`
}

func (r DebugAccountReply) replyError() string { return r.Error }

func init() {
	registerJSON[DebugAccountRequest](cluster.MessageIDAdmin+18, 1)
	registerJSON[DebugAccountReply](cluster.MessageIDAdmin+19, 1)
}

func (s *Server) onDebugAccount(first cluster.Message, st cluster.Stream) {
	defer st.Close()
	req := first.(DebugAccountRequest)
	reply := DebugAccountReply{
		Node:  s.node.Status().Name,
		Shard: -1,
	}
	acctID, err := uuid.Parse(req.AccountID)
	if err != nil || acctID == uuid.Nil {
		reply.Error = fmt.Sprintf("invalid account_id %q", req.AccountID)
		_ = st.Send(reply)
		return
	}
	opts := memory.AccountInspectOptions{
		AccountID: acctID,
		Limit:     req.Limit,
	}
	if req.FunctionID != "" {
		fnID, err := uuid.Parse(req.FunctionID)
		if err != nil {
			reply.Error = fmt.Sprintf("invalid function_id %q: %v", req.FunctionID, err)
			_ = st.Send(reply)
			return
		}
		opts.FunctionID = fnID
	}

	snap, shard, err := s.node.InspectAccount(opts)
	if err != nil {
		reply.Shard = shard
		reply.Error = err.Error()
		_ = st.Send(reply)
		return
	}
	reply.Shard = shard
	reply.Snapshot = snap
	_ = st.Send(reply)
}

// AccountInspectOptions configures (*Client).InspectAccount.
type AccountInspectOptions struct {
	AccountID  uuid.UUID `json:"account_id"`
	FunctionID uuid.UUID `json:"function_id,omitempty"`
	Limit      int       `json:"limit,omitempty"`
	// SingleNode sends the request directly to the first reachable seed without
	// fetching the cluster table or routing to the shard's primary.
	SingleNode bool `json:"single_node,omitempty"`
}

// AccountInspectResult is the live counter snapshot returned by InspectAccount.
type AccountInspectResult struct {
	Node     string                        `json:"node"`
	Shard    int                           `json:"shard"`
	Snapshot memory.AccountInspectSnapshot `json:"snapshot"`
}

// InspectAccount fetches the live constraint counter state for opts.AccountID
// (optionally filtered to opts.FunctionID).
//
// When opts.SingleNode is false, InspectAccount fetches the shard table, finds
// the primary of the shard owning opts.AccountID, and sends a single RPC
// directly to that primary.
func (c *Client) InspectAccount(ctx context.Context, opts AccountInspectOptions) (AccountInspectResult, error) {
	if opts.AccountID == uuid.Nil {
		return AccountInspectResult{}, errors.New("admin: account_id is required")
	}

	req := DebugAccountRequest{
		AccountID: opts.AccountID.String(),
		Limit:     opts.Limit,
	}
	if opts.FunctionID != uuid.Nil {
		req.FunctionID = opts.FunctionID.String()
	}

	if opts.SingleNode {
		reply, err := askFirst[DebugAccountReply](ctx, c, req, inspectTimeout)
		if err != nil {
			return AccountInspectResult{}, err
		}
		return AccountInspectResult{
			Node:     reply.Node,
			Shard:    reply.Shard,
			Snapshot: reply.Snapshot,
		}, nil
	}

	tbl, err := c.table(ctx)
	if err != nil {
		return AccountInspectResult{}, err
	}
	targetShard := tbl.ShardOf(opts.AccountID)
	if targetShard < 0 {
		return AccountInspectResult{}, errors.New("admin: table has no shards")
	}
	primary := tbl.Shards[targetShard].Primary
	if primary == "" {
		return AccountInspectResult{}, fmt.Errorf("admin: shard %d has no primary", targetShard)
	}
	info, ok := tbl.Nodes[primary]
	if !ok || info.Addr == "" {
		return AccountInspectResult{}, fmt.Errorf("admin: primary node %q of shard %d has no address", primary, targetShard)
	}

	reply, err := askOne[DebugAccountReply](ctx, c, info.Addr, req, inspectTimeout)
	if err != nil {
		return AccountInspectResult{}, err
	}
	return AccountInspectResult{
		Node:     reply.Node,
		Shard:    reply.Shard,
		Snapshot: reply.Snapshot,
	}, nil
}
