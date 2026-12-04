package raftcoord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// DiscoverRequest asks a node whether it is in a cluster.  the node answers
// with one DiscoverReply, also while it has no cluster.
type DiscoverRequest struct{}

// DiscoverReply is a node's answer to a DiscoverRequest.
type DiscoverReply struct {
	ID       string
	RaftAddr string
	// Addr is the node's cluster transport address.
	Addr string
	// InCluster is true when the node's Raft membership has the node.  a
	// node with no cluster then joins it and does not bootstrap.
	InCluster bool
	// Fresh is the sorted IDs of the nodes with no cluster that the node saw
	// in its last discovery round, the node included.
	Fresh []string `json:",omitempty"`
	// Leader is the Raft ID of the leader that the node knows.  Recover on
	// another node refuses to run while it is set.
	Leader string `json:",omitempty"`
}

// discover runs one discovery round every heartbeat interval until this node
// is in a cluster.
func (c *Coordinator) discover() {
	for !c.inCluster() && !c.discoverRound() {
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(max(c.cfg.HeartbeatInterval, time.Millisecond)):
		}
	}
}

// discoverRound runs discoverOnce and counts its result.
func (c *Coordinator) discoverRound() bool {
	result := c.discoverOnce()
	c.metrics.events.Inc(evDiscovery, result, "")
	return result == "joined" || result == "bootstrapped"
}

// discoverOnce asks every node at the seeds whether it is in a cluster.  it
// returns true when this node joined a cluster or bootstrapped one.  only
// the first BootstrapExpect nodes by ID bootstrap, and only when each of
// them saw the same first nodes.  without that check, two nodes that saw
// different nodes can bootstrap two clusters.  it returns joined,
// bootstrapped, bootstrap_failed or waiting.
func (c *Coordinator) discoverOnce() string {
	timeout := min(cmp.Or(c.cfg.HeartbeatTimeout, applyTimeout), applyTimeout)
	askCtx, cancelAsk := context.WithTimeout(c.ctx, timeout)
	replies := c.askSeeds(askCtx)
	cancelAsk()
	// a node that a leader adds to Raft gets no cluster transport
	// addresses with the membership.  without these it cannot forward a
	// proposal before the leader is in the table.
	c.mu.Lock()
	for _, r := range replies {
		if r.ID != "" && r.ID != c.cfg.ID {
			c.addrs[raft.ServerID(r.ID)] = r.Addr
		}
	}
	c.mu.Unlock()
	// a node in a cluster adds this one with no vote.  a refusal comes when
	// this node is a voter in it already, and the next round sees that.
	seenCluster := false
	for addr, r := range replies {
		if !r.InCluster || r.ID == c.cfg.ID {
			continue
		}
		seenCluster = true
		joinCtx, cancelJoin := context.WithTimeout(c.ctx, timeout)
		err := c.send(joinCtx, addr, JoinRequest{
			ID:       c.cfg.ID,
			RaftAddr: c.raftAddr,
			Relay:    true,
		})
		cancelJoin()
		if err == nil {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Info("raft: joined cluster",
					"node", c.cfg.ID,
					"peer", r.ID,
					"peer_addr", addr,
				)
			}
			return "joined"
		}
		if errors.Is(err, cluster.ErrRemoved) {
			if c.cfg.Logger != nil {
				c.cfg.Logger.Warn("raft: join refused, node was replaced",
					"node", c.cfg.ID,
					"peer", r.ID,
					"peer_addr", addr,
				)
			}
			return "joined"
		}
	}
	// never fall through to bootstrap a second cluster when an existing
	// cluster was seen, even if every JoinRequest failed transiently.
	if seenCluster {
		c.mu.Lock()
		c.fresh = nil
		c.mu.Unlock()
		return "waiting"
	}

	byID := map[string]DiscoverReply{}
	for _, r := range replies {
		if !r.InCluster && r.ID != "" {
			byID[r.ID] = r
		}
	}
	byID[c.cfg.ID] = DiscoverReply{
		ID:       c.cfg.ID,
		RaftAddr: c.raftAddr,
		Addr:     c.cfg.Addr,
	}
	fresh := slices.Sorted(maps.Keys(byID))
	c.mu.Lock()
	c.fresh = fresh
	c.mu.Unlock()

	n := c.cfg.BootstrapExpect
	if len(fresh) < n || !slices.Contains(fresh[:n], c.cfg.ID) {
		return "waiting"
	}
	first := fresh[:n]
	var servers []raft.Server
	for _, id := range first {
		r := byID[id]
		if id != c.cfg.ID && (len(r.Fresh) < n || !slices.Equal(r.Fresh[:n], first)) {
			return "waiting"
		}
		servers = append(servers, raft.Server{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(id),
			Address:  raft.ServerAddress(r.RaftAddr),
		})
	}
	if c.raft().BootstrapCluster(raft.Configuration{Servers: servers}).Error() != nil {
		return "bootstrap_failed"
	}
	if c.cfg.Logger != nil {
		c.cfg.Logger.Info("raft: bootstrapped cluster",
			"node", c.cfg.ID,
			"voters", first,
		)
	}
	return "bootstrapped"
}

// askSeeds resolves every seed and sends a DiscoverRequest to each address
// at the same time.  it returns the replies by address.  an address that
// does not answer before ctx ends is left out.
func (c *Coordinator) askSeeds(ctx context.Context) map[string]DiscoverReply {
	resolve := c.cfg.Resolve
	if resolve == nil {
		resolve = resolveSeed
	}
	var addrs []string
	for _, seed := range c.cfg.Join {
		found, err := resolve(ctx, seed)
		if err != nil {
			continue
		}
		for _, addr := range found {
			if !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	replies := map[string]DiscoverReply{}
	for _, addr := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := c.ask(ctx, addr)
			if err != nil {
				return
			}
			mu.Lock()
			replies[addr] = r
			mu.Unlock()
		}()
	}
	wg.Wait()
	return replies
}

// ask sends one DiscoverRequest.  the stream is closed when ctx ends, which
// stops a blocked Recv.
func (c *Coordinator) ask(ctx context.Context, addr string) (DiscoverReply, error) {
	s, err := c.cfg.Transport.Dial(ctx, addr)
	if err != nil {
		return DiscoverReply{}, err
	}
	defer s.Close()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	if err := s.Send(DiscoverRequest{}); err != nil {
		return DiscoverReply{}, err
	}
	m, err := s.Recv()
	if err != nil {
		return DiscoverReply{}, err
	}
	r, ok := m.(DiscoverReply)
	if !ok {
		return DiscoverReply{}, fmt.Errorf("reply has type %T", m)
	}
	return r, nil
}

// DNSResolver performs DNS A/AAAA and SRV lookups for seed discovery.
type DNSResolver = clusternet.DNSResolver

// ResolveSeed resolves a single seed entry (static IP:port, DNS A/AAAA
// host:port, or DNS SRV name) into one or more host:port addresses.
func ResolveSeed(ctx context.Context, resolver DNSResolver, seed string) ([]string, error) {
	return clusternet.ResolveSeed(ctx, resolver, seed)
}

// ResolveSeeds resolves every seed in seeds and returns the deduplicated list
// of addresses in discovery order.
func ResolveSeeds(ctx context.Context, resolver DNSResolver, seeds []string) ([]string, error) {
	return clusternet.ResolveSeeds(ctx, resolver, seeds)
}

// resolveSeed resolves a single seed via clusternet using net.DefaultResolver.
func resolveSeed(ctx context.Context, seed string) ([]string, error) {
	return clusternet.ResolveSeed(ctx, nil, seed)
}

// inCluster is true when this node's Raft membership has this node.  a node
// gets it when it bootstraps or when a leader adds it.  a leader can send to
// this node's Raft address for a dead server that had the address before.
// this node then knows a leader and gets a membership without itself in it.
// without the check of its own ID it stops the discovery, never joins, and
// the dead server keeps its seats.
func (c *Coordinator) inCluster() bool {
	f := c.raft().GetConfiguration()
	if f.Error() != nil {
		return false
	}
	for _, s := range f.Configuration().Servers {
		if string(s.ID) == c.cfg.ID {
			return true
		}
	}
	return false
}

// handleDiscover answers a DiscoverRequest.  a node that was closed sends no
// answer.  without that, a closed node with no Raft membership reads as a
// node with no cluster, and other nodes count it to bootstrap.
func (c *Coordinator) handleDiscover(_ cluster.Message, s cluster.Stream) {
	defer s.Close()
	if c.ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	fresh := c.fresh
	c.mu.Unlock()
	_ = s.Send(DiscoverReply{
		ID:        c.cfg.ID,
		RaftAddr:  c.raftAddr,
		Addr:      c.cfg.Addr,
		InCluster: c.inCluster(),
		Fresh:     fresh,
		Leader:    c.Leader(),
	})
}
