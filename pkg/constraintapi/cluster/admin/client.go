package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
)

// askTimeout limits one status or table request to one node.  without it a
// seed that does not answer stops the client from asking the next seed.
const askTimeout = 2 * time.Second

// relayTimeout limits one relayed Raft request to one seed so a hanging seed
// does not spend the caller's full timeout before failing over to the next.
const relayTimeout = 12 * time.Second

// Client sends admin requests to the nodes of one cluster.
type Client struct {
	tr    cluster.Transport
	seeds []string
}

// NewClient returns a client that finds the cluster through seeds.  a seed
// is the cluster transport address of a node.
func NewClient(tr cluster.Transport, seeds []string) *Client {
	return &Client{
		tr:    tr,
		seeds: seeds,
	}
}

// ClusterStatus is the status of every node in the table of one seed.
type ClusterStatus struct {
	// Seed is the address of the seed that answered.
	Seed string
	// Table is the seed's table.
	Table *cluster.Table
	// Nodes is sorted by name.
	Nodes []NodeView
}

// NodeView is the answer of one node, or the error that took its place.
type NodeView struct {
	Name   string
	Addr   string
	Status *StatusReply `json:",omitempty"`
	// Error is the error text when the node did not answer.
	Error string `json:",omitempty"`
}

// Status asks the seeds in order until one answers.  then it asks every node
// in that seed's table at the same time and returns when all of them have
// answered or failed.  a seed that is not in its own table is in the result
// too.
func (c *Client) Status(ctx context.Context) (ClusterStatus, error) {
	var seed string
	var first StatusReply
	err := c.askSeeds(func(addr string) error {
		reply, err := c.status(ctx, addr)
		seed, first = addr, reply
		return err
	})
	if err != nil {
		return ClusterStatus{}, err
	}

	out := ClusterStatus{
		Seed:  seed,
		Table: first.Table,
	}
	if _, ok := first.Table.Nodes[first.Node.Name]; !ok {
		out.Nodes = append(out.Nodes, NodeView{
			Name:   first.Node.Name,
			Addr:   seed,
			Status: &first,
		})
	}
	for _, name := range slices.Sorted(maps.Keys(first.Table.Nodes)) {
		out.Nodes = append(out.Nodes, NodeView{
			Name: name,
			Addr: first.Table.Nodes[name].Addr,
		})
	}
	var wg sync.WaitGroup
	for i := range out.Nodes {
		v := &out.Nodes[i]
		if v.Status != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			reply, err := c.status(ctx, v.Addr)
			if err != nil {
				v.Error = err.Error()
				return
			}
			v.Status = &reply
		}()
	}
	wg.Wait()
	slices.SortStableFunc(out.Nodes, func(a, b NodeView) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// Drain asks the node with this name to drain and waits for the result.
// the node drains for timeout, or for DefaultDrainTimeout when timeout is
// zero, also when ctx ends first.
func (c *Client) Drain(ctx context.Context, node string, timeout time.Duration) error {
	tbl, err := c.table(ctx)
	if err != nil {
		return err
	}
	info, ok := tbl.Nodes[node]
	if !ok {
		return fmt.Errorf("admin: node %q is not in the table", node)
	}
	m, err := c.call(ctx, info.Addr, DrainRequest{Timeout: timeout})
	if err != nil {
		return fmt.Errorf("admin: drain node %q: %w", node, err)
	}
	reply, ok := m.(DrainReply)
	if !ok {
		return fmt.Errorf("admin: node %q sent a %T", node, m)
	}
	if reply.Error != "" {
		return fmt.Errorf("admin: drain node %q: %s", node, reply.Error)
	}
	return nil
}

// Replace gives the seats of the node old to the node by.  it sends the
// request to the seeds in order until one answers with an error that does
// not wrap cluster.ErrUnavailable.  the seed sends it on to the Raft leader.
func (c *Client) Replace(ctx context.Context, old, by string) error {
	return c.relay(ctx, raftcoord.ReplaceRequest{
		Old:   old,
		New:   by,
		Relay: true,
	})
}

// Init creates the shards of the table.  an empty nodes means every node
// that the table of a seed has, sorted by name.  the request goes to the
// Raft leader as Replace does.
func (c *Client) Init(ctx context.Context, shards, rf int, nodes []string) error {
	if len(nodes) == 0 {
		tbl, err := c.table(ctx)
		if err != nil {
			return err
		}
		nodes = slices.Sorted(maps.Keys(tbl.Nodes))
	}
	cmd, err := cluster.EncodeCommand(cluster.Init{
		Shards: shards,
		RF:     rf,
		Nodes:  nodes,
	})
	if err != nil {
		return err
	}
	return c.relay(ctx, raftcoord.ProposeRequest{
		Command: cmd,
		Relay:   true,
	})
}

// relay sends a request that a raftcoord node answers with a Reply.  an
// error that wraps cluster.ErrUnavailable can come from a seed that knows no
// Raft leader, so the next seed gets the request.
func (c *Client) relay(ctx context.Context, req cluster.Message) error {
	return c.askSeeds(func(addr string) error {
		sctx, cancel := context.WithTimeout(ctx, relayTimeout)
		defer cancel()
		m, err := c.call(sctx, addr, req)
		if err != nil {
			return fmt.Errorf("%w: %w", cluster.ErrUnavailable, err)
		}
		reply, ok := m.(raftcoord.Reply)
		if !ok {
			return fmt.Errorf("%w: %s sent a %T", cluster.ErrUnavailable, addr, m)
		}
		return replyErr(reply)
	})
}

// askSeeds calls ask with every seed in order.  it stops at the first error
// that does not wrap cluster.ErrUnavailable.
func (c *Client) askSeeds(ask func(addr string) error) error {
	err := errors.New("admin: no seeds")
	for _, addr := range c.seeds {
		if err = ask(addr); !errors.Is(err, cluster.ErrUnavailable) {
			return err
		}
	}
	return err
}

// table returns the table of the first seed that answers.
func (c *Client) table(ctx context.Context) (*cluster.Table, error) {
	var tbl *cluster.Table
	err := c.askSeeds(func(addr string) error {
		ctx, cancel := context.WithTimeout(ctx, askTimeout)
		defer cancel()
		m, err := c.call(ctx, addr, cluster.TableRequest{})
		if err != nil {
			return fmt.Errorf("%w: %w", cluster.ErrUnavailable, err)
		}
		reply, ok := m.(cluster.TableReply)
		if !ok || reply.Table == nil {
			return fmt.Errorf("%w: %s sent no table", cluster.ErrUnavailable, addr)
		}
		tbl = reply.Table
		return nil
	})
	return tbl, err
}

// status asks one node for its status.  every error wraps
// cluster.ErrUnavailable.
func (c *Client) status(ctx context.Context, addr string) (StatusReply, error) {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	m, err := c.call(ctx, addr, StatusRequest{})
	if err != nil {
		return StatusReply{}, fmt.Errorf("%w: %w", cluster.ErrUnavailable, err)
	}
	reply, ok := m.(StatusReply)
	if !ok || reply.Table == nil {
		return StatusReply{}, fmt.Errorf("%w: %s sent no status", cluster.ErrUnavailable, addr)
	}
	return reply, nil
}

// call opens a stream to addr, sends req and returns the first answer.  the
// stream is closed when ctx ends, which stops a blocked Recv.
func (c *Client) call(ctx context.Context, addr string, req cluster.Message) (cluster.Message, error) {
	s, err := c.tr.Dial(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	if err := s.Send(req); err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	m, err := s.Recv()
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	return m, nil
}

// remoteError keeps the text of an error from a raftcoord node and unwraps
// to the cluster error that the Reply's Status names.
type remoteError struct {
	text string
	base error
}

func (e *remoteError) Error() string { return e.text }
func (e *remoteError) Unwrap() error { return e.base }

func replyErr(r raftcoord.Reply) error {
	var base error
	switch r.Status {
	case raftcoord.StatusOK:
		return nil
	case raftcoord.StatusRejected:
		base = cluster.ErrRejected
	case raftcoord.StatusUnavailable:
		base = cluster.ErrUnavailable
	case raftcoord.StatusRemoved:
		base = cluster.ErrRemoved
	default:
		return errors.New(r.Error)
	}
	return &remoteError{
		text: r.Error,
		base: base,
	}
}
