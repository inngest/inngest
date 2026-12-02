package raftcoord_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cluster/raftcoord"
	"github.com/stretchr/testify/require"
)

type linkKey struct {
	from raft.ServerAddress
	to   raft.ServerAddress
}

// faultNetwork coordinates an in-memory mesh of faultTransports supporting
// asymmetric partitions, node isolation/healing, and seeded packet drops/delays.
type faultNetwork struct {
	mu       sync.Mutex
	rng      *rand.Rand
	nodes    map[raft.ServerAddress]*faultTransport
	blocked  map[linkKey]bool
	dropProb float64
	maxDelay time.Duration
	timeout  time.Duration
}

func newFaultNetwork(seed uint64) *faultNetwork {
	return &faultNetwork{
		rng:     rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		nodes:   make(map[raft.ServerAddress]*faultTransport),
		blocked: make(map[linkKey]bool),
		timeout: 150 * time.Millisecond,
	}
}

func (n *faultNetwork) AddNode(addr raft.ServerAddress) *faultTransport {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.installNodeLocked(addr)
}

func (n *faultNetwork) ReplaceNode(addr raft.ServerAddress) *faultTransport {
	n.mu.Lock()
	defer n.mu.Unlock()
	if old, ok := n.nodes[addr]; ok {
		_ = old.Close()
	}
	return n.installNodeLocked(addr)
}

func (n *faultNetwork) installNodeLocked(addr raft.ServerAddress) *faultTransport {
	_, inner := raft.NewInmemTransportWithTimeout(addr, n.timeout)
	ft := &faultTransport{
		net:      n,
		addr:     addr,
		inner:    inner,
		closedCh: make(chan struct{}),
		pipes:    make(map[*faultPipeline]raft.ServerAddress),
	}
	for peerAddr, peer := range n.nodes {
		if peerAddr == addr {
			continue
		}
		ft.Connect(peerAddr, peer)
		peer.Connect(addr, ft)
	}
	n.nodes[addr] = ft
	return ft
}

// Partition blocks traffic asymmetrically from -> to while leaving to -> from unchanged.
func (n *faultNetwork) Partition(from, to raft.ServerAddress) {
	n.mu.Lock()
	n.blocked[linkKey{from: from, to: to}] = true
	src := n.nodes[from]
	dst := n.nodes[to]
	n.mu.Unlock()

	if src != nil {
		src.closePipelinesTo(to)
	}
	if dst != nil {
		dst.closePipelinesTo(from)
	}
}

// Unpartition removes a directed block from -> to.
func (n *faultNetwork) Unpartition(from, to raft.ServerAddress) {
	n.mu.Lock()
	delete(n.blocked, linkKey{from: from, to: to})
	n.mu.Unlock()
}

// Isolate blocks all traffic to and from node.
func (n *faultNetwork) Isolate(node raft.ServerAddress) {
	n.mu.Lock()
	peers := make([]*faultTransport, 0, len(n.nodes))
	for addr, peer := range n.nodes {
		if addr == node {
			continue
		}
		n.blocked[linkKey{from: node, to: addr}] = true
		n.blocked[linkKey{from: addr, to: node}] = true
		peers = append(peers, peer)
	}
	self := n.nodes[node]
	n.mu.Unlock()

	if self != nil {
		self.closeAllPipelines()
	}
	for _, peer := range peers {
		peer.closePipelinesTo(node)
	}
}

// Heal removes all incoming and outgoing partition blocks involving node.
func (n *faultNetwork) Heal(node raft.ServerAddress) {
	n.mu.Lock()
	for k := range n.blocked {
		if k.from == node || k.to == node {
			delete(n.blocked, k)
		}
	}
	n.mu.Unlock()
}

// HealAll clears every partition block and disables packet drops and delays.
func (n *faultNetwork) HealAll() {
	n.mu.Lock()
	clear(n.blocked)
	n.dropProb = 0
	n.maxDelay = 0
	n.mu.Unlock()
}

// SetFaults configures seeded random packet drop probability and maximum delay.
func (n *faultNetwork) SetFaults(dropProb float64, maxDelay time.Duration) {
	n.mu.Lock()
	n.dropProb = dropProb
	n.maxDelay = maxDelay
	n.mu.Unlock()
}

func (n *faultNetwork) isBlocked(from, to raft.ServerAddress) bool {
	n.mu.Lock()
	blocked := n.blocked[linkKey{from: from, to: to}]
	n.mu.Unlock()
	return blocked
}

func (n *faultNetwork) checkLink(from, to raft.ServerAddress, closedCh <-chan struct{}) error {
	n.mu.Lock()
	if n.blocked[linkKey{from: from, to: to}] {
		n.mu.Unlock()
		return fmt.Errorf("faultTransport: partitioned %s -> %s", from, to)
	}
	if n.dropProb > 0 && n.rng.Float64() < n.dropProb {
		n.mu.Unlock()
		return fmt.Errorf("faultTransport: dropped %s -> %s", from, to)
	}
	var delay time.Duration
	if n.maxDelay > 0 {
		delay = time.Duration(n.rng.Int64N(int64(n.maxDelay)))
	}
	n.mu.Unlock()

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-closedCh:
			timer.Stop()
			return fmt.Errorf("faultTransport: transport %s closed", from)
		}
	}

	if n.isBlocked(from, to) {
		return fmt.Errorf("faultTransport: partitioned %s -> %s", from, to)
	}
	return nil
}

// faultTransport wraps raft.InmemTransport with asymmetric partition, drop,
// and delay injection.
type faultTransport struct {
	net       *faultNetwork
	addr      raft.ServerAddress
	inner     *raft.InmemTransport
	closeOnce sync.Once
	closedCh  chan struct{}

	pipeMu sync.Mutex
	pipes  map[*faultPipeline]raft.ServerAddress
}

var _ raft.LoopbackTransport = (*faultTransport)(nil)

func (f *faultTransport) Consumer() <-chan raft.RPC {
	return f.inner.Consumer()
}

func (f *faultTransport) LocalAddr() raft.ServerAddress {
	return f.addr
}

func (f *faultTransport) EncodePeer(id raft.ServerID, addr raft.ServerAddress) []byte {
	return f.inner.EncodePeer(id, addr)
}

func (f *faultTransport) DecodePeer(buf []byte) raft.ServerAddress {
	return f.inner.DecodePeer(buf)
}

func (f *faultTransport) SetHeartbeatHandler(cb func(rpc raft.RPC)) {
	f.inner.SetHeartbeatHandler(cb)
}

func (f *faultTransport) Connect(peer raft.ServerAddress, t raft.Transport) {
	switch tv := t.(type) {
	case *faultTransport:
		f.inner.Connect(peer, tv.inner)
	case *raft.InmemTransport:
		f.inner.Connect(peer, tv)
	default:
		f.inner.Connect(peer, t)
	}
}

func (f *faultTransport) Disconnect(peer raft.ServerAddress) {
	f.closePipelinesTo(peer)
	f.inner.Disconnect(peer)
}

func (f *faultTransport) DisconnectAll() {
	f.closeAllPipelines()
	f.inner.DisconnectAll()
}

func (f *faultTransport) Close() error {
	f.closeOnce.Do(func() {
		close(f.closedCh)
	})
	f.closeAllPipelines()
	return f.inner.Close()
}

func (f *faultTransport) AppendEntries(id raft.ServerID, target raft.ServerAddress, args *raft.AppendEntriesRequest, resp *raft.AppendEntriesResponse) error {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return err
	}
	if err := f.inner.AppendEntries(id, target, args, resp); err != nil {
		return err
	}
	if err := f.net.checkLink(target, f.addr, f.closedCh); err != nil {
		return err
	}
	return nil
}

func (f *faultTransport) RequestVote(id raft.ServerID, target raft.ServerAddress, args *raft.RequestVoteRequest, resp *raft.RequestVoteResponse) error {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return err
	}
	if err := f.inner.RequestVote(id, target, args, resp); err != nil {
		return err
	}
	if err := f.net.checkLink(target, f.addr, f.closedCh); err != nil {
		return err
	}
	return nil
}

func (f *faultTransport) RequestPreVote(id raft.ServerID, target raft.ServerAddress, args *raft.RequestPreVoteRequest, resp *raft.RequestPreVoteResponse) error {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return err
	}
	if err := f.inner.RequestPreVote(id, target, args, resp); err != nil {
		return err
	}
	if err := f.net.checkLink(target, f.addr, f.closedCh); err != nil {
		return err
	}
	return nil
}

func (f *faultTransport) InstallSnapshot(id raft.ServerID, target raft.ServerAddress, args *raft.InstallSnapshotRequest, resp *raft.InstallSnapshotResponse, data io.Reader) error {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return err
	}
	if err := f.inner.InstallSnapshot(id, target, args, resp, data); err != nil {
		return err
	}
	if err := f.net.checkLink(target, f.addr, f.closedCh); err != nil {
		return err
	}
	return nil
}

func (f *faultTransport) TimeoutNow(id raft.ServerID, target raft.ServerAddress, args *raft.TimeoutNowRequest, resp *raft.TimeoutNowResponse) error {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return err
	}
	if err := f.inner.TimeoutNow(id, target, args, resp); err != nil {
		return err
	}
	if err := f.net.checkLink(target, f.addr, f.closedCh); err != nil {
		return err
	}
	return nil
}

func (f *faultTransport) AppendEntriesPipeline(id raft.ServerID, target raft.ServerAddress) (raft.AppendPipeline, error) {
	if err := f.net.checkLink(f.addr, target, f.closedCh); err != nil {
		return nil, err
	}
	if f.net.isBlocked(target, f.addr) {
		return nil, fmt.Errorf("faultTransport: partitioned %s -> %s", target, f.addr)
	}
	innerPipe, err := f.inner.AppendEntriesPipeline(id, target)
	if err != nil {
		return nil, err
	}
	fp := &faultPipeline{
		parent: f,
		target: target,
		inner:  innerPipe,
	}
	f.pipeMu.Lock()
	f.pipes[fp] = target
	f.pipeMu.Unlock()
	return fp, nil
}

func (f *faultTransport) removePipeline(fp *faultPipeline) {
	f.pipeMu.Lock()
	delete(f.pipes, fp)
	f.pipeMu.Unlock()
}

func (f *faultTransport) closePipelinesTo(target raft.ServerAddress) {
	f.pipeMu.Lock()
	var victims []*faultPipeline
	for fp, dst := range f.pipes {
		if dst == target {
			victims = append(victims, fp)
		}
	}
	f.pipeMu.Unlock()
	for _, fp := range victims {
		_ = fp.Close()
	}
}

func (f *faultTransport) closeAllPipelines() {
	f.pipeMu.Lock()
	victims := make([]*faultPipeline, 0, len(f.pipes))
	for fp := range f.pipes {
		victims = append(victims, fp)
	}
	f.pipeMu.Unlock()
	for _, fp := range victims {
		_ = fp.Close()
	}
}

type faultPipeline struct {
	parent *faultTransport
	target raft.ServerAddress
	inner  raft.AppendPipeline
	once   sync.Once
}

func (p *faultPipeline) AppendEntries(args *raft.AppendEntriesRequest, resp *raft.AppendEntriesResponse) (raft.AppendFuture, error) {
	if err := p.parent.net.checkLink(p.parent.addr, p.target, p.parent.closedCh); err != nil {
		_ = p.Close()
		return nil, err
	}
	if p.parent.net.isBlocked(p.target, p.parent.addr) {
		_ = p.Close()
		return nil, fmt.Errorf("faultTransport: partitioned %s -> %s", p.target, p.parent.addr)
	}
	return p.inner.AppendEntries(args, resp)
}

func (p *faultPipeline) Consumer() <-chan raft.AppendFuture {
	return p.inner.Consumer()
}

func (p *faultPipeline) Close() error {
	var err error
	p.once.Do(func() {
		p.parent.removePipeline(p)
		err = p.inner.Close()
	})
	return err
}

func TestFaultTransportAsymmetricPartition(t *testing.T) {
	net := newFaultNetwork(42)
	a := net.AddNode("raft-a")
	b := net.AddNode("raft-b")
	defer func() {
		require.NoError(t, a.Close())
		require.NoError(t, a.Close()) // idempotent
		require.NoError(t, b.Close())
	}()

	// Responder goroutine draining both consumers.
	stop := make(chan struct{})
	defer close(stop)
	for _, tr := range []*faultTransport{a, b} {
		go func(tr *faultTransport) {
			for {
				select {
				case <-stop:
					return
				case rpc := <-tr.Consumer():
					rpc.Respond(&raft.AppendEntriesResponse{Success: true}, nil)
				}
			}
		}(tr)
	}

	var resp raft.AppendEntriesResponse
	require.NoError(t, a.AppendEntries("b", "raft-b", &raft.AppendEntriesRequest{}, &resp))
	require.NoError(t, b.AppendEntries("a", "raft-a", &raft.AppendEntriesRequest{}, &resp))

	// Asymmetric partition a -> b blocks both RPC directions whose response or
	// request traverses a -> b, while b -> a fails only on the return path;
	// verify directed request check blocks a -> b immediately.
	net.Partition("raft-a", "raft-b")
	require.Error(t, a.AppendEntries("b", "raft-b", &raft.AppendEntriesRequest{}, &resp))
	require.True(t, net.isBlocked("raft-a", "raft-b"))
	require.False(t, net.isBlocked("raft-b", "raft-a"))

	// Healing a restores bidirectional RPCs.
	net.Heal("raft-a")
	require.NoError(t, a.AppendEntries("b", "raft-b", &raft.AppendEntriesRequest{}, &resp))
	require.NoError(t, b.AppendEntries("a", "raft-a", &raft.AppendEntriesRequest{}, &resp))

	// Isolate blocks all directions until HealAll.
	net.Isolate("raft-a")
	require.Error(t, a.AppendEntries("b", "raft-b", &raft.AppendEntriesRequest{}, &resp))
	require.Error(t, b.AppendEntries("a", "raft-a", &raft.AppendEntriesRequest{}, &resp))

	net.HealAll()
	require.NoError(t, a.AppendEntries("b", "raft-b", &raft.AppendEntriesRequest{}, &resp))
}

type chaosNode struct {
	id      string
	addr    string
	raddr   raft.ServerAddress
	az      string
	dataDir string
	trans   *faultTransport
	coord   *raftcoord.RaftCoordinator
	down    bool
}

type chaosCluster struct {
	t                 *testing.T
	seed              uint64
	rng               *rand.Rand
	clk               *testClock
	net               *faultNetwork
	rootDir           string
	nodes             []*chaosNode
	maxCommittedVer   uint64
	cmdSucceeded      map[cluster.CommandType]int
	stepMu            sync.Mutex
	replaceSteps      []chaosReplaceStep
	maxObservedVoters int
	bootSeq           int
}

type chaosReplaceStep struct {
	stage  string
	voters int
}

func chaosRaftTune(conf *raft.Config) {
	conf.HeartbeatTimeout = 80 * time.Millisecond
	conf.ElectionTimeout = 80 * time.Millisecond
	conf.LeaderLeaseTimeout = 80 * time.Millisecond
	conf.CommitTimeout = 5 * time.Millisecond
	conf.SnapshotThreshold = 64
	conf.TrailingLogs = 32
}

func newChaosCluster(t *testing.T, seed uint64) *chaosCluster {
	t.Helper()
	cc := &chaosCluster{
		t:            t,
		seed:         seed,
		rng:          rand.New(rand.NewPCG(seed^0x517cc1b727220a95, seed)),
		clk:          newTestClock(),
		net:          newFaultNetwork(seed),
		rootDir:      t.TempDir(),
		cmdSucceeded: make(map[cluster.CommandType]int),
	}

	azs := []string{"az-a", "az-b", "az-c"}
	peers := make([]raftcoord.Peer, 0, 3)
	for i := range 3 {
		id := fmt.Sprintf("n%d", i+1)
		raddr := raft.ServerAddress(fmt.Sprintf("raft-%d-%s", seed, id))
		addr := fmt.Sprintf("10.%d.%d.1:7000", seed%200+1, i+1)
		tr := cc.net.AddNode(raddr)
		cc.nodes = append(cc.nodes, &chaosNode{
			id:      id,
			addr:    addr,
			raddr:   raddr,
			az:      azs[i],
			dataDir: filepath.Join(cc.rootDir, id),
			trans:   tr,
		})
		peers = append(peers, raftcoord.Peer{
			ID:       id,
			RaftAddr: string(raddr),
			Addr:     addr,
			Voter:    true,
		})
	}

	for _, n := range cc.nodes {
		coord, err := raftcoord.New(raftcoord.Config{
			ID:                 n.id,
			Addr:               n.addr,
			RaftAddr:           string(n.raddr),
			Peers:              peers,
			DataDir:            n.dataDir,
			InMemory:           false,
			Clock:              cc.clk,
			RaftTransport:      n.trans,
			TuneRaft:           chaosRaftTune,
			OnVoterReplaceStep: cc.recordReplaceStep,
		})
		require.NoError(t, err)
		n.coord = coord
	}

	t.Cleanup(func() {
		cc.net.HealAll()
		for _, n := range cc.nodes {
			if !n.down && n.coord != nil {
				_ = n.coord.Close()
				n.down = true
			}
		}
	})
	return cc
}

func (cc *chaosCluster) recordReplaceStep(stage string, voters int) {
	cc.stepMu.Lock()
	cc.replaceSteps = append(cc.replaceSteps, chaosReplaceStep{stage: stage, voters: voters})
	if voters > cc.maxObservedVoters {
		cc.maxObservedVoters = voters
	}
	cc.stepMu.Unlock()
}

func (cc *chaosCluster) recordVoterCount(n *chaosNode) {
	v, err := n.coord.VoterCount()
	if err != nil {
		return
	}
	cc.stepMu.Lock()
	if v > cc.maxObservedVoters {
		cc.maxObservedVoters = v
	}
	cc.stepMu.Unlock()
	require.LessOrEqual(cc.t, v, 3, "seed %d: voter count must never exceed 3 (got %d on %s)", cc.seed, v, n.id)
}

func (cc *chaosCluster) waitLeader(exclude *chaosNode) *chaosNode {
	cc.t.Helper()
	var leader *chaosNode
	require.Eventually(cc.t, func() bool {
		leader = nil
		for _, n := range cc.nodes {
			if n.down || n == exclude {
				continue
			}
			if n.coord.IsLeader() {
				leader = n
				return true
			}
		}
		return false
	}, 10*time.Second, 15*time.Millisecond, "seed %d: timed out waiting for Raft leader", cc.seed)
	return leader
}

func (cc *chaosCluster) waitStableLeader() *chaosNode {
	cc.t.Helper()
	var leader *chaosNode
	require.Eventually(cc.t, func() bool {
		leaders := 0
		leader = nil
		for _, n := range cc.nodes {
			if n.down {
				continue
			}
			if n.coord.IsLeader() {
				leaders++
				leader = n
			}
		}
		return leaders == 1 && leader != nil
	}, 10*time.Second, 15*time.Millisecond, "seed %d: timed out waiting for single stable Raft leader", cc.seed)
	return leader
}

func (cc *chaosCluster) proposeInit(ctx context.Context, cmd cluster.Command) *cluster.Table {
	cc.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		leader := cc.waitLeader(nil)
		cc.recordVoterCount(leader)
		if tbl := leader.coord.Table(); tbl != nil && tbl.Version >= 1 {
			return tbl
		}
		propCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		tbl, err := leader.coord.Propose(propCtx, cmd)
		cancel()
		if err == nil {
			return tbl
		}
		if errors.Is(err, cluster.ErrAlreadyExists) {
			if tbl := leader.coord.Table(); tbl != nil && tbl.Version >= 1 {
				return tbl
			}
		}
		retryable := errors.Is(err, cluster.ErrNotLeader) ||
			errors.Is(err, context.DeadlineExceeded)
		require.True(cc.t, retryable, "seed %d: unexpected error proposing CmdInit: %v", cc.seed, err)
		require.True(cc.t, time.Now().Before(deadline), "seed %d: timed out committing CmdInit (last err: %v)", cc.seed, err)
		time.Sleep(15 * time.Millisecond)
	}
}

func (cc *chaosCluster) reportOnLeader(ctx context.Context, exclude *chaosNode, rep cluster.NodeReport) (*chaosNode, cluster.ReportReply) {
	cc.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		var leader *chaosNode
		if exclude == nil {
			leader = cc.waitStableLeader()
		} else {
			leader = cc.waitLeader(exclude)
		}
		if rep.NodeID == "" {
			rep.NodeID = leader.id
		}
		repCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		reply, err := leader.coord.Report(repCtx, rep)
		cancel()
		if err == nil {
			return leader, reply
		}
		retryable := errors.Is(err, cluster.ErrNotLeader) || errors.Is(err, context.DeadlineExceeded)
		require.True(cc.t, retryable, "seed %d: unexpected Report error on %s: %v", cc.seed, leader.id, err)
		require.True(cc.t, time.Now().Before(deadline), "seed %d: timed out reporting to leader (last err: %v)", cc.seed, err)
		time.Sleep(15 * time.Millisecond)
	}
}

func (cc *chaosCluster) proposeStrict(ctx context.Context, cmdType cluster.CommandType) *cluster.Table {
	cc.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		leader := cc.waitLeader(nil)
		cc.recordVoterCount(leader)
		cmd, ok := cc.buildCommand(leader.coord.Table(), cmdType)
		if !ok {
			return leader.coord.Table()
		}

		propCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		tbl, err := leader.coord.Propose(propCtx, cmd)
		cancel()
		if err == nil {
			require.Greater(cc.t, tbl.Version, cc.maxCommittedVer,
				"seed %d: Table.Version must advance monotonically on %s (got %d, prev max %d)",
				cc.seed, cmdType, tbl.Version, cc.maxCommittedVer)
			cc.maxCommittedVer = tbl.Version
			cc.cmdSucceeded[cmdType]++
			return tbl
		}

		// Under active fault injection (drops/partitions/leadership changes),
		// ErrNotLeader, ErrEpochMismatch (stale read during turnover), or
		// per-attempt deadline exceeded may occur and should be retried on the
		// current leader.
		retryable := errors.Is(err, cluster.ErrNotLeader) ||
			errors.Is(err, cluster.ErrEpochMismatch) ||
			errors.Is(err, context.DeadlineExceeded)
		require.True(cc.t, retryable, "seed %d: unexpected error proposing %s: %v", cc.seed, cmdType, err)
		require.True(cc.t, time.Now().Before(deadline), "seed %d: timed out committing %s (last err: %v)", cc.seed, cmdType, err)
		time.Sleep(15 * time.Millisecond)
	}
}

func (cc *chaosCluster) buildCommand(t *cluster.Table, cmdType cluster.CommandType) (cluster.Command, bool) {
	switch cmdType {
	case cluster.CmdRegisterNode:
		cc.bootSeq++
		target := cc.nodes[cc.rng.IntN(len(cc.nodes))]
		return cluster.Command{
			Type: cluster.CmdRegisterNode,
			Node: cluster.NodeRow{
				ID:     target.id,
				Addr:   target.addr,
				AZ:     target.az,
				BootID: fmt.Sprintf("boot-%d-%d", cc.seed, cc.bootSeq),
				Voter:  true,
			},
		}, true

	case cluster.CmdAddShards:
		kind := cluster.ShardKindRun
		if cc.rng.IntN(2) == 1 {
			kind = cluster.ShardKindIdem
		}
		return cluster.Command{
			Type:      cluster.CmdAddShards,
			Count:     1,
			ShardKind: kind,
		}, true

	case cluster.CmdAddEpoch:
		if len(t.RunShardIDs) == 0 {
			return cluster.Command{}, false
		}
		cc.clk.Advance(100 * time.Millisecond)
		startMS := cc.clk.NowMS() + cluster.MinEpochLeadMS + 1000
		if len(t.Epochs) > 0 {
			lastStart := t.Epochs[len(t.Epochs)-1].StartMS
			if startMS <= lastStart {
				startMS = lastStart + 1000
			}
		}
		count := min(len(t.RunShardIDs), 3)
		shards := make([]cluster.WeightedShard, 0, count)
		for i := range count {
			shards = append(shards, cluster.WeightedShard{
				ShardID: t.RunShardIDs[i],
				Weight:  uint32(100 + cc.rng.IntN(50)),
			})
		}
		return cluster.Command{
			Type:        cluster.CmdAddEpoch,
			StartMS:     startMS,
			EpochShards: shards,
		}, true

	case cluster.CmdElectPrimary:
		candidates := cc.multiInSyncShards(t)
		if len(candidates) == 0 {
			return cluster.Command{}, false
		}
		for _, idx := range cc.rng.Perm(len(candidates)) {
			s := candidates[idx]
			var target string
			for _, id := range s.InSync {
				if id != s.Primary && t.IsInSyncBootCurrent(s.ShardID, id) {
					target = id
					break
				}
			}
			if target == "" {
				// If all InSync members rebooted, any InSync member is eligible.
				allRebooted := true
				for _, id := range s.InSync {
					if t.IsInSyncBootCurrent(s.ShardID, id) {
						allRebooted = false
						break
					}
				}
				if !allRebooted {
					continue
				}
				target = pickOther(s.InSync, s.Primary)
			}
			return cluster.Command{
				Type:                  cluster.CmdElectPrimary,
				ShardID:               s.ShardID,
				ExpectedEpoch:         s.Epoch,
				ExpectedTerm:          s.Term,
				NodeID:                target,
				CandidateBootID:       t.Nodes[target].BootID,
				CandidateTerm:         s.Term,
				CandidateLSN:          100 + uint64(cc.bootSeq),
				CandidateDurableLSN:   100 + uint64(cc.bootSeq),
				ShrinkInSyncToPrimary: false,
			}, true
		}
		return cluster.Command{}, false

	case cluster.CmdConfirmTermBarrier:
		if len(t.RunShardIDs) == 0 {
			return cluster.Command{}, false
		}
		for _, idx := range cc.rng.Perm(len(t.RunShardIDs)) {
			id := t.RunShardIDs[idx]
			s := t.Shards[id]
			if !t.IsInSyncBootCurrent(s.ShardID, s.Primary) {
				continue
			}
			return cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        s.ShardID,
				ExpectedEpoch:  s.Epoch,
				NodeID:         s.Primary,
				ProposerNodeID: s.Primary,
				ProposerBootID: s.PrimaryBootID,
				Term:           s.Term,
			}, true
		}
		return cluster.Command{}, false

	case cluster.CmdTransferPrimary:
		candidates := cc.multiInSyncShards(t)
		if len(candidates) == 0 {
			return cluster.Command{}, false
		}
		for _, idx := range cc.rng.Perm(len(candidates)) {
			s := candidates[idx]
			if !t.IsInSyncBootCurrent(s.ShardID, s.Primary) {
				continue
			}
			var target string
			for _, id := range s.InSync {
				if id != s.Primary && t.IsInSyncBootCurrent(s.ShardID, id) {
					target = id
					break
				}
			}
			if target == "" {
				continue
			}
			return cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         s.ShardID,
				ExpectedEpoch:   s.Epoch,
				ExpectedTerm:    s.Term,
				FromNode:        s.Primary,
				ToNode:          target,
				CandidateBootID: t.Nodes[target].BootID,
			}, true
		}
		return cluster.Command{}, false

	default:
		return cluster.Command{}, false
	}
}

func (cc *chaosCluster) multiInSyncShards(t *cluster.Table) []cluster.ShardRow {
	ids := slices.Clone(t.RunShardIDs)
	slices.Sort(ids)
	var out []cluster.ShardRow
	for _, id := range ids {
		s, ok := t.Shards[id]
		if ok && s.Primary != "" && len(s.InSync) >= 2 {
			out = append(out, s)
		}
	}
	return out
}

func pickOther(items []string, current string) string {
	for _, item := range items {
		if item != current {
			return item
		}
	}
	return current
}

func (cc *chaosCluster) waitLiveCaughtUp(ctx context.Context, targetVersion uint64) {
	cc.t.Helper()
	for _, n := range cc.nodes {
		if n.down {
			continue
		}
		tbl, err := n.coord.Watch(ctx, targetVersion-1)
		require.NoError(cc.t, err, "seed %d: node %s failed to catch up to version %d", cc.seed, n.id, targetVersion)
		require.GreaterOrEqual(cc.t, tbl.Version, targetVersion)
	}
}

func TestRaftChaosPartitionsLeaderKillsAndVoterReplacement(t *testing.T) {
	seeds := []uint64{101, 202, 303}

	allCmdTypes := []cluster.CommandType{
		cluster.CmdRegisterNode,
		cluster.CmdAddShards,
		cluster.CmdAddEpoch,
		cluster.CmdElectPrimary,
		cluster.CmdConfirmTermBarrier,
		cluster.CmdTransferPrimary,
	}

	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			cc := newChaosCluster(t, seed)
			leader := cc.waitStableLeader()
			cc.recordVoterCount(leader)

			// Phase 1: Initialize routing table on the Raft leader.
			initNodes := make([]cluster.NodeRow, 0, len(cc.nodes))
			for i, n := range cc.nodes {
				initNodes = append(initNodes, cluster.NodeRow{
					ID:     n.id,
					Addr:   n.addr,
					AZ:     n.az,
					BootID: fmt.Sprintf("boot-init-%d-%d", seed, i+1),
					Voter:  true,
				})
			}
			initTbl := cc.proposeInit(ctx, cluster.Command{
				Type:          cluster.CmdInit,
				Nodes:         initNodes,
				RF:            2,
				NumRunShards:  4,
				NumIdemShards: 2,
			})
			require.Equal(t, uint64(1), initTbl.Version)
			cc.maxCommittedVer = initTbl.Version
			cc.waitLiveCaughtUp(ctx, 1)

			// Phase 2: Seeded packet drops & delays while exercising all 6 command types
			// plus extra randomized commands.
			cc.net.SetFaults(0.05, 4*time.Millisecond)
			perm := cc.rng.Perm(len(allCmdTypes))
			for _, idx := range perm {
				cc.proposeStrict(ctx, allCmdTypes[idx])
			}
			for range 4 {
				cc.proposeStrict(ctx, allCmdTypes[cc.rng.IntN(len(allCmdTypes))])
			}

			// Phase 3: Asymmetric one-way partition while proposing commands.
			leader = cc.waitLeader(nil)
			var follower *chaosNode
			for _, n := range cc.nodes {
				if n != leader && !n.down {
					follower = n
					break
				}
			}
			require.NotNil(t, follower)
			if cc.rng.IntN(2) == 0 {
				cc.net.Partition(leader.raddr, follower.raddr)
			} else {
				cc.net.Partition(follower.raddr, leader.raddr)
			}
			for range 2 {
				cc.proposeStrict(ctx, allCmdTypes[cc.rng.IntN(len(allCmdTypes))])
			}
			cc.net.HealAll()

			// Phase 4: Isolate active leader and assert zero split-brain Report()
			// lease grants (VerifyLeader rejects stale leader with ErrNotLeader).
			oldLeader, okReply := cc.reportOnLeader(ctx, nil, cluster.NodeReport{
				BootID: "boot-healthy",
			})
			require.Greater(t, okReply.LeaseTTL, time.Duration(0))

			cc.net.Isolate(oldLeader.raddr)
			// Let any in-flight pre-partition heartbeat from the preceding
			// Report/VerifyLeader complete (well under LeaderLeaseTimeout=80ms)
			// so the next Report exercises VerifyLeader strictly post-isolation.
			time.Sleep(15 * time.Millisecond)
			staleCtx, staleCancel := context.WithTimeout(ctx, 2*time.Second)
			staleReply, staleErr := oldLeader.coord.Report(staleCtx, cluster.NodeReport{
				NodeID: "stale-split-brain",
				BootID: "boot-stale",
			})
			staleCancel()
			require.ErrorIs(t, staleErr, cluster.ErrNotLeader,
				"isolated old leader must reject Report via VerifyLeader")
			require.Zero(t, staleReply.LeaseTTL, "isolated old leader must never grant a lease")
			require.NotContains(t, oldLeader.coord.LatestReports(), "stale-split-brain")

			// Remaining majority elects a new leader, grants leases, and commits new versions.
			newLeader, newReply := cc.reportOnLeader(ctx, oldLeader, cluster.NodeReport{
				BootID: "boot-majority",
			})
			require.NotEqual(t, oldLeader.id, newLeader.id)
			require.Greater(t, newReply.LeaseTTL, time.Duration(0))
			cc.proposeStrict(ctx, cluster.CmdConfirmTermBarrier)

			// Re-verify isolated old leader still rejects Report after majority failover.
			staleCtx2, staleCancel2 := context.WithTimeout(ctx, 2*time.Second)
			staleReply2, staleErr2 := oldLeader.coord.Report(staleCtx2, cluster.NodeReport{
				NodeID: "stale-after-failover",
				BootID: "boot-stale-2",
			})
			staleCancel2()
			require.ErrorIs(t, staleErr2, cluster.ErrNotLeader)
			require.Zero(t, staleReply2.LeaseTTL)

			cc.net.Heal(oldLeader.raddr)
			cc.waitLiveCaughtUp(ctx, cc.maxCommittedVer)

			// Phase 5: Forced Snapshot() on leader plus additional chaos proposals.
			_ = cc.waitStableLeader()
			cc.proposeStrict(ctx, cluster.CmdRegisterNode)
			leader = cc.waitStableLeader()
			require.NoError(t, leader.coord.Snapshot())

			cc.net.SetFaults(0.05, 3*time.Millisecond)
			for range 2 {
				cc.proposeStrict(ctx, allCmdTypes[cc.rng.IntN(len(allCmdTypes))])
			}
			cc.net.HealAll()

			// Phase 6: Leader shutdown + persistent restart from the same DataDir.
			killed := cc.waitStableLeader()
			cc.net.Isolate(killed.raddr)
			killed.down = true
			require.NoError(t, killed.coord.Close())

			survivorLeader := cc.waitLeader(killed)
			require.NotEqual(t, killed.id, survivorLeader.id)
			cc.proposeStrict(ctx, cluster.CmdAddShards)
			cc.proposeStrict(ctx, cluster.CmdTransferPrimary)
			survivorLeader = cc.waitLeader(killed)
			require.NoError(t, survivorLeader.coord.Snapshot())

			// Restart the killed node from its durable BoltDB/snapshot directory.
			killed.trans = cc.net.ReplaceNode(killed.raddr)
			restarted, err := raftcoord.New(raftcoord.Config{
				ID:                 killed.id,
				Addr:               killed.addr,
				RaftAddr:           string(killed.raddr),
				NoBootstrap:        true,
				DataDir:            killed.dataDir,
				InMemory:           false,
				Clock:              cc.clk,
				RaftTransport:      killed.trans,
				TuneRaft:           chaosRaftTune,
				OnVoterReplaceStep: cc.recordReplaceStep,
			})
			require.NoError(t, err)
			killed.coord = restarted
			killed.down = false
			cc.net.Heal(killed.raddr)
			cc.waitLiveCaughtUp(ctx, cc.maxCommittedVer)

			// Phase 7: Safe ReplaceVoter (AddNonvoter -> caught up -> RemoveServer -> AddVoter)
			// never exceeding 3 voters.
			leader = cc.waitStableLeader()
			var followers []*chaosNode
			for _, n := range cc.nodes {
				if n != leader && !n.down {
					followers = append(followers, n)
				}
			}
			require.Len(t, followers, 2)
			victim := followers[cc.rng.IntN(len(followers))]

			n4ID := "n4"
			n4RAddr := raft.ServerAddress(fmt.Sprintf("raft-%d-%s", seed, n4ID))
			n4Addr := fmt.Sprintf("10.%d.4.1:7000", seed%200+1)
			n4Trans := cc.net.AddNode(n4RAddr)
			n4Node := &chaosNode{
				id:      n4ID,
				addr:    n4Addr,
				raddr:   n4RAddr,
				az:      victim.az,
				dataDir: filepath.Join(cc.rootDir, n4ID),
				trans:   n4Trans,
			}
			n4Coord, err := raftcoord.New(raftcoord.Config{
				ID:                 n4Node.id,
				Addr:               n4Node.addr,
				RaftAddr:           string(n4Node.raddr),
				NoBootstrap:        true,
				DataDir:            n4Node.dataDir,
				InMemory:           false,
				Clock:              cc.clk,
				RaftTransport:      n4Node.trans,
				TuneRaft:           chaosRaftTune,
				OnVoterReplaceStep: cc.recordReplaceStep,
			})
			require.NoError(t, err)
			n4Node.coord = n4Coord

			cc.stepMu.Lock()
			cc.replaceSteps = nil
			cc.stepMu.Unlock()

			require.NoError(t, leader.coord.ReplaceVoter(ctx, victim.id, n4Node.id, string(n4Node.raddr), n4Node.addr))

			cc.stepMu.Lock()
			gotSteps := slices.Clone(cc.replaceSteps)
			maxVoters := cc.maxObservedVoters
			cc.stepMu.Unlock()
			require.Equal(t, []chaosReplaceStep{
				{stage: "nonvoter_caught_up", voters: 3},
				{stage: "old_removed", voters: 2},
				{stage: "new_promoted", voters: 3},
			}, gotSteps, "seed %d: ReplaceVoter must follow 3 -> 2 -> 3 order", seed)
			require.LessOrEqual(t, maxVoters, 3, "seed %d: voter count must never exceed 3", seed)

			// Shut down the replaced voter and update active roster to include n4.
			cc.net.Isolate(victim.raddr)
			victim.down = true
			require.NoError(t, victim.coord.Close())
			for i, n := range cc.nodes {
				if n == victim {
					cc.nodes[i] = n4Node
					break
				}
			}
			for _, n := range cc.nodes {
				n.coord.SetPeerAddr(n4Node.id, n4Node.addr)
			}

			// Phase 8: Quiescence, final proposal, exact byte-for-byte FSM agreement,
			// and clean shutdown.
			cc.net.HealAll()
			_ = cc.waitStableLeader()
			finalTbl := cc.proposeStrict(ctx, cluster.CmdRegisterNode)

			// Confirm all 6 command types committed at least once during this seed.
			for _, ct := range allCmdTypes {
				require.GreaterOrEqual(t, cc.cmdSucceeded[ct], 1,
					"seed %d: command type %s must have succeeded at least once", seed, ct)
			}

			finalBytes, err := finalTbl.MarshalBinary()
			require.NoError(t, err)
			for _, n := range cc.nodes {
				require.False(t, n.down)
				gotTbl, err := n.coord.Watch(ctx, finalTbl.Version-1)
				require.NoError(t, err)
				require.Equal(t, finalTbl.Version, gotTbl.Version)

				gotBytes, err := gotTbl.MarshalBinary()
				require.NoError(t, err)
				require.Equal(t, finalBytes, gotBytes,
					"seed %d: node %s FSM table diverged from leader at quiescence", seed, n.id)

				v, err := n.coord.VoterCount()
				require.NoError(t, err)
				require.Equal(t, 3, v, "seed %d: node %s must observe 3 voters at quiescence", seed, n.id)
			}

			cc.stepMu.Lock()
			require.LessOrEqual(t, cc.maxObservedVoters, 3, "seed %d: maxObservedVoters exceeded 3", seed)
			cc.stepMu.Unlock()

			// Clean Close() of all live nodes must return nil without panics or races.
			for _, n := range cc.nodes {
				require.NoError(t, n.coord.Close())
				n.down = true
			}
		})
	}
}
