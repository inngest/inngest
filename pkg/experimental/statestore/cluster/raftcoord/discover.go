package raftcoord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
)

const (
	// Wire message IDs in the Coordinator & Routing RPC namespace (64..95)
	// used by NewRPCDiscoveryClient and HandleDiscoveryRPC.
	MsgDiscoverReq  uint8 = 74
	MsgDiscoverResp uint8 = 75
	MsgJoinReq      uint8 = 76
	MsgJoinResp     uint8 = 77

	defaultDiscoveryInterval = 250 * time.Millisecond
	defaultDiscoveryTimeout  = 2 * time.Second
	maxAskSeedsConcurrency   = 8
)

var (
	// ErrJoinRejected is returned when a Raft leader refuses a peer's join
	// request (for example, the peer was removed or is already a voter).
	ErrJoinRejected = errors.New("raftcoord: join rejected")
)

// DNSResolver performs DNS A/AAAA and SRV lookups for seed discovery.
// *net.Resolver implements this interface.
type DNSResolver = clusternet.DNSResolver

// ResolveSeed resolves a single seed entry into one or more host:port
// addresses (static IPv4/IPv6 host:port, DNS A/AAAA host:port, or DNS SRV
// names via "srv://", "srv+", or bare RFC 2782 names starting with "_").
// When resolver is nil, net.DefaultResolver is used.
func ResolveSeed(ctx context.Context, resolver DNSResolver, seed string) ([]string, error) {
	return clusternet.ResolveSeed(ctx, resolver, seed)
}

// ResolveSeeds resolves every seed in seeds and returns the deduplicated list
// of addresses in discovery order.
func ResolveSeeds(ctx context.Context, resolver DNSResolver, seeds []string) ([]string, error) {
	return clusternet.ResolveSeeds(ctx, resolver, seeds)
}

// DiscoverRequest asks a peer whether it is currently a member of a Raft
// cluster and which unclustered peers it has observed.
type DiscoverRequest struct{}

// DiscoverReply is a peer's response to a DiscoverRequest.
type DiscoverReply struct {
	ID string `json:"id"`
	// RaftID is the Raft server ID of the peer.
	RaftID     string   `json:"raft_id"`
	RaftAddr   string   `json:"raft_addr"`
	Addr       string   `json:"addr"`
	InCluster  bool     `json:"in_cluster"`
	Fresh      []string `json:"fresh,omitempty"`
	Leader     string   `json:"leader,omitempty"`
	LeaderAddr string   `json:"leader_addr,omitempty"`
	// Members is the latest Raft configuration of the peer.
	Members []raft.Server `json:"members,omitempty"`
}

// JoinRequest asks a cluster member (or the Raft leader via Relay) to add this
// node as a non-voting Raft learner, or—when UpdateAddr is true—to update the
// Raft address of an existing member that retained its persisted RaftID across
// an IP change.
type JoinRequest struct {
	ID string `json:"id"`
	// RaftID is the Raft server ID of the joining process.
	RaftID   string `json:"raft_id"`
	RaftAddr string `json:"raft_addr"`
	Addr     string `json:"addr,omitempty"`
	Relay    bool   `json:"relay,omitempty"`
	// UpdateAddr requests updating the Raft address of an existing member
	// (voter or nonvoter) that kept its persisted Raft store and RaftID across
	// an IP change (for example, a Kubernetes StatefulSet pod restart using
	// literal pod IPs). Empty-store joins leave UpdateAddr false so voters
	// restarting with wiped state are still rejected.
	UpdateAddr bool `json:"update_addr,omitempty"`
}

// JoinReply is the response to a JoinRequest.
type JoinReply struct {
	OK         bool   `json:"ok"`
	Rejected   bool   `json:"rejected,omitempty"`
	LeaderID   string `json:"leader_id,omitempty"`
	LeaderAddr string `json:"leader_addr,omitempty"`
	Error      string `json:"error,omitempty"`
}

// DiscoveryClient exchanges discovery and join RPCs with seed peers.
type DiscoveryClient interface {
	Discover(ctx context.Context, addr string) (DiscoverReply, error)
	Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error)
}

// rpcDiscoveryClient implements DiscoveryClient over cluster.RPCTransport.
type rpcDiscoveryClient struct {
	tr cluster.RPCTransport
}

// NewRPCDiscoveryClient wraps a cluster.RPCTransport as a DiscoveryClient
// using MsgDiscoverReq/MsgDiscoverResp and MsgJoinReq/MsgJoinResp.
func NewRPCDiscoveryClient(tr cluster.RPCTransport) DiscoveryClient {
	return &rpcDiscoveryClient{tr: tr}
}

func (d *rpcDiscoveryClient) Discover(ctx context.Context, addr string) (DiscoverReply, error) {
	payload, err := json.Marshal(DiscoverRequest{})
	if err != nil {
		return DiscoverReply{}, err
	}
	respID, respPayload, err := d.tr.Call(ctx, addr, MsgDiscoverReq, payload)
	if err != nil {
		return DiscoverReply{}, err
	}
	if respID != MsgDiscoverResp {
		return DiscoverReply{}, fmt.Errorf("raftcoord: unexpected discover response id %d", respID)
	}
	var reply DiscoverReply
	if err := json.Unmarshal(respPayload, &reply); err != nil {
		return DiscoverReply{}, fmt.Errorf("raftcoord: decode discover reply: %w", err)
	}
	return reply, nil
}

func (d *rpcDiscoveryClient) Join(ctx context.Context, addr string, req JoinRequest) (JoinReply, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return JoinReply{}, err
	}
	respID, respPayload, err := d.tr.Call(ctx, addr, MsgJoinReq, payload)
	if err != nil {
		return JoinReply{}, err
	}
	if respID != MsgJoinResp {
		return JoinReply{}, fmt.Errorf("raftcoord: unexpected join response id %d", respID)
	}
	var reply JoinReply
	if err := json.Unmarshal(respPayload, &reply); err != nil {
		return JoinReply{}, fmt.Errorf("raftcoord: decode join reply: %w", err)
	}
	return reply, nil
}

// HandleDiscoveryRPC handles inbound MsgDiscoverReq and MsgJoinReq RPC frames
// from a cluster.RPCTransport server. It returns handled=false for any other
// message ID so callers can fall through to their normal RPC dispatcher.
func (c *RaftCoordinator) HandleDiscoveryRPC(ctx context.Context, msgID uint8, payload []byte) (respID uint8, respPayload []byte, handled bool, err error) {
	switch msgID {
	case MsgDiscoverReq:
		if c.ctx.Err() != nil {
			return 0, nil, true, cluster.ErrPeerUnavailable
		}
		reply := c.HandleDiscover()
		b, encErr := json.Marshal(reply)
		if encErr != nil {
			return 0, nil, true, encErr
		}
		return MsgDiscoverResp, b, true, nil

	case MsgJoinReq:
		if c.ctx.Err() != nil {
			return 0, nil, true, cluster.ErrPeerUnavailable
		}
		var req JoinRequest
		if decErr := json.Unmarshal(payload, &req); decErr != nil {
			return 0, nil, true, fmt.Errorf("raftcoord: decode join request: %w", decErr)
		}
		reply := c.HandleJoin(ctx, req)
		b, encErr := json.Marshal(reply)
		if encErr != nil {
			return 0, nil, true, encErr
		}
		return MsgJoinResp, b, true, nil

	default:
		return 0, nil, false, nil
	}
}

// InCluster reports whether this node's own ServerID is present in its local
// Raft configuration. Checking for this node's own ID (rather than merely
// checking whether a leader is known) prevents a newly started node that
// reused a dead server's Raft address from mistaking traffic addressed to the
// dead server as membership for itself.
func (c *RaftCoordinator) InCluster() bool {
	f := c.raft.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	for _, s := range f.Configuration().Servers {
		if s.ID == c.raftID {
			return true
		}
	}
	return false
}

// LeaderID returns the node ID of the currently known Raft leader, or an
// empty string if no leader is known.
func (c *RaftCoordinator) LeaderID() string {
	_, id := c.raft.LeaderWithID()
	if id == "" {
		return ""
	}
	return nodeIDOf(id)
}

// HandleDiscover builds a DiscoverReply describing this node's cluster
// membership and last observed fresh peers.
func (c *RaftCoordinator) HandleDiscover() DiscoverReply {
	c.mu.Lock()
	fresh := slices.Clone(c.fresh)
	c.mu.Unlock()
	var members []raft.Server
	if f := c.raft.GetConfiguration(); f.Error() == nil {
		members = f.Configuration().Servers
	}
	return DiscoverReply{
		Members:    members,
		ID:         c.cfg.ID,
		RaftID:     string(c.raftID),
		RaftAddr:   c.raftAddr,
		Addr:       c.cfg.Addr,
		InCluster:  c.InCluster(),
		Fresh:      fresh,
		Leader:     c.LeaderID(),
		LeaderAddr: c.LeaderAddr(),
	}
}

// HandleJoin processes a peer's request to join the Raft cluster as a
// non-voting learner. On the leader it validates and adds the peer directly;
// on a follower with req.Relay set it forwards the request once to the leader.
func (c *RaftCoordinator) HandleJoin(ctx context.Context, req JoinRequest) JoinReply {
	if c.ctx.Err() != nil {
		return JoinReply{Error: "coordinator closed"}
	}
	if req.ID == "" || req.RaftID == "" || req.RaftAddr == "" {
		return JoinReply{Rejected: true, Error: "id, raft_id and raft_addr are required"}
	}
	if strings.Contains(req.ID, "@") {
		return JoinReply{Rejected: true, Error: fmt.Sprintf("node ID %q must not contain '@'", req.ID)}
	}
	if c.cfg.LoopbackOnly && !IsLoopbackAddr(req.RaftAddr) {
		return JoinReply{Rejected: true, Error: fmt.Sprintf("%v: raft_addr %q", ErrLoopbackOnly, req.RaftAddr)}
	}
	if isUnspecifiedHostPort(req.RaftAddr) {
		return JoinReply{Rejected: true, Error: fmt.Sprintf("raft_addr %q is not advertisable", req.RaftAddr)}
	}
	if !c.InCluster() {
		return JoinReply{Error: "not in cluster"}
	}

	raftID := req.RaftID
	nodeID, hasGen := parseRaftServerID(raft.ServerID(raftID))
	if !hasGen || nodeID != req.ID {
		return JoinReply{Rejected: true, Error: fmt.Sprintf("raft_id %q does not belong to node %q", raftID, req.ID)}
	}
	if c.IsLeader() {
		var err error
		if req.UpdateAddr {
			err = c.updateMemberRaftAddr(ctx, raftID, req.RaftAddr, req.Addr, false)
		} else {
			err = c.addJoiningMember(ctx, raftID, req.RaftAddr, req.Addr)
		}
		if err != nil {
			return JoinReply{
				Rejected:   errors.Is(err, ErrJoinRejected),
				LeaderID:   c.cfg.ID,
				LeaderAddr: c.cfg.Addr,
				Error:      err.Error(),
			}
		}
		return JoinReply{
			OK:         true,
			LeaderID:   c.cfg.ID,
			LeaderAddr: c.cfg.Addr,
		}
	}

	leaderAddr := c.LeaderAddr()
	leaderID := c.LeaderID()
	if req.Relay && c.discoveryClient != nil && leaderAddr != "" && leaderAddr != c.cfg.Addr {
		relayed := req
		relayed.Relay = false
		reply, err := c.discoveryClient.Join(ctx, leaderAddr, relayed)
		if err == nil {
			return reply
		}
		return JoinReply{
			LeaderID:   leaderID,
			LeaderAddr: leaderAddr,
			Error:      err.Error(),
		}
	}

	return JoinReply{
		LeaderID:   leaderID,
		LeaderAddr: leaderAddr,
		Error:      cluster.ErrNotLeader.Error(),
	}
}

// addJoiningMember adds the Raft server id as a nonvoter.  id is a Raft
// server ID.  the routing table and the leases use its node ID.
func (c *RaftCoordinator) addJoiningMember(ctx context.Context, id, raftAddr, appAddr string) error {
	nodeID := nodeIDOf(raft.ServerID(id))
	term, ok := c.activeLeaderTerm()
	if !ok {
		return cluster.ErrNotLeader
	}
	if err := c.barrierLeader(ctx); err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}

	evictedVoter := false
	err := func() error {
		if err := c.acquireVoterOp(ctx); err != nil {
			return err
		}
		defer c.releaseVoterOp()
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.isLeaderForTerm(term) {
			return cluster.ErrNotLeader
		}

		c.mu.Lock()
		if row, ok := c.table.Nodes[nodeID]; ok && row.Removed {
			c.mu.Unlock()
			return fmt.Errorf("%w: node %q was removed from the cluster", ErrJoinRejected, nodeID)
		}
		c.mu.Unlock()

		cfg, err := c.Configuration()
		if err != nil {
			return mapRaftErr(err)
		}
		voterCount := 0
		for _, s := range cfg.Servers {
			if s.Suffrage == raft.Voter {
				voterCount++
			}
			// A voter restarting with an empty store has lost its persisted vote
			// record and must rejoin under a new ID rather than reusing the old
			// voter ID.
			if string(s.ID) == id && s.Suffrage == raft.Voter {
				return fmt.Errorf("%w: node %q is already a voter and cannot rejoin with empty state", ErrJoinRejected, id)
			}
			if string(s.ID) == id && string(s.Address) == raftAddr {
				c.SetPeerAddr(id, appAddr)
				return nil
			}
		}

		// Only one process can listen on a Raft address. When a replacement node
		// reuses a dead server's Raft address, evict the dead entry first while
		// never evicting the leader itself, a live server, any server while the
		// leader is still within its leadership grace window, or any voter when
		// quorum is already degraded (<= 2 voters).
		var addPrevIndex uint64
		for _, s := range cfg.Servers {
			if string(s.Address) != raftAddr || string(s.ID) == id {
				continue
			}
			oldID := nodeIDOf(s.ID)
			if s.ID == c.raftID {
				return fmt.Errorf("%w: raft address %q is in use by active leader %q", ErrJoinRejected, raftAddr, oldID)
			}
			nowMono := c.clock.MonoNow()
			c.leaderMu.Lock()
			stillLeader := c.isLeaderForTermLocked(term)
			graceUntil, leaseLeader := c.leases.GraceState()
			grantedUntil, hasGranted := c.leases.GrantedUntil(oldID)
			c.leaderMu.Unlock()
			if !stillLeader || !leaseLeader {
				return cluster.ErrNotLeader
			}
			c.mu.Lock()
			oldRow, hasOldRow := c.table.Nodes[oldID]
			c.mu.Unlock()
			oldRemoved := hasOldRow && oldRow.Removed
			// the old server on this Raft address has the node ID of the
			// joiner, so the joiner is its restart.  the lease of that node
			// ID now comes from the joiner and does not show the old server
			// live.
			sameNode := oldID == nodeID
			if !oldRemoved && !sameNode {
				if nowMono < graceUntil {
					return fmt.Errorf("%w: raft address %q is in use by %q during leader grace window", ErrJoinRejected, raftAddr, oldID)
				}
				if hasGranted && nowMono < grantedUntil {
					return fmt.Errorf("%w: raft address %q is in use by live node %q", ErrJoinRejected, raftAddr, oldID)
				}
			}
			if s.Suffrage == raft.Voter && voterCount <= 2 {
				return fmt.Errorf("%w: refusing to evict voter %q while quorum is degraded (%d voters)", ErrJoinRejected, s.ID, voterCount)
			}
			// Pin a fresh non-zero configuration index and re-verify membership
			// so RemoveServer executes as an atomic prevIndex CAS against the
			// exact configuration we validated.
			cfgIdx, cfgNow, err := c.pinConfigIndexLocked(ctx, term)
			if err != nil {
				return err
			}
			curVoters := 0
			stillPresent := false
			targetIsVoter := false
			for _, srv := range cfgNow.Servers {
				if srv.Suffrage == raft.Voter {
					curVoters++
				}
				if string(srv.ID) == id && srv.Suffrage == raft.Voter {
					return fmt.Errorf("%w: node %q is already a voter and cannot rejoin with empty state", ErrJoinRejected, id)
				}
				if srv.ID == s.ID && string(srv.Address) == raftAddr {
					stillPresent = true
					targetIsVoter = srv.Suffrage == raft.Voter
				}
			}
			if !stillPresent {
				addPrevIndex = cfgIdx
				continue
			}
			if targetIsVoter && curVoters <= 2 {
				return fmt.Errorf("%w: refusing to evict voter %q while quorum is degraded (%d voters)", ErrJoinRejected, s.ID, curVoters)
			}
			if !c.isLeaderForTerm(term) {
				return cluster.ErrNotLeader
			}
			rmFuture := c.raft.RemoveServer(s.ID, cfgIdx, c.applyTimeout)
			rmErr := c.waitIndexFuture(ctx, rmFuture)
			c.metrics.events.Inc(evMembership, "remove_address_reuse", resultOf(rmErr))
			if rmErr != nil {
				return rmErr
			}
			addPrevIndex = rmFuture.Index()
			if c.progress != nil {
				c.progress.resetPeer(s.ID)
			}
			c.pruneRemovedAddrs()
			if targetIsVoter {
				voterCount = curVoters - 1
				evictedVoter = true
				c.logr.Warn("raftcoord: evicted dead voter on raft address reuse; auto-voter-replacer will restore quorum once a healthy non-voter catches up",
					"node_id", c.cfg.ID,
					"evicted_voter", oldID,
					"joining_node", id,
					"raft_addr", raftAddr,
				)
			}
		}

		if addPrevIndex == 0 {
			// nothing was evicted.  the add passes the pinned index, so it
			// fails when the configuration changes after this check.
			cfgIdx, cfgNow, err := c.pinConfigIndexLocked(ctx, term)
			if err != nil {
				return err
			}
			for _, srv := range cfgNow.Servers {
				if string(srv.ID) == id && srv.Suffrage == raft.Voter {
					return fmt.Errorf("%w: node %q is already a voter and cannot rejoin with empty state", ErrJoinRejected, id)
				}
				if string(srv.ID) == id && string(srv.Address) == raftAddr {
					c.SetPeerAddr(id, appAddr)
					return nil
				}
				if string(srv.Address) == raftAddr {
					return fmt.Errorf("raftcoord: raft address %q of joining node %q was taken by %q during the join", raftAddr, id, srv.ID)
				}
			}
			addPrevIndex = cfgIdx
		}
		if !c.isLeaderForTerm(term) {
			return cluster.ErrNotLeader
		}
		_, err = c.addNonvoterWithAddrIndexLocked(ctx, id, raftAddr, appAddr, addPrevIndex)
		return err
	}()
	if err != nil {
		return err
	}
	if evictedVoter {
		c.triggerAutoVoterReplace()
	}
	return nil
}

// updateMemberRaftAddr updates the Raft transport address of an existing
// cluster member (voter or nonvoter) that retained its persisted RaftID across
// an IP change, preserving its suffrage via AddVoter/AddNonvoter with a
// prevIndex CAS. When another dead server still occupies raftAddr (e.g.
// Kubernetes pod IP recycling), it safely evicts that dead occupant using the
// same grace, lease, and quorum checks as addJoiningMember. When allowSelf is
// false, remote callers cannot alter the leader's own Raft address.
func (c *RaftCoordinator) updateMemberRaftAddr(ctx context.Context, id, raftAddr, appAddr string, allowSelf bool) error {
	nodeID := nodeIDOf(raft.ServerID(id))
	term, ok := c.activeLeaderTerm()
	if !ok {
		return cluster.ErrNotLeader
	}
	if err := c.barrierLeader(ctx); err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}

	evictedVoter := false
	err := func() error {
		if err := c.acquireVoterOp(ctx); err != nil {
			return err
		}
		defer c.releaseVoterOp()
		if err := ctx.Err(); err != nil {
			return err
		}
		if !c.isLeaderForTerm(term) {
			return cluster.ErrNotLeader
		}

		c.mu.Lock()
		if row, ok := c.table.Nodes[nodeID]; ok && row.Removed {
			c.mu.Unlock()
			return fmt.Errorf("%w: node %q was removed from the cluster", ErrJoinRejected, nodeID)
		}
		c.mu.Unlock()

		cfgIdx, cfgNow, err := c.pinConfigIndexLocked(ctx, term)
		if err != nil {
			return err
		}

		var (
			target   *raft.Server
			occupant *raft.Server
			voters   int
		)
		for i := range cfgNow.Servers {
			srv := &cfgNow.Servers[i]
			if srv.Suffrage == raft.Voter {
				voters++
			}
			if string(srv.ID) == id {
				target = srv
			} else if string(srv.Address) == raftAddr {
				occupant = srv
			}
		}
		if target == nil {
			return fmt.Errorf("%w: server %q is not in raft configuration", ErrJoinRejected, id)
		}
		if !allowSelf && target.ID == c.raftID {
			return fmt.Errorf("%w: cannot update leader %q raft address via remote join", ErrJoinRejected, id)
		}
		if string(target.Address) == raftAddr {
			c.SetPeerAddr(id, appAddr)
			return nil
		}

		updatePrevIndex := cfgIdx
		if occupant != nil {
			oldID := nodeIDOf(occupant.ID)
			if occupant.ID == c.raftID {
				return fmt.Errorf("%w: raft address %q is in use by active leader %q", ErrJoinRejected, raftAddr, oldID)
			}
			nowMono := c.clock.MonoNow()
			c.leaderMu.Lock()
			stillLeader := c.isLeaderForTermLocked(term)
			graceUntil, leaseLeader := c.leases.GraceState()
			grantedUntil, hasGranted := c.leases.GrantedUntil(oldID)
			c.leaderMu.Unlock()
			if !stillLeader || !leaseLeader {
				return cluster.ErrNotLeader
			}
			c.mu.Lock()
			oldRow, hasOldRow := c.table.Nodes[oldID]
			c.mu.Unlock()
			oldRemoved := hasOldRow && oldRow.Removed
			sameNode := oldID == nodeID
			if !oldRemoved && !sameNode {
				if nowMono < graceUntil {
					return fmt.Errorf("%w: raft address %q is in use by %q during leader grace window", ErrJoinRejected, raftAddr, oldID)
				}
				if hasGranted && nowMono < grantedUntil {
					return fmt.Errorf("%w: raft address %q is in use by live node %q", ErrJoinRejected, raftAddr, oldID)
				}
			}
			if occupant.Suffrage == raft.Voter && voters <= 2 {
				return fmt.Errorf("%w: refusing to evict voter %q while quorum is degraded (%d voters)", ErrJoinRejected, occupant.ID, voters)
			}
			if !c.isLeaderForTerm(term) {
				return cluster.ErrNotLeader
			}
			rmFuture := c.raft.RemoveServer(occupant.ID, cfgIdx, c.applyTimeout)
			rmErr := c.waitIndexFuture(ctx, rmFuture)
			c.metrics.events.Inc(evMembership, "remove_address_reuse", resultOf(rmErr))
			if rmErr != nil {
				return rmErr
			}
			updatePrevIndex = rmFuture.Index()
			if c.progress != nil {
				c.progress.resetPeer(occupant.ID)
			}
			c.pruneRemovedAddrs()
			if occupant.Suffrage == raft.Voter {
				evictedVoter = true
				c.logr.Warn("raftcoord: evicted dead voter on raft address reuse during member address update",
					"node_id", c.cfg.ID,
					"evicted_voter", oldID,
					"updating_member", id,
					"raft_addr", raftAddr,
				)
			}
		}

		if !c.isLeaderForTerm(term) {
			return cluster.ErrNotLeader
		}

		var fut raft.IndexFuture
		if target.Suffrage == raft.Voter {
			fut = c.raft.AddVoter(target.ID, raft.ServerAddress(raftAddr), updatePrevIndex, c.applyTimeout)
		} else {
			fut = c.raft.AddNonvoter(target.ID, raft.ServerAddress(raftAddr), updatePrevIndex, c.applyTimeout)
		}
		err = c.waitIndexFuture(ctx, fut)
		c.metrics.events.Inc(evMembership, "update_addr", resultOf(err))
		if err != nil {
			return err
		}
		c.SetPeerAddr(id, appAddr)
		c.logr.Info("raftcoord: updated member raft address",
			"node_id", c.cfg.ID,
			"member_id", id,
			"old_raft_addr", string(target.Address),
			"new_raft_addr", raftAddr,
			"suffrage", target.Suffrage.String(),
		)
		return nil
	}()
	if err != nil {
		return err
	}
	if evictedVoter {
		c.triggerAutoVoterReplace()
	}
	return nil
}

func isUnspecifiedHostPort(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func (c *RaftCoordinator) selfRaftAddrInConfig() (string, bool) {
	f := c.raft.GetConfiguration()
	if f.Error() != nil {
		return "", false
	}
	for _, s := range f.Configuration().Servers {
		if s.ID == c.raftID {
			return string(s.Address), true
		}
	}
	return "", false
}

func (c *RaftCoordinator) selfRaftAddrStale() bool {
	if c.raftAddr == "" {
		return false
	}
	addr, ok := c.selfRaftAddrInConfig()
	return ok && addr != c.raftAddr
}

// tryUpdateSelfRaftAddr updates the leader's own Raft address in the Raft
// configuration when it booted on a persisted store with a changed IP. Returns
// true once the local configuration matches c.raftAddr (or this node is removed).
func (c *RaftCoordinator) tryUpdateSelfRaftAddr() bool {
	if !c.selfRaftAddrStale() || c.selfRemovedInTable() {
		c.gate.joined.Store(true)
		return true
	}
	timeout := c.cfg.DiscoveryTimeout
	if timeout <= 0 {
		timeout = min(defaultDiscoveryTimeout, c.applyTimeout)
	}
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	defer cancel()
	if err := c.updateMemberRaftAddr(ctx, string(c.raftID), c.raftAddr, c.cfg.Addr, true); err != nil {
		if c.ctx.Err() == nil && !errors.Is(err, cluster.ErrNotLeader) {
			c.logr.Warn("raftcoord: failed to self-update leader raft address",
				"node_id", c.cfg.ID,
				"raft_addr", c.raftAddr,
				"err", err,
			)
		}
		return false
	}
	c.gate.joined.Store(true)
	return true
}

func (c *RaftCoordinator) discoverLoop() {
	defer c.bgWG.Done()
	interval := c.cfg.DiscoveryInterval
	if interval <= 0 {
		interval = defaultDiscoveryInterval
	}
	wait := func() bool {
		timer := time.NewTimer(interval)
		select {
		case <-c.stopCh:
			timer.Stop()
			return false
		case <-timer.C:
			return true
		}
	}
	lastProbe := time.Now()
	if c.selfRaftAddrStale() {
		// Persisted Raft configuration still records a previous address for
		// this server (e.g., pod IP changed on restart); probe seeds on the
		// first discovery round instead of waiting a full rejoinAfter window.
		lastProbe = time.Time{}
	}
	wasInCluster := c.InCluster()
	var nextDiscover time.Time
	for {
		if c.InCluster() {
			wasInCluster = true
			nextDiscover = time.Time{}
			c.rejoinIfRemoved(&lastProbe)
		} else {
			if wasInCluster {
				// Wait rejoinAfter after leaving the local Raft configuration so
				// any preceding CmdRemoveNode can apply to the FSM before
				// deciding whether to rejoin.
				wasInCluster = false
				nextDiscover = time.Now().Add(c.rejoinAfter)
			}
			if !c.selfRemovedInTable() && !time.Now().Before(nextDiscover) {
				if c.discoverRound() == "joined" {
					// Give the leader rejoinAfter to replicate AddNonvoter
					// before retrying Join if InCluster() is still false.
					nextDiscover = time.Now().Add(c.rejoinAfter)
					lastProbe = time.Time{}
				} else {
					lastProbe = time.Now()
				}
			}
		}
		if !wait() {
			return
		}
	}
}

func (c *RaftCoordinator) selfRemovedInTable() bool {
	tbl := c.Table()
	if tbl == nil {
		return false
	}
	row, ok := tbl.Nodes[c.cfg.ID]
	return ok && row.Removed
}

// rejoinIfRemoved asks to join again when this process had no contact with a
// Raft leader for rejoinAfter and a peer in the cluster either has a
// configuration without this Raft server ID (pruned nonvoter) or lists this
// Raft server ID under a stale Raft address (e.g., after a pod IP change).
// A process that is only partitioned while still listed at its current Raft
// address sends no join request.
func (c *RaftCoordinator) rejoinIfRemoved(lastProbe *time.Time) {
	if c.discoveryClient == nil || c.raft.State() == raft.Leader || !c.InCluster() || c.selfRemovedInTable() {
		return
	}
	now := time.Now()
	staleAddr := c.selfRaftAddrStale()
	quietSince := *lastProbe
	waitBound := c.rejoinAfter
	if staleAddr {
		// Retry stale-address updates promptly (at DiscoveryInterval) so a
		// transient seed error does not stall behind a full rejoinAfter window
		// and let election timeouts inflate our term before the leader updates
		// our address.
		interval := c.cfg.DiscoveryInterval
		if interval <= 0 {
			interval = defaultDiscoveryInterval
		}
		waitBound = min(c.rejoinAfter, interval)
	} else if last := c.raft.LastContact(); last.After(quietSince) {
		quietSince = last
	}
	if now.Sub(quietSince) < waitBound {
		return
	}
	*lastProbe = now
	timeout := c.cfg.DiscoveryTimeout
	if timeout <= 0 {
		timeout = min(defaultDiscoveryTimeout, c.applyTimeout)
	}
	askCtx, cancelAsk := context.WithTimeout(c.ctx, timeout)
	replies, _ := c.askSeeds(askCtx)
	cancelAsk()

	c.mu.Lock()
	for _, r := range replies {
		if r.ID != "" && r.ID != c.cfg.ID && r.Addr != "" {
			c.addrs[raft.ServerID(r.ID)] = r.Addr
		}
	}
	c.mu.Unlock()

	// Prioritize peers claiming leadership so UpdateAddr vs fresh-Join is
	// decided from the leader's authoritative Raft configuration rather than a
	// lagging follower's snapshot.
	orderedAddrs := slices.Sorted(maps.Keys(replies))
	slices.SortStableFunc(orderedAddrs, func(a, b string) int {
		ra, rb := replies[a], replies[b]
		aLead := ra.ID != "" && ra.ID == ra.Leader
		bLead := rb.ID != "" && rb.ID == rb.Leader
		switch {
		case aLead && !bLead:
			return -1
		case !aLead && bLead:
			return 1
		default:
			return 0
		}
	})

	for _, addr := range orderedAddrs {
		r := replies[addr]
		if c.ctx.Err() != nil {
			return
		}
		if !r.InCluster || r.ID == c.cfg.ID || len(r.Members) == 0 {
			continue
		}
		var (
			self           *raft.Server
			otherOnMyAddr  bool
		)
		for i := range r.Members {
			if r.Members[i].ID == c.raftID {
				self = &r.Members[i]
			} else if string(r.Members[i].Address) == c.raftAddr {
				otherOnMyAddr = true
			}
		}
		updateAddr := false
		if self != nil {
			if string(self.Address) == c.raftAddr {
				// Cluster already lists this RaftID at its current address (for
				// example, after a crash between UpdateAddr commit and local
				// log replication); open the RPC gate if no other server shares
				// this address.
				if !otherOnMyAddr && !c.gate.joined.Load() {
					c.gate.joined.Store(true)
				}
				continue
			}
			// Cluster still lists this RaftID under a stale address; ask the
			// leader to update it while keeping our suffrage intact.
			updateAddr = true
		}
		joinCtx, cancelJoin := context.WithTimeout(c.ctx, timeout)
		reply, err := c.discoveryClient.Join(joinCtx, addr, JoinRequest{
			ID:         c.cfg.ID,
			RaftID:     string(c.raftID),
			RaftAddr:   c.raftAddr,
			Addr:       c.cfg.Addr,
			Relay:      true,
			UpdateAddr: updateAddr,
		})
		cancelJoin()
		if err == nil && reply.OK {
			c.gate.joined.Store(true)
			return
		}
		if err == nil && reply.Rejected {
			// Only stop the round on Rejected when the seed itself is the
			// leader (or reports no leader, e.g. mock seeds). A lagging
			// follower's Members may have inferred the wrong UpdateAddr mode,
			// so continue trying remaining seeds.
			if r.Leader == "" || r.ID == r.Leader {
				return
			}
		}
	}
}

func (c *RaftCoordinator) discoverRound() string {
	result, err := c.discoverOnce()
	c.metrics.events.Inc(evDiscovery, result, "")
	if result == "joined" || result == "bootstrapped" {
		c.mu.Lock()
		c.missingSeeds = nil
		c.mu.Unlock()
		c.discoverWarn.Succeed()
		return result
	}
	missing := c.MissingSeeds()
	if err == nil && len(missing) > 0 {
		err = fmt.Errorf("%d seed address(es) did not answer", len(missing))
	}
	if err != nil && c.ctx.Err() == nil {
		if shouldLog, consecutive, suppressed := c.discoverWarn.Fail(c.clock.MonoNow(), c.clock.Now(), err); shouldLog {
			c.logr.Warn("raftcoord: discovery round failed",
				"node_id", c.cfg.ID,
				"result", result,
				"err", err,
				"missing_seeds", missing,
				"consecutive_failures", consecutive,
				"suppressed", suppressed,
			)
		}
	}
	return result
}

// discoverOnce probes all resolved seeds. If any seed reports InCluster=true,
// this node attempts to join it and never falls through to bootstrap a second
// cluster. Otherwise, when BootstrapExpect > 0 and the first BootstrapExpect
// unclustered nodes by sorted ID all agree on that exact set, they bootstrap
// Raft together as voters.
func (c *RaftCoordinator) discoverOnce() (string, error) {
	if c.discoveryClient == nil {
		return "waiting", nil
	}
	timeout := c.cfg.DiscoveryTimeout
	if timeout <= 0 {
		timeout = min(defaultDiscoveryTimeout, c.applyTimeout)
	}
	askCtx, cancelAsk := context.WithTimeout(c.ctx, timeout)
	replies, missing := c.askSeeds(askCtx)
	cancelAsk()
	probeErrors := len(missing)

	c.mu.Lock()
	c.missingSeeds = missing
	for _, r := range replies {
		if r.ID != "" && r.ID != c.cfg.ID && r.Addr != "" {
			c.addrs[raft.ServerID(r.ID)] = r.Addr
		}
	}
	c.mu.Unlock()

	seenCluster := false
	var lastJoinErr error
	for addr, r := range replies {
		if !r.InCluster || r.ID == c.cfg.ID {
			continue
		}
		seenCluster = true
		if result, ok := c.bootstrapFromPeer(r.Members); ok {
			return result, nil
		}
		joinCtx, cancelJoin := context.WithTimeout(c.ctx, timeout)
		reply, err := c.discoveryClient.Join(joinCtx, addr, JoinRequest{
			ID:       c.cfg.ID,
			RaftID:   string(c.raftID),
			RaftAddr: c.raftAddr,
			Addr:     c.cfg.Addr,
			Relay:    true,
		})
		cancelJoin()
		if err == nil && reply.OK {
			// the leader retries each AppendEntries call that this process
			// refused before this point.
			c.gate.joined.Store(true)
			return "joined", nil
		}
		if err != nil {
			lastJoinErr = fmt.Errorf("join %s: %w", addr, err)
		} else if reply.Error != "" {
			lastJoinErr = fmt.Errorf("join %s: %s", addr, reply.Error)
		} else {
			lastJoinErr = fmt.Errorf("join %s: rejected", addr)
		}
	}
	// Never fall through to bootstrap a split-brain cluster once any existing
	// cluster member has been observed, even if join failed transiently.
	if seenCluster {
		c.mu.Lock()
		c.fresh = nil
		c.mu.Unlock()
		return "waiting", lastJoinErr
	}

	if c.cfg.BootstrapExpect <= 0 {
		return "waiting", nil
	}

	// Fail closed on partial seed visibility: if any configured seed failed to
	// resolve or any resolved peer timed out/errored, an existing cluster could
	// be running on the unreachable seed(s). Never bootstrap under partial
	// visibility and clear c.fresh so peers do not mistake us for agreeing.
	if probeErrors > 0 {
		c.mu.Lock()
		c.fresh = nil
		c.mu.Unlock()
		return "waiting", fmt.Errorf("partial seed visibility (%d seed error(s)); refusing to bootstrap", probeErrors)
	}

	// with static Peers, only the voter Peers are in the fresh list, so they
	// bootstrap as the voters and no other node takes a place among them.
	canBootstrap := func(id string) bool {
		return c.bootstrapVoters == nil || c.bootstrapVoters[id]
	}
	byID := map[string]DiscoverReply{}
	for _, r := range replies {
		if !r.InCluster && r.ID != "" && canBootstrap(r.ID) {
			byID[r.ID] = r
		}
	}
	if canBootstrap(c.cfg.ID) {
		byID[c.cfg.ID] = DiscoverReply{
			ID:       c.cfg.ID,
			RaftID:   string(c.raftID),
			RaftAddr: c.raftAddr,
			Addr:     c.cfg.Addr,
		}
	}
	fresh := slices.Sorted(maps.Keys(byID))
	c.mu.Lock()
	c.fresh = fresh
	c.mu.Unlock()

	n := c.cfg.BootstrapExpect
	if len(fresh) < n || !slices.Contains(fresh[:n], c.cfg.ID) {
		return "waiting", nil
	}
	first := fresh[:n]
	servers := make([]raft.Server, 0, n)
	for _, id := range first {
		r := byID[id]
		if id != c.cfg.ID && (len(r.Fresh) < n || !slices.Equal(r.Fresh[:n], first)) {
			return "waiting", nil
		}
		if r.RaftAddr == "" || r.RaftID == "" {
			return "waiting", nil
		}
		servers = append(servers, raft.Server{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(r.RaftID),
			Address:  raft.ServerAddress(r.RaftAddr),
		})
	}
	if c.ctx.Err() != nil {
		return "waiting", nil
	}
	c.gate.joined.Store(true)
	if err := c.raft.BootstrapCluster(raft.Configuration{Servers: servers}).Error(); err != nil {
		return "bootstrap_failed", fmt.Errorf("bootstrap cluster: %w", err)
	}
	return "bootstrapped", nil
}

// MissingSeeds returns the seeds and seed addresses that did not answer in the
// last discovery round.  it is empty once this node is in a Raft cluster.
// discovery does not bootstrap a new cluster while it is not empty.
func (c *RaftCoordinator) MissingSeeds() []string {
	if c == nil || c.InCluster() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.missingSeeds)
}

// bootstrapFromPeer bootstraps an empty Raft store with the configuration of
// a peer that is in a cluster and names this Raft server ID as a voter.
// without it, a fresh node whose peer bootstrapped first refuses every vote,
// and the first leader cannot be elected.  when the configuration names this
// server as a nonvoter, a leader added it, so the process counts as joined.
func (c *RaftCoordinator) bootstrapFromPeer(members []raft.Server) (string, bool) {
	var self *raft.Server
	for i := range members {
		if members[i].ID == c.raftID {
			self = &members[i]
			break
		}
	}
	if self == nil {
		return "", false
	}
	if self.Suffrage != raft.Voter {
		c.gate.joined.Store(true)
		return "", false
	}
	if c.raft.LastIndex() != 0 || c.ctx.Err() != nil {
		return "", false
	}
	c.gate.joined.Store(true)
	if err := c.raft.BootstrapCluster(raft.Configuration{Servers: slices.Clone(members)}).Error(); err != nil {
		return "", false
	}
	return "bootstrapped", true
}

// askSeeds probes every address resolved from the Join seeds.  missing lists
// each seed that did not resolve and each address that did not answer.
func (c *RaftCoordinator) askSeeds(ctx context.Context) (map[string]DiscoverReply, []string) {
	resolve := c.cfg.Resolve
	if resolve == nil {
		resolver := c.cfg.DNSResolver
		resolve = func(rctx context.Context, seed string) ([]string, error) {
			return ResolveSeed(rctx, resolver, seed)
		}
	}
	var (
		addrs   []string
		mu      sync.Mutex
		missing []string
	)
	for _, seed := range c.cfg.Join {
		found, err := resolve(ctx, seed)
		if err != nil {
			missing = append(missing, seed)
			continue
		}
		for _, addr := range found {
			if addr != "" && !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}
	}

	var (
		wg      sync.WaitGroup
		sem     = make(chan struct{}, maxAskSeedsConcurrency)
		replies = make(map[string]DiscoverReply, len(addrs))
	)
	for i, addr := range addrs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			missing = append(missing, addrs[i:]...)
			slices.Sort(missing)
			return replies, missing
		}
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			defer func() { <-sem }()
			reply, err := c.discoveryClient.Discover(ctx, target)
			if err != nil {
				mu.Lock()
				missing = append(missing, target)
				mu.Unlock()
				return
			}
			mu.Lock()
			replies[target] = reply
			mu.Unlock()
		}(addr)
	}
	wg.Wait()
	slices.Sort(missing)
	return replies, missing
}
