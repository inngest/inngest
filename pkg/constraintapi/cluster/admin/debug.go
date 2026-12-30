package admin

import (
	"context"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
)

// discoverTimeout limits a debug discovery round on one node.  the node
// stops the round at its heartbeat timeout or at 10 s.
const discoverTimeout = 12 * time.Second

// errNoRaft is the error of a Raft debug request to a node that runs no
// Raft.
const errNoRaft = "the node runs no Raft"

// DebugRaftRequest asks one node for its Raft state.
type DebugRaftRequest struct{}

// DebugRaftReply is the answer to a DebugRaftRequest.
type DebugRaftReply struct {
	Stats raftcoord.RaftStats
	Error string `json:",omitempty"`
}

// DebugReportsRequest asks one node what its controller knows about every
// node.
type DebugReportsRequest struct{}

// DebugReportsReply is the answer to a DebugReportsRequest.
type DebugReportsReply struct {
	Reports raftcoord.Reports
	Error   string `json:",omitempty"`
}

// DebugShardRequest asks one node for the state of its replica of a shard.
type DebugShardRequest struct {
	Shard int
}

// DebugShardReply is the answer to a DebugShardRequest.
type DebugShardReply struct {
	Node  string
	Shard cluster.ShardDebug
	Error string `json:",omitempty"`
}

// DebugDiscoverRequest asks one node to run one discovery round that does
// not join or bootstrap.
type DebugDiscoverRequest struct{}

// DebugDiscoverReply is the answer to a DebugDiscoverRequest.
type DebugDiscoverReply struct {
	Node      string
	Discovery raftcoord.Discovery
	Error     string `json:",omitempty"`
}

// DebugReadyRequest asks one node why it is not ready.
type DebugReadyRequest struct{}

// DebugReadyReply is the answer to a DebugReadyRequest.
type DebugReadyReply struct {
	Node string
	// Unready is the text that /ready answers with, or "" when the node is
	// ready.  it is the answer of a node with a health server, except that a
	// node that closes no longer answers here.
	Unready string `json:",omitempty"`
}

func (r DebugRaftReply) replyError() string     { return r.Error }
func (r DebugReportsReply) replyError() string  { return r.Error }
func (r DebugShardReply) replyError() string    { return r.Error }
func (r DebugDiscoverReply) replyError() string { return r.Error }
func (r DebugReadyReply) replyError() string    { return "" }

func init() {
	registerJSON[DebugRaftRequest](cluster.MessageIDAdmin+6, 1)
	registerJSON[DebugRaftReply](cluster.MessageIDAdmin+7, 1)
	registerJSON[DebugReportsRequest](cluster.MessageIDAdmin+8, 1)
	registerJSON[DebugReportsReply](cluster.MessageIDAdmin+9, 1)
	registerJSON[DebugShardRequest](cluster.MessageIDAdmin+10, 1)
	registerJSON[DebugShardReply](cluster.MessageIDAdmin+11, 1)
	registerJSON[DebugDiscoverRequest](cluster.MessageIDAdmin+12, 1)
	registerJSON[DebugDiscoverReply](cluster.MessageIDAdmin+13, 1)
	registerJSON[DebugReadyRequest](cluster.MessageIDAdmin+14, 1)
	registerJSON[DebugReadyReply](cluster.MessageIDAdmin+15, 1)
}

// RaftDebug is the Raft state a node shows to the debug requests.
// *raftcoord.Coordinator implements it.  the debug server reads it from the
// Membership that NewServer gets.
type RaftDebug interface {
	RaftStats() raftcoord.RaftStats
	Reports() raftcoord.Reports
	DiscoverRound(ctx context.Context) raftcoord.Discovery
	TargetVoters() int
}

// handleDebug adds the handlers of the debug requests to mux.
func (s *Server) handleDebug(mux *cluster.Mux) {
	mux.Handle(DebugRaftRequest{}, s.onDebugRaft)
	mux.Handle(DebugReportsRequest{}, s.onDebugReports)
	mux.Handle(DebugShardRequest{}, s.onDebugShard)
	mux.Handle(DebugDiscoverRequest{}, s.onDebugDiscover)
	mux.Handle(DebugReadyRequest{}, s.onDebugReady)
	mux.Handle(DebugTopKRequest{}, s.onDebugTopK)
	mux.Handle(DebugAccountRequest{}, s.onDebugAccount)
	mux.Handle(DebugShardsRequest{}, s.onDebugShards)
}

func (s *Server) raftDebug() (RaftDebug, bool) {
	d, ok := s.members.(RaftDebug)
	return d, ok
}

func (s *Server) onDebugRaft(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	reply := DebugRaftReply{}
	if d, ok := s.raftDebug(); ok {
		reply.Stats = d.RaftStats()
	} else {
		reply.Error = errNoRaft
	}
	_ = st.Send(reply)
}

func (s *Server) onDebugReports(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	reply := DebugReportsReply{}
	if d, ok := s.raftDebug(); ok {
		reply.Reports = d.Reports()
	} else {
		reply.Error = errNoRaft
	}
	_ = st.Send(reply)
}

func (s *Server) onDebugShard(first cluster.Message, st cluster.Stream) {
	defer st.Close()
	shard := first.(DebugShardRequest).Shard
	reply := DebugShardReply{
		Node: s.node.Status().Name,
	}
	d, ok := s.node.ShardDebug(shard)
	if ok {
		reply.Shard = d
	} else {
		reply.Error = fmt.Sprintf("node %s has no replica of shard %d", reply.Node, shard)
	}
	_ = st.Send(reply)
}

func (s *Server) onDebugDiscover(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	reply := DebugDiscoverReply{
		Node: s.node.Status().Name,
	}
	if d, ok := s.raftDebug(); ok {
		reply.Discovery = d.DiscoverRound(context.Background())
	} else {
		reply.Error = errNoRaft
	}
	_ = st.Send(reply)
}

func (s *Server) onDebugReady(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	want := 0
	if d, ok := s.raftDebug(); ok {
		want = d.TargetVoters()
	}
	_ = st.Send(DebugReadyReply{
		Node:    s.node.Status().Name,
		Unready: NodeUnready(s.node, s.members, want),
	})
}

// debugReply is a debug answer that can carry the error text of the node.
type debugReply interface {
	cluster.Message
	replyError() string
}

// askOne sends req to addr and returns the answer of type R.  every error
// of the transport wraps cluster.ErrUnavailable.
func askOne[R debugReply](ctx context.Context, c *Client, addr string, req cluster.Message, timeout time.Duration) (R, error) {
	var zero R
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	m, err := c.call(ctx, addr, req)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", cluster.ErrUnavailable, err)
	}
	reply, ok := m.(R)
	if !ok {
		return zero, fmt.Errorf("%w: %s sent a %T", cluster.ErrUnavailable, addr, m)
	}
	if text := reply.replyError(); text != "" {
		return zero, fmt.Errorf("admin: %s: %s", addr, text)
	}
	return reply, nil
}

// askFirst sends req to the seeds in order and returns the first answer.
func askFirst[R debugReply](ctx context.Context, c *Client, req cluster.Message, timeout time.Duration) (R, error) {
	var out R
	err := c.askSeeds(func(addr string) error {
		reply, err := askOne[R](ctx, c, addr, req, timeout)
		out = reply
		return err
	})
	return out, err
}

// RaftStats returns the Raft state of the first seed that answers.
func (c *Client) RaftStats(ctx context.Context) (raftcoord.RaftStats, error) {
	reply, err := askFirst[DebugRaftReply](ctx, c, DebugRaftRequest{}, askTimeout)
	return reply.Stats, err
}

// Reports returns what the controller of the Raft leader knows about every
// node.  only the leader has reports, so when the first seed that answers is
// not the leader, Reports asks the leader at its address in the table.
func (c *Client) Reports(ctx context.Context) (raftcoord.Reports, error) {
	reply, err := askFirst[DebugReportsReply](ctx, c, DebugReportsRequest{}, askTimeout)
	if err != nil {
		return raftcoord.Reports{}, err
	}
	r := reply.Reports
	if r.IsLeader || r.LeaderAddr == "" {
		return r, nil
	}
	reply, err = askOne[DebugReportsReply](ctx, c, r.LeaderAddr, DebugReportsRequest{}, askTimeout)
	if err != nil {
		return r, fmt.Errorf("admin: ask the Raft leader %s: %w", r.Leader, err)
	}
	return reply.Reports, nil
}

// ShardDebug returns the state of the first seed's replica of a shard.
func (c *Client) ShardDebug(ctx context.Context, shard int) (cluster.ShardDebug, error) {
	reply, err := askFirst[DebugShardReply](ctx, c, DebugShardRequest{Shard: shard}, askTimeout)
	return reply.Shard, err
}

// Discover runs one discovery round on the first seed that answers.  the
// round does not join or bootstrap.
func (c *Client) Discover(ctx context.Context) (raftcoord.Discovery, error) {
	reply, err := askFirst[DebugDiscoverReply](ctx, c, DebugDiscoverRequest{}, discoverTimeout)
	return reply.Discovery, err
}

// Ready returns the name of the first seed that answers and why it is not
// ready, or "" when it is ready.
func (c *Client) Ready(ctx context.Context) (DebugReadyReply, error) {
	return askFirst[DebugReadyReply](ctx, c, DebugReadyRequest{}, askTimeout)
}

// Table returns the table of the first seed that answers.
func (c *Client) Table(ctx context.Context) (*cluster.Table, error) {
	return c.table(ctx)
}
