package raftcoord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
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
)

var (
	// ErrJoinRejected is returned when a Raft leader refuses a peer's join
	// request (for example, the peer was removed or is already a voter).
	ErrJoinRejected = errors.New("raftcoord: join rejected")
)

// DNSResolver performs DNS A/AAAA and SRV lookups for seed discovery.
// *net.Resolver implements this interface.
type DNSResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupSRV(ctx context.Context, service, proto, addr string) (cname string, addrs []*net.SRV, err error)
}

// ResolveSeed resolves a single seed entry into one or more host:port
// addresses. Supported seed formats:
//   - Static IPv4/IPv6 host:port (e.g. "10.0.0.1:7000", "[::1]:7000")
//   - DNS A/AAAA host:port (e.g. "statestore.default.svc:7000")
//   - DNS SRV name via "srv://<name>", "srv+<name>", or a bare RFC 2782 name
//     starting with "_" (e.g. "_statestore._tcp.default.svc.cluster.local")
//
// When resolver is nil, net.DefaultResolver is used.
func ResolveSeed(ctx context.Context, resolver DNSResolver, seed string) ([]string, error) {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return nil, errors.New("raftcoord: empty seed")
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	if srvName, ok := parseSRVSeed(seed); ok {
		return resolveSRVSeed(ctx, resolver, srvName)
	}

	host, port, err := net.SplitHostPort(seed)
	if err != nil {
		return nil, fmt.Errorf("raftcoord: invalid seed %q: %w", seed, err)
	}
	if host == "" || port == "" {
		return nil, fmt.Errorf("raftcoord: seed %q requires both host and port", seed)
	}
	if net.ParseIP(host) != nil {
		return []string{net.JoinHostPort(host, port)}, nil
	}

	ips, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("raftcoord: lookup host %q: %w", host, err)
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		addr := net.JoinHostPort(ip, port)
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("raftcoord: lookup host %q returned no addresses", host)
	}
	return out, nil
}

// ResolveSeeds resolves every seed in seeds and returns the deduplicated list
// of addresses in discovery order. Individual seed resolution errors are
// ignored if at least one seed yields addresses; if no addresses resolve, the
// combined error is returned.
func ResolveSeeds(ctx context.Context, resolver DNSResolver, seeds []string) ([]string, error) {
	var (
		addrs []string
		errs  []error
	)
	for _, seed := range seeds {
		found, err := ResolveSeed(ctx, resolver, seed)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, addr := range found {
			if !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}
	}
	if len(addrs) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return addrs, nil
}

func parseSRVSeed(seed string) (string, bool) {
	if rest, ok := strings.CutPrefix(seed, "srv://"); ok {
		return strings.TrimSpace(rest), true
	}
	if rest, ok := strings.CutPrefix(seed, "srv+"); ok {
		return strings.TrimSpace(rest), true
	}
	if strings.HasPrefix(seed, "_") && !strings.Contains(seed, ":") {
		return seed, true
	}
	return "", false
}

func resolveSRVSeed(ctx context.Context, resolver DNSResolver, name string) ([]string, error) {
	if name == "" {
		return nil, errors.New("raftcoord: empty SRV seed name")
	}
	_, records, err := resolver.LookupSRV(ctx, "", "", name)
	if err != nil {
		return nil, fmt.Errorf("raftcoord: lookup SRV %q: %w", name, err)
	}
	sorted := slices.Clone(records)
	slices.SortFunc(sorted, func(a, b *net.SRV) int {
		if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Target, b.Target); c != 0 {
			return c
		}
		return cmp.Compare(a.Port, b.Port)
	})

	out := make([]string, 0, len(sorted))
	addUnique := func(addr string) {
		if !slices.Contains(out, addr) {
			out = append(out, addr)
		}
	}
	for _, rec := range sorted {
		if rec == nil || rec.Port == 0 {
			continue
		}
		target := strings.TrimSuffix(strings.TrimSpace(rec.Target), ".")
		if target == "" {
			continue
		}
		portStr := strconv.Itoa(int(rec.Port))
		if net.ParseIP(target) != nil {
			addUnique(net.JoinHostPort(target, portStr))
			continue
		}
		if ips, err := resolver.LookupHost(ctx, target); err == nil && len(ips) > 0 {
			for _, ip := range ips {
				ip = strings.TrimSpace(ip)
				if ip != "" {
					addUnique(net.JoinHostPort(ip, portStr))
				}
			}
			continue
		}
		addUnique(net.JoinHostPort(target, portStr))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("raftcoord: lookup SRV %q returned no targets", name)
	}
	return out, nil
}

// DiscoverRequest asks a peer whether it is currently a member of a Raft
// cluster and which unclustered peers it has observed.
type DiscoverRequest struct{}

// DiscoverReply is a peer's response to a DiscoverRequest.
type DiscoverReply struct {
	ID         string   `json:"id"`
	RaftAddr   string   `json:"raft_addr"`
	Addr       string   `json:"addr"`
	InCluster  bool     `json:"in_cluster"`
	Fresh      []string `json:"fresh,omitempty"`
	Leader     string   `json:"leader,omitempty"`
	LeaderAddr string   `json:"leader_addr,omitempty"`
}

// JoinRequest asks a cluster member (or the Raft leader via Relay) to add this
// node as a non-voting Raft learner.
type JoinRequest struct {
	ID       string `json:"id"`
	RaftAddr string `json:"raft_addr"`
	Addr     string `json:"addr,omitempty"`
	Relay    bool   `json:"relay,omitempty"`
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
		if string(s.ID) == c.cfg.ID {
			return true
		}
	}
	return false
}

// LeaderID returns the Raft server ID of the currently known Raft leader, or
// an empty string if no leader is known.
func (c *RaftCoordinator) LeaderID() string {
	_, id := c.raft.LeaderWithID()
	return string(id)
}

// HandleDiscover builds a DiscoverReply describing this node's cluster
// membership and last observed fresh peers.
func (c *RaftCoordinator) HandleDiscover() DiscoverReply {
	c.mu.Lock()
	fresh := slices.Clone(c.fresh)
	c.mu.Unlock()
	return DiscoverReply{
		ID:         c.cfg.ID,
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
	if req.ID == "" || req.RaftAddr == "" {
		return JoinReply{Rejected: true, Error: "id and raft_addr are required"}
	}
	if !c.InCluster() {
		return JoinReply{Error: "not in cluster"}
	}

	if c.IsLeader() {
		err := c.addJoiningMember(ctx, req.ID, req.RaftAddr, req.Addr)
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

func (c *RaftCoordinator) addJoiningMember(ctx context.Context, id, raftAddr, appAddr string) error {
	c.mu.Lock()
	if row, ok := c.table.Nodes[id]; ok && row.Removed {
		c.mu.Unlock()
		return fmt.Errorf("%w: node %q was removed from the cluster", ErrJoinRejected, id)
	}
	c.mu.Unlock()

	cfg, err := c.Configuration()
	if err != nil {
		return mapRaftErr(err)
	}
	for _, s := range cfg.Servers {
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
	// never evicting the leader itself, a live server, or any server while the
	// leader is still within its leadership grace window.
	nowMono := c.clock.MonoNow()
	graceUntil := c.leases.LeaderGraceUntil()
	for _, s := range cfg.Servers {
		if string(s.Address) != raftAddr || string(s.ID) == id {
			continue
		}
		oldID := string(s.ID)
		if oldID == c.cfg.ID {
			return fmt.Errorf("%w: raft address %q is in use by active leader %q", ErrJoinRejected, raftAddr, oldID)
		}
		c.mu.Lock()
		oldRow, hasOldRow := c.table.Nodes[oldID]
		c.mu.Unlock()
		oldRemoved := hasOldRow && oldRow.Removed
		if !oldRemoved {
			if nowMono < graceUntil {
				return fmt.Errorf("%w: raft address %q is in use by %q during leader grace window", ErrJoinRejected, raftAddr, oldID)
			}
			if grantedUntil, ok := c.leases.GrantedUntil(oldID); ok && nowMono < grantedUntil {
				return fmt.Errorf("%w: raft address %q is in use by live node %q", ErrJoinRejected, raftAddr, oldID)
			}
		}
		rmErr := c.waitIndexFuture(ctx, c.raft.RemoveServer(s.ID, 0, c.applyTimeout))
		c.metrics.events.Inc(evMembership, "remove_address_reuse", resultOf(rmErr))
		if rmErr != nil {
			return rmErr
		}
	}

	return c.AddNonvoterWithAddr(ctx, id, raftAddr, appAddr)
}

func (c *RaftCoordinator) discoverLoop() {
	defer c.bgWG.Done()
	interval := c.cfg.DiscoveryInterval
	if interval <= 0 {
		interval = defaultDiscoveryInterval
	}
	for !c.InCluster() && !c.discoverRound() {
		timer := time.NewTimer(interval)
		select {
		case <-c.stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *RaftCoordinator) discoverRound() bool {
	result := c.discoverOnce()
	c.metrics.events.Inc(evDiscovery, result, "")
	return result == "joined" || result == "bootstrapped"
}

// discoverOnce probes all resolved seeds. If any seed reports InCluster=true,
// this node attempts to join it and never falls through to bootstrap a second
// cluster. Otherwise, when BootstrapExpect > 0 and the first BootstrapExpect
// unclustered nodes by sorted ID all agree on that exact set, they bootstrap
// Raft together as voters.
func (c *RaftCoordinator) discoverOnce() string {
	if c.discoveryClient == nil {
		return "waiting"
	}
	timeout := c.cfg.DiscoveryTimeout
	if timeout <= 0 {
		timeout = min(defaultDiscoveryTimeout, c.applyTimeout)
	}
	askCtx, cancelAsk := context.WithTimeout(c.ctx, timeout)
	replies := c.askSeeds(askCtx)
	cancelAsk()

	c.mu.Lock()
	for _, r := range replies {
		if r.ID != "" && r.ID != c.cfg.ID && r.Addr != "" {
			c.addrs[raft.ServerID(r.ID)] = r.Addr
		}
	}
	c.mu.Unlock()

	seenCluster := false
	for addr, r := range replies {
		if !r.InCluster || r.ID == c.cfg.ID {
			continue
		}
		seenCluster = true
		joinCtx, cancelJoin := context.WithTimeout(c.ctx, timeout)
		reply, err := c.discoveryClient.Join(joinCtx, addr, JoinRequest{
			ID:       c.cfg.ID,
			RaftAddr: c.raftAddr,
			Addr:     c.cfg.Addr,
			Relay:    true,
		})
		cancelJoin()
		if err == nil && reply.OK {
			return "joined"
		}
	}
	// Never fall through to bootstrap a split-brain cluster once any existing
	// cluster member has been observed, even if join failed transiently.
	if seenCluster {
		c.mu.Lock()
		c.fresh = nil
		c.mu.Unlock()
		return "waiting"
	}

	if c.cfg.BootstrapExpect <= 0 {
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
	servers := make([]raft.Server, 0, n)
	for _, id := range first {
		r := byID[id]
		if id != c.cfg.ID && (len(r.Fresh) < n || !slices.Equal(r.Fresh[:n], first)) {
			return "waiting"
		}
		if r.RaftAddr == "" {
			return "waiting"
		}
		servers = append(servers, raft.Server{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(id),
			Address:  raft.ServerAddress(r.RaftAddr),
		})
	}
	if err := c.raft.BootstrapCluster(raft.Configuration{Servers: servers}).Error(); err != nil {
		return "bootstrap_failed"
	}
	return "bootstrapped"
}

func (c *RaftCoordinator) askSeeds(ctx context.Context) map[string]DiscoverReply {
	resolve := c.cfg.Resolve
	if resolve == nil {
		resolver := c.cfg.DNSResolver
		resolve = func(rctx context.Context, seed string) ([]string, error) {
			return ResolveSeed(rctx, resolver, seed)
		}
	}
	var addrs []string
	for _, seed := range c.cfg.Join {
		found, err := resolve(ctx, seed)
		if err != nil {
			continue
		}
		for _, addr := range found {
			if addr != "" && !slices.Contains(addrs, addr) {
				addrs = append(addrs, addr)
			}
		}
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		replies = make(map[string]DiscoverReply, len(addrs))
	)
	for _, addr := range addrs {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			reply, err := c.discoveryClient.Discover(ctx, target)
			if err != nil {
				return
			}
			mu.Lock()
			replies[target] = reply
			mu.Unlock()
		}(addr)
	}
	wg.Wait()
	return replies
}
