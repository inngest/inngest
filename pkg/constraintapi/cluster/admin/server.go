// Package admin is the operator API of a cluster node.  it shares the
// cluster transport and the Mux with the node.
package admin

import (
	"context"
	"encoding/json"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
)

// DefaultDrainTimeout is how long a node drains when the DrainRequest gives
// no timeout.
const DefaultDrainTimeout = 30 * time.Second

// MaxDrainTimeout caps DrainRequest.Timeout so a caller cannot keep a drain
// goroutine running indefinitely.
const MaxDrainTimeout = 5 * time.Minute

// StatusRequest asks one node for its status.  the node answers with one
// StatusReply.
type StatusRequest struct{}

// StatusReply is one node's view of itself and of the cluster.
type StatusReply struct {
	Node cluster.NodeStatus
	// Table is the newest table the node has acted on.
	Table *cluster.Table
	// Members and Leader are the Raft membership and the Raft leader that
	// this node knows.  they are empty when the node runs no Raft.
	Members []raftcoord.Member `json:",omitempty"`
	Leader  string             `json:",omitempty"`
	// MembersError is the error text when the node cannot read the Raft
	// membership.
	MembersError string `json:",omitempty"`
}

// DrainRequest asks one node to run Node.Drain.  the node answers with one
// DrainReply when the drain ends.
type DrainRequest struct {
	// Timeout limits the drain.  zero means DefaultDrainTimeout.
	Timeout time.Duration `json:",omitempty"`
}

// DrainReply is the result of a drain.
type DrainReply struct {
	// Error is the error text of the drain.  it is empty when the drain
	// moved every primary seat and left every in-sync set.
	Error string `json:",omitempty"`
}

// the offsets below are the wire IDs of the messages, and the second
// argument is the protocol version that introduced each one.  the bodies are
// JSON because an operator sends few of them.  a body with a field that the
// type does not have decodes with no error, so a CLI of another release
// reads the status of a node.
func init() {
	registerJSON[StatusRequest](cluster.MessageIDAdmin, 1)
	registerJSON[StatusReply](cluster.MessageIDAdmin+1, 1)
	registerJSON[DrainRequest](cluster.MessageIDAdmin+2, 1)
	registerJSON[DrainReply](cluster.MessageIDAdmin+3, 1)
}

func registerJSON[M any](id uint8, version int) {
	var zero M
	cluster.RegisterMessage(id, version, zero, func(dst []byte, m cluster.Message) ([]byte, error) {
		body, err := json.Marshal(m)
		return append(dst, body...), err
	}, func(b []byte) (cluster.Message, error) {
		var m M
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
		return m, nil
	})
}

// Membership is the Raft view a node reports in its status.
// *raftcoord.Coordinator implements it.
type Membership interface {
	Members() ([]raftcoord.Member, error)
	Leader() string
}

// Server answers the admin messages for one node.
type Server struct {
	node            *cluster.Node
	members         Membership
	maxDrainTimeout time.Duration
}

// NewServer adds the admin handlers to mux.  members is nil when the node
// runs no Raft.
func NewServer(node *cluster.Node, members Membership, mux *cluster.Mux) *Server {
	s := &Server{
		node:            node,
		members:         members,
		maxDrainTimeout: MaxDrainTimeout,
	}
	mux.Handle(StatusRequest{}, s.onStatus)
	mux.Handle(DrainRequest{}, s.onDrain)
	s.handleDebug(mux)
	s.handleRecover(mux)
	return s
}

func (s *Server) onStatus(_ cluster.Message, st cluster.Stream) {
	defer st.Close()
	reply := StatusReply{
		Node:  s.node.Status(),
		Table: s.node.Table(),
	}
	if s.members != nil {
		reply.Leader = s.members.Leader()
		members, err := s.members.Members()
		if err != nil {
			reply.MembersError = err.Error()
		}
		reply.Members = members
	}
	_ = st.Send(reply)
}

// onDrain answers when the drain ends.  the drain goes on to its timeout
// when the client goes away, so a drain that a client started is not left
// half done.
func (s *Server) onDrain(first cluster.Message, st cluster.Stream) {
	defer st.Close()
	timeout := first.(DrainRequest).Timeout
	if timeout <= 0 {
		timeout = DefaultDrainTimeout
	}
	if s.maxDrainTimeout > 0 && timeout > s.maxDrainTimeout {
		timeout = s.maxDrainTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	reply := DrainReply{}
	if err := s.node.Drain(ctx); err != nil {
		reply.Error = err.Error()
	}
	_ = st.Send(reply)
}
