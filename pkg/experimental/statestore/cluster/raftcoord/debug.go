package raftcoord

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
)

// Member describes one server in the local Raft configuration.
type Member struct {
	// ID is the Raft server ID.  it is the node ID, '@' and the generation
	// of the Raft store of the process.
	ID       string `json:"id"`
	RaftAddr string `json:"raft_addr"`
	Addr     string `json:"addr,omitempty"`
	Suffrage string `json:"suffrage"`
	Voter    bool   `json:"voter"`
}

// Members returns the servers in the local Raft configuration, sorted by ID.
func (c *RaftCoordinator) Members() ([]Member, error) {
	if c == nil || c.raft == nil {
		return nil, raft.ErrRaftShutdown
	}
	f := c.raft.GetConfiguration()
	if err := f.Error(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	addrs := maps.Clone(c.addrs)
	tbl := c.table
	c.mu.Unlock()

	servers := f.Configuration().Servers
	out := make([]Member, 0, len(servers))
	for _, s := range servers {
		id := string(s.ID)
		nodeID := nodeIDOf(s.ID)
		addr := addrs[raft.ServerID(nodeID)]
		if addr == "" && tbl != nil {
			if row, ok := tbl.Nodes[nodeID]; ok {
				addr = row.Addr
			}
		}
		out = append(out, Member{
			ID:       id,
			RaftAddr: string(s.Address),
			Addr:     addr,
			Suffrage: s.Suffrage.String(),
			Voter:    s.Suffrage == raft.Voter,
		})
	}
	slices.SortFunc(out, func(a, b Member) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// Leader returns the Raft server ID of the currently known Raft leader, or an
// empty string if no leader is known.
func (c *RaftCoordinator) Leader() string {
	if c == nil || c.raft == nil {
		return ""
	}
	return c.LeaderID()
}

// RaftStats is a read-only snapshot of this coordinator's HashiCorp Raft state
// and committed FSM version.
type RaftStats struct {
	NodeID           string                 `json:"node_id"`
	State            string                 `json:"state"`
	Term             uint64                 `json:"term"`
	LastLogIndex     uint64                 `json:"last_log_index"`
	LastLogTerm      uint64                 `json:"last_log_term"`
	CommitIndex      uint64                 `json:"commit_index"`
	AppliedIndex     uint64                 `json:"applied_index"`
	FSMTableVersion  uint64                 `json:"fsm_table_version"`
	LeaderID         string                 `json:"leader_id,omitempty"`
	LeaderAddr       string                 `json:"leader_addr,omitempty"`
	LastContactMS    int64                  `json:"last_contact_ms"`
	NumPeers         int                    `json:"num_peers"`
	Voters           int                    `json:"voters"`
	NonVoters        int                    `json:"non_voters"`
	Members          []Member               `json:"members,omitempty"`
	MembersError     string                 `json:"members_error,omitempty"`
	AutoVoterReplace *AutoVoterReplaceDebug `json:"auto_voter_replace,omitempty"`
	Stats            map[string]string      `json:"stats,omitempty"`
}

// RaftStats returns a read-only snapshot of this node's Raft state.
func (c *RaftCoordinator) RaftStats() RaftStats {
	if c == nil || c.raft == nil {
		return RaftStats{State: raft.Shutdown.String()}
	}
	r := c.raft
	state := r.State()
	rawStats := r.Stats()

	var lastLogIndex, lastLogTerm uint64
	if v, err := strconv.ParseUint(rawStats["last_log_index"], 10, 64); err == nil {
		lastLogIndex = v
	} else {
		lastLogIndex = r.LastIndex()
	}
	if v, err := strconv.ParseUint(rawStats["last_log_term"], 10, 64); err == nil {
		lastLogTerm = v
	}

	var numPeers int
	if v, err := strconv.Atoi(rawStats["num_peers"]); err == nil {
		numPeers = v
	}

	var lastContactMS int64
	if at := r.LastContact(); state != raft.Leader && !at.IsZero() {
		if delta := time.Since(at); delta > 0 {
			lastContactMS = delta.Milliseconds()
		}
	}

	var fsmTableVersion uint64
	if tbl := c.Table(); tbl != nil {
		fsmTableVersion = tbl.Version
	}

	autoReplace := c.AutoVoterReplaceDebug()
	st := RaftStats{
		NodeID:           c.cfg.ID,
		State:            state.String(),
		Term:             r.CurrentTerm(),
		LastLogIndex:     lastLogIndex,
		LastLogTerm:      lastLogTerm,
		CommitIndex:      r.CommitIndex(),
		AppliedIndex:     r.AppliedIndex(),
		FSMTableVersion:  fsmTableVersion,
		LeaderID:         c.LeaderID(),
		LeaderAddr:       c.LeaderAddr(),
		LastContactMS:    lastContactMS,
		NumPeers:         numPeers,
		AutoVoterReplace: &autoReplace,
		Stats:            rawStats,
	}

	members, err := c.Members()
	if err != nil {
		st.MembersError = err.Error()
	} else {
		st.Members = members
		for _, m := range members {
			if m.Voter {
				st.Voters++
			} else {
				st.NonVoters++
			}
		}
	}
	return st
}

// ShardReportDebug summarizes one replica's latest reported WAL progress and
// latency telemetry for a single shard.
type ShardReportDebug struct {
	ShardID            uint32            `json:"shard_id"`
	Epoch              uint64            `json:"epoch"`
	Term               uint64            `json:"term"`
	LastTerm           uint64            `json:"last_term"`
	DurableLSN         uint64            `json:"durable_lsn"`
	AppliedLSN         uint64            `json:"applied_lsn"`
	CommittedLSN       uint64            `json:"committed_lsn"`
	Role               string            `json:"role"`
	Open               bool              `json:"open"`
	TermBarrierDurable bool              `json:"term_barrier_durable"`
	NeedsCatchup       bool              `json:"needs_catchup,omitempty"`
	KeptData           bool              `json:"kept_data,omitempty"`
	LocalApplyP99US    uint64            `json:"local_apply_p99_us,omitempty"`
	DiskReadP99US      uint64            `json:"disk_read_p99_us,omitempty"`
	QueueDepth         uint32            `json:"queue_depth,omitempty"`
	FollowerAckP99US   map[string]uint64 `json:"follower_ack_p99_us,omitempty"`
	UnhealthyErr       string            `json:"unhealthy_err,omitempty"`
}

// NodeReportDebug summarizes the leader's latest heartbeat report and lease
// view for a single storage node.
type NodeReportDebug struct {
	NodeID           string             `json:"node_id"`
	BootID           string             `json:"boot_id,omitempty"`
	Addr             string             `json:"addr,omitempty"`
	AZ               string             `json:"az,omitempty"`
	Reported         bool               `json:"reported"`
	AgeMS            int64              `json:"age_ms,omitempty"`
	LeaseRemainingMS int64              `json:"lease_remaining_ms,omitempty"`
	Alive            bool               `json:"alive"`
	Degraded         bool               `json:"degraded,omitempty"`
	Drain            bool               `json:"drain,omitempty"`
	Removed          bool               `json:"removed,omitempty"`
	InRaft           bool               `json:"in_raft"`
	Voter            bool               `json:"voter"`
	DiskFreeBytes    uint64             `json:"disk_free_bytes,omitempty"`
	DiskTotalBytes   uint64             `json:"disk_total_bytes,omitempty"`
	ShardCount       int                `json:"shard_count"`
	Shards           []ShardReportDebug `json:"shards,omitempty"`
}

// ReportsDebug is the coordinator's read-only view of every node's latest
// heartbeat report and lease status. Only the active Raft leader collects
// reports; on non-leaders IsLeader is false and Reported is false for every
// node.
type ReportsDebug struct {
	NodeID           string            `json:"node_id"`
	LeaderID         string            `json:"leader_id,omitempty"`
	LeaderAddr       string            `json:"leader_addr,omitempty"`
	IsLeader         bool              `json:"is_leader"`
	LeaderForMS      int64             `json:"leader_for_ms,omitempty"`
	GraceRemainingMS int64             `json:"grace_remaining_ms,omitempty"`
	LeaseTTLMS       int64             `json:"lease_ttl_ms"`
	MaxDriftMS       int64             `json:"max_drift_ms"`
	TableVersion     uint64            `json:"table_version"`
	Nodes            []NodeReportDebug `json:"nodes"`
}

// DebugReports returns a read-only snapshot of every node's latest heartbeat
// report and lease status as observed by this coordinator.
func (c *RaftCoordinator) DebugReports() ReportsDebug {
	if c == nil || c.raft == nil {
		return ReportsDebug{}
	}

	nowMono := c.clock.MonoNow()
	leaderID := c.LeaderID()
	leaderAddr := c.LeaderAddr()

	var (
		isLeader    bool
		leaderSince time.Duration
		reports     map[string]cluster.NodeReportState
		graceUntil  time.Duration
	)
	if c.IsLeader() {
		c.leaderMu.Lock()
		if _, active := c.activeLeaderTerm(); active && c.leases != nil {
			snap := c.leases.Snapshot()
			if snap.IsLeader {
				isLeader = true
				leaderSince = c.leaderSinceMono
				reports = snap.Reports
				graceUntil = snap.GraceUntil
			}
		}
		c.leaderMu.Unlock()
	}

	c.mu.Lock()
	tbl := c.table
	addrs := maps.Clone(c.addrs)
	c.mu.Unlock()

	var leaseTTL, maxDrift time.Duration
	if c.leases != nil {
		leaseTTL = c.leases.LeaseTTL()
		maxDrift = c.leases.MaxDrift()
	}
	var tableVersion uint64
	if tbl != nil {
		tableVersion = tbl.Version
		if tbl.LeaseTTLMS > 0 {
			leaseTTL = tbl.LeaseTTL()
		}
		if tbl.MaxDriftMS > 0 {
			maxDrift = tbl.MaxDrift()
		}
	}

	out := ReportsDebug{
		NodeID:       c.cfg.ID,
		LeaderID:     leaderID,
		LeaderAddr:   leaderAddr,
		IsLeader:     isLeader,
		LeaseTTLMS:   leaseTTL.Milliseconds(),
		MaxDriftMS:   maxDrift.Milliseconds(),
		TableVersion: tableVersion,
	}
	if isLeader {
		if nowMono > leaderSince {
			out.LeaderForMS = (nowMono - leaderSince).Milliseconds()
		}
		if graceUntil > nowMono {
			out.GraceRemainingMS = (graceUntil - nowMono).Milliseconds()
		}
	}

	inRaft := map[string]raft.Server{}
	if f := c.raft.GetConfiguration(); f.Error() == nil {
		for _, s := range f.Configuration().Servers {
			inRaft[nodeIDOf(s.ID)] = s
		}
	}

	names := map[string]struct{}{}
	if tbl != nil {
		for id := range tbl.Nodes {
			names[id] = struct{}{}
		}
	}
	for id := range reports {
		names[id] = struct{}{}
	}

	out.Nodes = make([]NodeReportDebug, 0, len(names))
	for _, id := range slices.Sorted(maps.Keys(names)) {
		var (
			row    cluster.NodeRow
			hasRow bool
		)
		if tbl != nil {
			row, hasRow = tbl.Nodes[id]
		}
		srv, isMember := inRaft[id]
		addr := row.Addr
		if addr == "" {
			addr = addrs[raft.ServerID(id)]
		}

		nr := NodeReportDebug{
			NodeID:   id,
			BootID:   row.BootID,
			Addr:     addr,
			AZ:       row.AZ,
			Degraded: row.Degraded,
			Drain:    row.Drain,
			Removed:  row.Removed,
			InRaft:   isMember,
			Voter:    isMember && srv.Suffrage == raft.Voter,
		}
		if rep, ok := reports[id]; ok && (!hasRow || row.BootID == "" || rep.Report.BootID == row.BootID) {
			nr.Reported = true
			if nr.BootID == "" {
				nr.BootID = rep.Report.BootID
			}
			if nowMono > rep.ReceivedMono {
				nr.AgeMS = (nowMono - rep.ReceivedMono).Milliseconds()
			}
			if nowMono < rep.GrantedUntilMono {
				nr.LeaseRemainingMS = (rep.GrantedUntilMono - nowMono).Milliseconds()
				if !row.Removed {
					nr.Alive = true
				}
			}
			nr.DiskFreeBytes = rep.Report.DiskFreeBytes
			nr.DiskTotalBytes = rep.Report.DiskTotalBytes
			if len(rep.Report.Shards) > 0 {
				shards := make([]ShardReportDebug, 0, len(rep.Report.Shards))
				for _, sid := range slices.Sorted(maps.Keys(rep.Report.Shards)) {
					sr := rep.Report.Shards[sid]
					shards = append(shards, ShardReportDebug{
						ShardID:            cmp.Or(sr.ShardID, sid),
						Epoch:              sr.Epoch,
						Term:               sr.Term,
						LastTerm:           sr.LastTerm,
						DurableLSN:         sr.DurableLSN,
						AppliedLSN:         sr.AppliedLSN,
						CommittedLSN:       sr.CommittedLSN,
						Role:               sr.Role,
						Open:               sr.Open,
						TermBarrierDurable: sr.TermBarrierDurable,
						NeedsCatchup:       sr.NeedsCatchup,
						KeptData:           sr.KeptData,
						LocalApplyP99US:    sr.LocalApplyP99US,
						DiskReadP99US:      sr.DiskReadP99US,
						QueueDepth:         sr.QueueDepth,
						FollowerAckP99US:   maps.Clone(sr.FollowerAckP99US),
					})
				}
				nr.ShardCount = len(shards)
				nr.Shards = shards
			}
		}
		out.Nodes = append(out.Nodes, nr)
	}
	return out
}

// SeedReply is the answer of one resolved seed address in a discovery probe.
type SeedReply struct {
	Addr  string        `json:"addr"`
	Reply DiscoverReply `json:"reply"`
}

// DiscoveryDebug is the result of a single non-mutating discovery probe
// against the coordinator's configured join seeds.
type DiscoveryDebug struct {
	Configured bool        `json:"configured"`
	Seeds      []string    `json:"seeds,omitempty"`
	Replies    []SeedReply `json:"replies,omitempty"`
	Error      string      `json:"error,omitempty"`
}

type discoverFlight struct {
	done chan struct{}
	out  DiscoveryDebug
}

func cloneDiscoveryDebug(in DiscoveryDebug) DiscoveryDebug {
	out := in
	out.Seeds = slices.Clone(in.Seeds)
	if len(in.Replies) > 0 {
		out.Replies = make([]SeedReply, len(in.Replies))
		for i, r := range in.Replies {
			r.Reply.Fresh = slices.Clone(r.Reply.Fresh)
			out.Replies[i] = r
		}
	}
	return out
}

// DiscoverRound probes every address resolved from the coordinator's
// configured Join seeds without joining or bootstrapping a cluster. Concurrent
// callers coalesce onto a single in-flight probe round. When Join seeds are
// not configured, it returns an empty DiscoveryDebug with Configured=false.
func (c *RaftCoordinator) DiscoverRound(ctx context.Context) DiscoveryDebug {
	if c == nil || len(c.cfg.Join) == 0 {
		return DiscoveryDebug{}
	}
	out := DiscoveryDebug{
		Configured: true,
		Seeds:      slices.Clone(c.cfg.Join),
	}
	if c.ctx != nil && c.ctx.Err() != nil {
		out.Error = "coordinator closed"
		return out
	}
	if c.discoveryClient == nil {
		out.Error = "discovery client not configured"
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		out.Error = err.Error()
		return out
	}

	c.discoverRoundMu.Lock()
	f := c.discoverRoundFlight
	startFlight := false
	if f == nil {
		f = &discoverFlight{done: make(chan struct{})}
		c.discoverRoundFlight = f
		startFlight = true
	}
	c.discoverRoundMu.Unlock()

	if startFlight {
		timeout := c.cfg.DiscoveryTimeout
		if timeout <= 0 {
			timeout = min(defaultDiscoveryTimeout, c.applyTimeout)
		}
		if timeout <= 0 {
			timeout = defaultDiscoveryTimeout
		}
		parentCtx := context.Background()
		if c.ctx != nil {
			parentCtx = c.ctx
		}
		probeCtx, cancel := context.WithTimeout(parentCtx, timeout)
		go func() {
			defer cancel()
			replies, _ := c.askSeeds(probeCtx)
			res := DiscoveryDebug{
				Configured: true,
				Seeds:      slices.Clone(c.cfg.Join),
			}
			if len(replies) > 0 {
				res.Replies = make([]SeedReply, 0, len(replies))
				for _, addr := range slices.Sorted(maps.Keys(replies)) {
					res.Replies = append(res.Replies, SeedReply{
						Addr:  addr,
						Reply: replies[addr],
					})
				}
			}
			f.out = res
			c.discoverRoundMu.Lock()
			if c.discoverRoundFlight == f {
				c.discoverRoundFlight = nil
			}
			c.discoverRoundMu.Unlock()
			close(f.done)
		}()
	}

	select {
	case <-f.done:
		return cloneDiscoveryDebug(f.out)
	case <-ctx.Done():
		out.Error = ctx.Err().Error()
		return out
	case <-c.stopCh:
		out.Error = "coordinator closed"
		return out
	}
}
