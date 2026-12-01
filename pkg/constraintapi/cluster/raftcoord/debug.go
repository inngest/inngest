package raftcoord

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
)

// RaftStats is this node's Raft state for an operator.
type RaftStats struct {
	ID string
	// State is follower, candidate, leader or shutdown.
	State string
	// Leader is the Raft ID of the leader that this node knows.
	Leader string
	// TargetVoters is the number of voters that the leader keeps in Raft.
	TargetVoters int
	Members      []Member
	// MembersError is the error text when the membership is not readable.
	MembersError string `json:",omitempty"`
	// Stats is the output of raft.Raft.Stats.
	Stats map[string]string
}

// RaftStats returns this node's Raft state.  it changes nothing.
func (c *Coordinator) RaftStats() RaftStats {
	r := c.raft()
	st := RaftStats{
		ID:           c.cfg.ID,
		State:        r.State().String(),
		Leader:       c.Leader(),
		TargetVoters: c.targetVoters(),
		Stats:        r.Stats(),
	}
	members, err := c.Members()
	if err != nil {
		st.MembersError = err.Error()
	}
	st.Members = members
	return st
}

// TargetVoters is the number of voters that the leader keeps in Raft.
func (c *Coordinator) TargetVoters() int {
	return c.targetVoters()
}

// Reports is what the controller of this node knows about every node.  only
// the Raft leader gets reports, so on any other node Nodes has no report.
type Reports struct {
	ID string
	// Leader is the Raft ID of the leader that this node knows.  LeaderAddr
	// is its cluster transport address in the table.
	Leader     string
	LeaderAddr string `json:",omitempty"`
	// IsLeader is true when this node's controller runs.
	IsLeader bool
	// LeaderFor is how long this node has been the leader.
	LeaderFor time.Duration `json:",omitempty"`
	// Grace is the time until the controller of a new leader starts to
	// plan.  it is zero when the controller plans.
	Grace            time.Duration `json:",omitempty"`
	HeartbeatTimeout time.Duration
	ReplaceAfter     time.Duration
	// Nodes is every node of the table and every node that reported,
	// sorted by name.
	Nodes []NodeReport
	// Replace is what the controller proposes now to give the seats of dead
	// nodes to spares.  it is empty on a node that is not the leader.
	Replace []cluster.ReplaceNode `json:",omitempty"`
}

// NodeReport is the last report of one node as the leader sees it.
type NodeReport struct {
	Node string
	// BootID is the boot ID in the table.
	BootID string
	// Reported is true when the leader has a report from that boot ID.
	Reported bool
	// Age is the age of the last report.
	Age time.Duration `json:",omitempty"`
	// DeadFor is the time the controller counts toward ReplaceAfter.  it
	// starts at the last report, or when this node became the leader.  for
	// a node with no seat it starts at its registration when that is later.
	DeadFor time.Duration `json:",omitempty"`
	// Live is true while the last report is younger than the heartbeat
	// timeout.
	Live   bool
	Seats  int
	InRaft bool
	Voter  bool
	// LSN is the last LSN of every replica in the last report, by shard.
	LSN map[int]uint64 `json:",omitempty"`
}

// Reports returns what the controller of this node knows about every node
// and what it proposes now to replace dead nodes.  it proposes nothing.
func (c *Coordinator) Reports() Reports {
	var servers []raft.Server
	if f := c.raft().GetConfiguration(); f.Error() == nil {
		servers = f.Configuration().Servers
	}
	leader := c.Leader()
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	table := c.table
	out := Reports{
		ID:               c.cfg.ID,
		Leader:           leader,
		IsLeader:         c.leader,
		HeartbeatTimeout: c.cfg.HeartbeatTimeout,
		ReplaceAfter:     cmp.Or(c.cfg.ReplaceAfter, defaultReplaceAfter),
	}
	out.LeaderAddr = table.Nodes[out.Leader].Addr
	if c.leader {
		out.LeaderFor = now.Sub(c.leaderSince)
		out.Grace = max(c.graceUntil.Sub(now), 0)
	}

	names := map[string]bool{}
	for name := range table.Nodes {
		names[name] = true
	}
	for name := range c.reports {
		names[name] = true
	}
	seats := map[string]int{}
	for _, row := range table.Shards {
		for _, n := range row.Replicas {
			seats[n]++
		}
	}
	inRaft := map[string]raft.Server{}
	for _, s := range servers {
		inRaft[string(s.ID)] = s
	}
	live := c.liveAt(table, now)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		s, ok := inRaft[name]
		nr := NodeReport{
			Node:   name,
			BootID: table.Nodes[name].BootID,
			Live:   live(name),
			Seats:  seats[name],
			InRaft: ok,
			Voter:  ok && s.Suffrage == raft.Voter,
		}
		since := c.leaderSince
		if r, ok := c.reports[name]; ok && r.bootID == nr.BootID {
			nr.Reported = true
			nr.Age = now.Sub(r.at)
			nr.LSN = maps.Clone(r.lsn)
			since = r.at
		}
		if r, ok := c.registered[name]; ok && seats[name] == 0 && r.bootID == nr.BootID && r.at.After(since) {
			since = r.at
		}
		if c.leader {
			nr.DeadFor = now.Sub(since)
		}
		out.Nodes = append(out.Nodes, nr)
	}
	if c.leader && len(table.Shards) > 0 {
		out.Replace = c.planReplace(table, live, now, servers)
	}
	return out
}

// SeedReply is the answer of one address in a discovery round.
type SeedReply struct {
	Addr  string
	Reply DiscoverReply
}

// Discovery is one discovery round as an operator sees it.
type Discovery struct {
	// Seeds is the seeds of this node.  Replies has an entry for each
	// address they resolve to that answered, sorted by address.
	Seeds   []string
	Replies []SeedReply
}

// DiscoverRound asks every address of the seeds whether it is in a cluster,
// as the discovery does.  it does not join or bootstrap.
func (c *Coordinator) DiscoverRound(ctx context.Context) Discovery {
	timeout := min(cmp.Or(c.cfg.HeartbeatTimeout, applyTimeout), applyTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	replies := c.askSeeds(ctx)
	out := Discovery{
		Seeds: slices.Clone(c.cfg.Join),
	}
	for _, addr := range slices.Sorted(maps.Keys(replies)) {
		out.Replies = append(out.Replies, SeedReply{
			Addr:  addr,
			Reply: replies[addr],
		})
	}
	return out
}
