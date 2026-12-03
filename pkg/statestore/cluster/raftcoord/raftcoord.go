// Package raftcoord implements a HashiCorp Raft backed cluster.Coordinator for
// the State Store control plane.
package raftcoord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

const (
	defaultApplyTimeout = 10 * time.Second
	learnerPollInterval = 25 * time.Millisecond
)

// Peer describes one Raft cluster member in the initial bootstrap topology.
type Peer struct {
	ID       string
	RaftAddr string
	Addr     string
	Voter    bool
}

// Config configures a RaftCoordinator instance.
type Config struct {
	ID       string
	Addr     string
	RaftAddr string
	Peers    []Peer
	// NoBootstrap skips Raft bootstrap when starting a new node that will be
	// added to an existing cluster via AddNonvoter/AddVoter.
	NoBootstrap bool

	// DataDir holds the BoltDB log/stable store and file snapshots when
	// InMemory is false.
	DataDir  string
	InMemory bool

	// Clock supplies monotonic time for lease tracking and wall-clock time for
	// RaftLeaderNowMS. Defaults to sys.NewRealClock() when nil.
	Clock        sys.Clock
	LeaseTTL     time.Duration
	MaxDrift     time.Duration
	ApplyTimeout time.Duration

	// RaftTransport injects a custom Raft transport (e.g., InmemTransport for
	// multi-node tests). When nil, a TCP transport is bound to RaftAddr.
	RaftTransport raft.Transport
	// TuneRaft optionally adjusts HashiCorp Raft timeouts before startup.
	TuneRaft func(*raft.Config)
	// OnVoterReplaceStep optionally observes committed intermediate steps
	// during ReplaceVoter ("nonvoter_caught_up", "old_removed", "new_promoted")
	// along with the current voting quorum size.
	OnVoterReplaceStep func(stage string, voterCount int)
}

type barrierFlight struct {
	done chan struct{}
	err  error
}

// RaftCoordinator is a HashiCorp Raft backed implementation of
// cluster.Coordinator.
type RaftCoordinator struct {
	cfg          Config
	clock        sys.Clock
	applyTimeout time.Duration
	leases       *cluster.CoordinatorLeaseBook
	raft         *raft.Raft
	boltStore    *raftboltdb.BoltStore
	ownedTrans   raft.Transport
	progress     *progressTracker

	isLeader   atomic.Bool
	leaderTerm atomic.Uint64
	leaderMu   sync.Mutex
	observer   *raft.Observer
	stopCh     chan struct{}
	doneCh     chan struct{}

	barrierMu      sync.Mutex
	barrierRunning *barrierFlight
	barrierNext    *barrierFlight

	mu      sync.Mutex
	table   *cluster.Table
	addrs   map[raft.ServerID]string
	changed chan struct{}
	closed  bool
}

// New starts a RaftCoordinator backed by HashiCorp Raft and begins tracking
// leadership transitions and monotonic leases.
func New(cfg Config) (*RaftCoordinator, error) {
	if cfg.ID == "" {
		return nil, fmt.Errorf("raftcoord: node ID is required")
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	applyTimeout := cfg.ApplyTimeout
	if applyTimeout <= 0 {
		applyTimeout = defaultApplyTimeout
	}

	c := &RaftCoordinator{
		cfg:          cfg,
		clock:        clk,
		applyTimeout: applyTimeout,
		leases:       cluster.NewCoordinatorLeaseBook(cfg.LeaseTTL, cfg.MaxDrift),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
		table:        cluster.NewTable(),
		addrs:        map[raft.ServerID]string{},
		changed:      make(chan struct{}),
	}

	var servers []raft.Server
	raftAddr := cfg.RaftAddr
	for _, p := range cfg.Peers {
		if p.ID == cfg.ID && raftAddr == "" {
			raftAddr = p.RaftAddr
		}
		suffrage := raft.Nonvoter
		if p.Voter {
			suffrage = raft.Voter
		}
		servers = append(servers, raft.Server{
			Suffrage: suffrage,
			ID:       raft.ServerID(p.ID),
			Address:  raft.ServerAddress(p.RaftAddr),
		})
		if p.Addr != "" {
			c.addrs[raft.ServerID(p.ID)] = p.Addr
		}
	}
	if cfg.Addr != "" {
		c.addrs[raft.ServerID(cfg.ID)] = cfg.Addr
	}

	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(cfg.ID)
	conf.LogOutput = io.Discard
	conf.LogLevel = "OFF"
	if cfg.TuneRaft != nil {
		cfg.TuneRaft(conf)
	}

	fail := func(err error) (*RaftCoordinator, error) {
		if c.boltStore != nil {
			_ = c.boltStore.Close()
		}
		if c.ownedTrans != nil {
			if cl, ok := c.ownedTrans.(raft.WithClose); ok {
				_ = cl.Close()
			}
		}
		return nil, fmt.Errorf("raftcoord: %w", err)
	}

	var (
		logs   raft.LogStore
		stable raft.StableStore
		snaps  raft.SnapshotStore
	)
	if cfg.InMemory {
		mem := raft.NewInmemStore()
		logs, stable, snaps = mem, mem, raft.NewInmemSnapshotStore()
	} else {
		if cfg.DataDir == "" {
			return fail(errors.New("DataDir is required when InMemory is false"))
		}
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			return fail(err)
		}
		store, err := raftboltdb.NewBoltStore(filepath.Join(cfg.DataDir, "raft.db"))
		if err != nil {
			return fail(err)
		}
		c.boltStore = store
		logs, stable = store, store
		snaps, err = raft.NewFileSnapshotStore(cfg.DataDir, 2, io.Discard)
		if err != nil {
			return fail(err)
		}
	}

	trans := cfg.RaftTransport
	if trans == nil {
		if raftAddr == "" {
			return fail(errors.New("RaftAddr or RaftTransport is required"))
		}
		addr, err := net.ResolveTCPAddr("tcp", raftAddr)
		if err != nil {
			return fail(err)
		}
		trans, err = raft.NewTCPTransport(raftAddr, addr, 3, applyTimeout, io.Discard)
		if err != nil {
			return fail(err)
		}
		c.ownedTrans = trans
	}

	progress, raftTrans := wrapProgressTransport(trans)
	c.progress = progress

	existing, err := raft.HasExistingState(logs, stable, snaps)
	if err != nil {
		return fail(err)
	}
	if !existing && !cfg.NoBootstrap && len(servers) > 0 {
		membership := raft.Configuration{Servers: servers}
		if err := raft.BootstrapCluster(conf, logs, stable, snaps, raftTrans, membership); err != nil {
			return fail(err)
		}
	}

	r, err := raft.NewRaft(conf, (*fsm)(c), logs, stable, snaps, raftTrans)
	if err != nil {
		return fail(err)
	}
	c.raft = r
	c.observer = raft.NewObserver(nil, false, c.onRaftObservation)
	c.raft.RegisterObserver(c.observer)
	go c.watchLeadership()
	return c, nil
}

// NewInmemTransport creates an in-memory HashiCorp Raft transport for tests.
func NewInmemTransport(addr string) (raft.ServerAddress, *raft.InmemTransport) {
	return raft.NewInmemTransport(raft.ServerAddress(addr))
}

// ConnectInmemTransports fully meshes a slice of in-memory Raft transports.
func ConnectInmemTransports(transports ...*raft.InmemTransport) {
	for i, a := range transports {
		for j, b := range transports {
			if i != j {
				a.Connect(b.LocalAddr(), b)
			}
		}
	}
}

func (c *RaftCoordinator) onRaftObservation(o *raft.Observation) bool {
	state, ok := o.Data.(raft.RaftState)
	if !ok {
		return false
	}
	// Revoke leadership synchronously inside Raft's state transition so callers
	// cannot observe stale leadership or record stale reports after step-down.
	if state != raft.Leader {
		c.onLoseLeadership()
	}
	return false
}

func (c *RaftCoordinator) onBecomeLeader() {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()

	term := c.raft.CurrentTerm()
	if term == 0 || c.raft.State() != raft.Leader {
		return
	}
	if c.leaderTerm.Load() == term && c.isLeader.Load() {
		return
	}

	c.leases.OnBecomeLeader(c.clock.MonoNow())

	// Re-check after initializing the grace window in case Raft stepped down
	// just before its observer acquired leaderMu.
	if c.raft.State() != raft.Leader || c.raft.CurrentTerm() != term {
		c.leaderTerm.Store(0)
		c.isLeader.Store(false)
		c.leases.OnLoseLeadership()
		return
	}

	c.leaderTerm.Store(term)
	c.isLeader.Store(true)
}

func (c *RaftCoordinator) onLoseLeadership() {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()

	c.leaderTerm.Store(0)
	c.isLeader.Store(false)
	c.leases.OnLoseLeadership()
	if c.progress != nil {
		c.progress.notify()
	}
}

func (c *RaftCoordinator) watchLeadership() {
	defer close(c.doneCh)
	leaderCh := c.raft.LeaderCh()
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		select {
		case <-c.stopCh:
			return
		case isLeader := <-leaderCh:
			if isLeader {
				c.onBecomeLeader()
			} else {
				c.onLoseLeadership()
			}
		}
	}
}

func (c *RaftCoordinator) publishLocked(next *cluster.Table) {
	c.table = next
	var leaseTTL, maxDrift time.Duration
	if next.LeaseTTLMS > 0 {
		leaseTTL = next.LeaseTTL()
	}
	if next.MaxDriftMS > 0 {
		maxDrift = next.MaxDrift()
	}
	if leaseTTL > 0 || maxDrift > 0 {
		c.leases.SetBounds(leaseTTL, maxDrift)
	}
	for id, n := range next.Nodes {
		if n.Addr != "" {
			c.addrs[raft.ServerID(id)] = n.Addr
		}
	}
	if !c.closed {
		close(c.changed)
		c.changed = make(chan struct{})
	}
}

// Table returns the latest committed immutable routing table.
func (c *RaftCoordinator) Table() *cluster.Table {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.table
}

// Watch blocks until the committed table version exceeds afterVersion, ctx is
// cancelled, or the coordinator is closed.
func (c *RaftCoordinator) Watch(ctx context.Context, afterVersion uint64) (*cluster.Table, error) {
	for {
		c.mu.Lock()
		if c.table.Version > afterVersion {
			t := c.table
			c.mu.Unlock()
			return t, nil
		}
		if c.closed {
			c.mu.Unlock()
			return nil, context.Canceled
		}
		ch := c.changed
		c.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Propose replicates cmd through Raft and returns the resulting immutable
// table once committed. Returns cluster.ErrNotLeader when called on a
// non-leader node.
func (c *RaftCoordinator) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.IsLeader() {
		return nil, cluster.ErrNotLeader
	}
	if cmd.Type == cluster.CmdAddEpoch {
		// Always stamp the leader's wall clock before encoding so remote
		// callers cannot bypass the minimum epoch lead-time guard.
		cmd.LeaderNowMS = c.clock.NowMS()
	}
	if cmd.Type == cluster.CmdInit && cmd.ProtocolVersion == 0 {
		// a new cluster starts at the newest table protocol of this binary.
		// the version is written into the log entry, so every replay of the
		// entry applies the same rules.
		cmd.ProtocolVersion = cluster.CurrentTableProtocolVersion
	}
	data, err := cluster.EncodeCommand(cmd)
	if err != nil {
		return nil, err
	}

	future := c.raft.Apply(data, c.applyTimeout)
	done := make(chan error, 1)
	go func() {
		done <- future.Error()
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.stopCh:
		return nil, cluster.ErrNotLeader
	case err := <-done:
		if err != nil {
			return nil, mapRaftErr(err)
		}
	}

	res, ok := future.Response().(applyResult)
	if !ok {
		return nil, fmt.Errorf("raftcoord: unexpected FSM response type %T", future.Response())
	}
	return res.table, res.err
}

// Report accepts a node heartbeat on the Raft leader, executes a coalesced
// Raft barrier so quorum leadership and FSM table state are linearizable,
// records its monotonic lease bound against the committed routing table, and
// returns per-shard lease grants, leader wall-clock timestamp, and table update.
func (c *RaftCoordinator) Report(ctx context.Context, rep cluster.NodeReport) (cluster.ReportReply, error) {
	if err := ctx.Err(); err != nil {
		return cluster.ReportReply{}, err
	}
	// Sample leader monotonic clock BEFORE waiting on Raft so any barrier
	// latency strictly shortens remaining lease time rather than extending it.
	nowMono := c.clock.MonoNow()
	term, ok := c.activeLeaderTerm()
	if !ok {
		return cluster.ReportReply{}, cluster.ErrNotLeader
	}
	if err := c.barrierLeader(ctx); err != nil {
		return cluster.ReportReply{}, err
	}

	c.leaderMu.Lock()
	if !c.isLeaderForTermLocked(term) {
		c.leaderMu.Unlock()
		return cluster.ReportReply{}, cluster.ErrNotLeader
	}
	t := c.Table()
	_, leaseGranted, grantedShards := c.leases.RecordReport(t, rep, nowMono)
	c.leaderMu.Unlock()

	leaseTTL := time.Duration(0)
	if leaseGranted {
		if t != nil && t.LeaseTTLMS > 0 {
			leaseTTL = t.LeaseTTL()
		} else {
			leaseTTL = c.leases.LeaseTTL()
		}
	}

	reply := cluster.ReportReply{
		TableVersion:    t.Version,
		RaftLeaderNowMS: c.clock.NowMS(),
		LeaseTTL:        leaseTTL,
		LeaderID:        c.cfg.ID,
		GrantedShards:   grantedShards,
	}
	if rep.KnownTableVersion == 0 || rep.KnownTableVersion < t.Version {
		reply.Table = t
	}
	return reply, nil
}

// LatestReports returns a snapshot of the latest node heartbeat reports seen
// by this leader.
func (c *RaftCoordinator) LatestReports() map[string]cluster.NodeReportState {
	return c.leases.LatestReports()
}

func (c *RaftCoordinator) activeLeaderTerm() (uint64, bool) {
	term1 := c.raft.CurrentTerm()
	if !c.isLeader.Load() || c.raft.State() != raft.Leader {
		return 0, false
	}
	lt := c.leaderTerm.Load()
	term2 := c.raft.CurrentTerm()
	if lt == 0 || lt != term1 || term1 != term2 {
		return 0, false
	}
	return lt, true
}

func (c *RaftCoordinator) isLeaderForTermLocked(term uint64) bool {
	if term == 0 || !c.isLeader.Load() || c.leaderTerm.Load() != term {
		return false
	}
	return c.raft.State() == raft.Leader && c.raft.CurrentTerm() == term
}

// IsLeader reports whether this node is the active Raft leader and has
// initialized its leadership grace window for the current Raft term.
func (c *RaftCoordinator) IsLeader() bool {
	_, ok := c.activeLeaderTerm()
	return ok
}

// SetPeerAddr records or updates the application RPC address for a Raft peer
// so LeaderAddr resolves to it before a CmdRegisterNode entry commits.
func (c *RaftCoordinator) SetPeerAddr(nodeID, appAddr string) {
	if nodeID == "" || appAddr == "" {
		return
	}
	c.mu.Lock()
	c.addrs[raft.ServerID(nodeID)] = appAddr
	c.mu.Unlock()
}

// LeaderAddr returns the application address (or Raft address if unknown) of
// the current Raft leader.
func (c *RaftCoordinator) LeaderAddr() string {
	raftAddr, id := c.raft.LeaderWithID()
	if id == "" {
		return ""
	}
	c.mu.Lock()
	addr := c.addrs[id]
	c.mu.Unlock()
	if addr != "" {
		return addr
	}
	return string(raftAddr)
}

// LeaderGraceUntil returns the monotonic instant after which this leader may
// safely elect primaries following a leadership change.
func (c *RaftCoordinator) LeaderGraceUntil() time.Duration {
	return c.leases.LeaderGraceUntil()
}

// LeaseBook exposes the underlying CoordinatorLeaseBook so the controller can
// coordinate lease renewals with in-flight primary promotions.
func (c *RaftCoordinator) LeaseBook() *cluster.CoordinatorLeaseBook {
	return c.leases
}

// AddNonvoter adds a learning (non-voting) member to the Raft configuration so
// it can catch up via snapshot and log replication before being promoted.
func (c *RaftCoordinator) AddNonvoter(ctx context.Context, id, raftAddr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsLeader() {
		return cluster.ErrNotLeader
	}
	return c.waitIndexFuture(ctx, c.raft.AddNonvoter(raft.ServerID(id), raft.ServerAddress(raftAddr), 0, c.applyTimeout))
}

// AddNonvoterWithAddr registers the peer's application RPC address and adds it
// as a learning (non-voting) member to the Raft configuration.
func (c *RaftCoordinator) AddNonvoterWithAddr(ctx context.Context, id, raftAddr, appAddr string) error {
	_, err := c.addNonvoterWithAddrIndex(ctx, id, raftAddr, appAddr)
	return err
}

func (c *RaftCoordinator) addNonvoterWithAddrIndex(ctx context.Context, id, raftAddr, appAddr string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !c.IsLeader() {
		return 0, cluster.ErrNotLeader
	}
	c.SetPeerAddr(id, appAddr)
	f := c.raft.AddNonvoter(raft.ServerID(id), raft.ServerAddress(raftAddr), 0, c.applyTimeout)
	if err := c.waitIndexFuture(ctx, f); err != nil {
		return 0, err
	}
	return f.Index(), nil
}

// ReplaceVoter safely replaces oldID with newID without ever increasing the
// voting quorum size (e.g. 3 -> 3+learner -> 2 -> 3, never an even 4-voter
// quorum):
//  1. Validate leader status, arguments, and current membership.
//  2. Add newID as a non-voting learner so it streams snapshot/log state.
//  3. Wait until newID has replicated through the committed target index.
//  4. Remove oldID first so quorum stays intact with the remaining live voters.
//  5. Promote newID to a voting member.
func (c *RaftCoordinator) ReplaceVoter(ctx context.Context, oldID, newID, newRaftAddr, newAppAddr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsLeader() {
		return cluster.ErrNotLeader
	}
	if oldID == "" || newID == "" || oldID == newID {
		return fmt.Errorf("raftcoord: invalid voter replacement %q -> %q", oldID, newID)
	}
	if newRaftAddr == "" {
		return fmt.Errorf("raftcoord: raft address is required for replacement voter %q", newID)
	}
	if oldID == c.cfg.ID {
		return fmt.Errorf("raftcoord: cannot replace active leader %q; transfer leadership first", oldID)
	}

	cfg, err := c.Configuration()
	if err != nil {
		return mapRaftErr(err)
	}
	var oldIsVoter bool
	for _, srv := range cfg.Servers {
		if srv.ID == raft.ServerID(oldID) && srv.Suffrage == raft.Voter {
			oldIsVoter = true
		}
		if srv.ID == raft.ServerID(newID) && srv.Suffrage == raft.Voter {
			return fmt.Errorf("raftcoord: server %q is already a voter", newID)
		}
	}
	if !oldIsVoter {
		return fmt.Errorf("raftcoord: voter %q not found in configuration", oldID)
	}

	// Reset any prior match progress for newID before adding it as a learner so
	// catch-up requires a fresh replication acknowledgement at or past addIdx.
	c.progress.resetPeer(raft.ServerID(newID))

	addIdx, err := c.addNonvoterWithAddrIndex(ctx, newID, newRaftAddr, newAppAddr)
	if err != nil {
		return err
	}
	targetIndex := max(addIdx, c.raft.CommitIndex())
	if err := c.waitLearnerCaughtUp(ctx, newID, targetIndex); err != nil {
		return err
	}
	c.notifyVoterReplaceStep("nonvoter_caught_up")

	// Remove the old voter BEFORE promoting the caught-up learner so voter
	// count transitions 3 -> 2 -> 3 and never creates an even 4-voter quorum.
	if err := c.RemoveServer(ctx, oldID); err != nil {
		return err
	}
	c.notifyVoterReplaceStep("old_removed")

	if err := c.AddVoterWithAddr(ctx, newID, newRaftAddr, newAppAddr); err != nil {
		return err
	}
	c.notifyVoterReplaceStep("new_promoted")
	return nil
}

func (c *RaftCoordinator) waitLearnerCaughtUp(ctx context.Context, id string, targetIndex uint64) error {
	peerID := raft.ServerID(id)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-c.stopCh:
			return cluster.ErrNotLeader
		default:
		}
		if !c.IsLeader() {
			return cluster.ErrNotLeader
		}

		matched, waitCh := c.progress.matchAndWaitCh(peerID)
		if matched >= targetIndex {
			if err := c.verifyLeader(ctx); err != nil {
				return err
			}
			cfg, err := c.Configuration()
			if err != nil {
				return mapRaftErr(err)
			}
			isNonvoter := false
			for _, srv := range cfg.Servers {
				if srv.ID == peerID && srv.Suffrage == raft.Nonvoter {
					isNonvoter = true
					break
				}
			}
			if !isNonvoter {
				return fmt.Errorf("raftcoord: learner %q is no longer a nonvoter in configuration", id)
			}
			return nil
		}

		tickCh := make(chan struct{})
		timer := c.clock.AfterFunc(learnerPollInterval, func() {
			close(tickCh)
		})
		select {
		case <-waitCh:
			timer.Stop()
		case <-tickCh:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-c.stopCh:
			timer.Stop()
			return cluster.ErrNotLeader
		}
	}
}

func (c *RaftCoordinator) notifyVoterReplaceStep(stage string) {
	if c.cfg.OnVoterReplaceStep == nil {
		return
	}
	if n, err := c.VoterCount(); err == nil {
		c.cfg.OnVoterReplaceStep(stage, n)
	}
}

// VoterCount returns the number of voting members in the latest Raft
// configuration.
func (c *RaftCoordinator) VoterCount() (int, error) {
	cfg, err := c.Configuration()
	if err != nil {
		return 0, err
	}
	voters := 0
	for _, srv := range cfg.Servers {
		if srv.Suffrage == raft.Voter {
			voters++
		}
	}
	return voters, nil
}

// AddVoter adds or promotes a member to a voting Raft peer.
func (c *RaftCoordinator) AddVoter(ctx context.Context, id, raftAddr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsLeader() {
		return cluster.ErrNotLeader
	}
	return c.waitIndexFuture(ctx, c.raft.AddVoter(raft.ServerID(id), raft.ServerAddress(raftAddr), 0, c.applyTimeout))
}

// AddVoterWithAddr registers the peer's application RPC address and adds or
// promotes it to a voting Raft peer.
func (c *RaftCoordinator) AddVoterWithAddr(ctx context.Context, id, raftAddr, appAddr string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsLeader() {
		return cluster.ErrNotLeader
	}
	c.SetPeerAddr(id, appAddr)
	return c.waitIndexFuture(ctx, c.raft.AddVoter(raft.ServerID(id), raft.ServerAddress(raftAddr), 0, c.applyTimeout))
}

// RemoveServer removes a member from the Raft configuration.
func (c *RaftCoordinator) RemoveServer(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsLeader() {
		return cluster.ErrNotLeader
	}
	return c.waitIndexFuture(ctx, c.raft.RemoveServer(raft.ServerID(id), 0, c.applyTimeout))
}

// Snapshot triggers an immediate Raft snapshot of the current routing table.
func (c *RaftCoordinator) Snapshot() error {
	return c.raft.Snapshot().Error()
}

// Configuration returns the latest committed Raft cluster membership.
func (c *RaftCoordinator) Configuration() (raft.Configuration, error) {
	f := c.raft.GetConfiguration()
	if err := f.Error(); err != nil {
		return raft.Configuration{}, err
	}
	return f.Configuration(), nil
}

// Raft returns the underlying HashiCorp Raft instance for diagnostics and tests.
func (c *RaftCoordinator) Raft() *raft.Raft {
	return c.raft
}

func mapRaftErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, raft.ErrNotLeader) ||
		errors.Is(err, raft.ErrLeadershipLost) ||
		errors.Is(err, raft.ErrLeadershipTransferInProgress) ||
		errors.Is(err, raft.ErrRaftShutdown) {
		return cluster.ErrNotLeader
	}
	return err
}

func (c *RaftCoordinator) barrierLeader(ctx context.Context) error {
	c.barrierMu.Lock()
	var f *barrierFlight
	if c.barrierRunning == nil {
		f = &barrierFlight{done: make(chan struct{})}
		c.barrierRunning = f
		go c.runBarrierFlight(f)
	} else {
		if c.barrierNext == nil {
			c.barrierNext = &barrierFlight{done: make(chan struct{})}
		}
		f = c.barrierNext
	}
	c.barrierMu.Unlock()

	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopCh:
		return cluster.ErrNotLeader
	}
}

func (c *RaftCoordinator) runBarrierFlight(f *barrierFlight) {
	for {
		var err error
		select {
		case <-c.stopCh:
			err = cluster.ErrNotLeader
		default:
			err = mapRaftErr(c.raft.Barrier(c.applyTimeout).Error())
		}
		f.err = err
		close(f.done)

		c.barrierMu.Lock()
		next := c.barrierNext
		c.barrierNext = nil
		if next == nil {
			c.barrierRunning = nil
			c.barrierMu.Unlock()
			return
		}
		c.barrierRunning = next
		c.barrierMu.Unlock()
		f = next
	}
}

func (c *RaftCoordinator) verifyLeader(ctx context.Context) error {
	f := c.raft.VerifyLeader()
	done := make(chan error, 1)
	go func() {
		done <- f.Error()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopCh:
		return cluster.ErrNotLeader
	case err := <-done:
		return mapRaftErr(err)
	}
}

func (c *RaftCoordinator) waitIndexFuture(ctx context.Context, f raft.IndexFuture) error {
	done := make(chan error, 1)
	go func() {
		done <- f.Error()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopCh:
		return cluster.ErrNotLeader
	case err := <-done:
		return mapRaftErr(err)
	}
}

// Close shuts down the leadership watcher, Raft instance, and backing stores.
func (c *RaftCoordinator) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.changed)
	c.mu.Unlock()

	close(c.stopCh)
	<-c.doneCh

	if c.observer != nil {
		c.raft.DeregisterObserver(c.observer)
	}
	c.onLoseLeadership()

	var firstErr error
	if err := c.raft.Shutdown().Error(); err != nil && firstErr == nil {
		firstErr = err
	}
	if c.boltStore != nil {
		if err := c.boltStore.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if c.ownedTrans != nil {
		if cl, ok := c.ownedTrans.(raft.WithClose); ok {
			if err := cl.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
