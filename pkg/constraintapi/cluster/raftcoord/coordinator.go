// Package raftcoord is the Raft backed cluster.Coordinator.  Raft stores only
// the shard table.  no capacity request goes through it.
package raftcoord

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/storemetrics"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// applyTimeout is the longest the leader waits for Raft on a forwarded
// request.
const applyTimeout = 10 * time.Second

// defaultReplaceAfter is Config.ReplaceAfter when it is zero.
const defaultReplaceAfter = 10 * time.Second

// defaultBalanceCooldown is Config.BalanceCooldown when it is zero.  Waiting
// 15 s at 100% in-sync between waves keeps rolling deploys uninterrupted
// (exceeding K8s minReadySeconds) and prevents deposed primaries from failing
// consecutive readiness probes while rejoining InSync.
const defaultBalanceCooldown = 15 * time.Second

// defaultBalanceMaxMoves caps how many shards one PlanBalance wave moves.
// Keeping waves small (4 shards from a single source node) bounds concurrent
// Freeze/Export state transfers while converging a skewed cluster smoothly.
const defaultBalanceMaxMoves = 4

// Peer is one member of the Raft membership a cluster starts with.
type Peer struct {
	// ID is the node's name in the shard table.
	ID string
	// RaftAddr is where the node's Raft transport listens.
	RaftAddr string
	// Addr is where the node's cluster transport listens.
	Addr string
	// Voter is false for a node that gets the table and has no vote.
	Voter bool
}

// Config is what New needs to run one node.
type Config struct {
	ID string
	// Addr is this node's cluster transport address.
	Addr string
	// Peers is every member the cluster starts with, this node included.
	// the first start bootstraps Raft from it.  a node with Join set lists
	// only itself.
	Peers []Peer
	// Join is the cluster transport addresses of some members of a cluster
	// that runs.  a node with an empty store then does not bootstrap.  it
	// asks these members to add it to Raft with no vote.  with
	// BootstrapExpect set they are the seeds of the discovery, and each
	// entry is a host and port that Resolve can turn into many addresses.
	Join []string
	// BootstrapExpect is the number of voters a new cluster starts with.  a
	// node with an empty store and this set does not bootstrap from Peers.
	// it asks the nodes at Join every heartbeat interval.  when one of them
	// is in a cluster, this node joins it with no vote.  when it sees this
	// many nodes with no cluster, the first of them by ID bootstrap Raft
	// with all of them as voters.  Peers then lists only this node.  zero
	// turns the discovery off.
	BootstrapExpect int
	// Resolve returns the cluster transport addresses of one Join entry.
	// the discovery calls it again in every round, so a DNS name that gets
	// new addresses is read again.  nil looks up the host in DNS and keeps
	// the port.
	Resolve func(ctx context.Context, seed string) ([]string, error)
	// Shards and RF are the Init that the Raft leader proposes when the
	// table has no shards and at least max(RF, BootstrapExpect) registered
	// nodes are live.  every live registered node gets seats.  zero Shards
	// turns this off, and Init must then come from a caller.
	Shards int
	RF     int
	// ReplaceAfter is how long a node with seats sends no report before the
	// Raft leader gives its seats to a live registered node that has none.
	// the node must also be out of every in-sync set.  zero means 10 s.  a
	// new leader counts the time from when it became the leader.
	ReplaceAfter time.Duration
	// BalanceCooldown is how long the cluster must remain fully healthy and
	// in sync before the leader moves a batch of skewed primaries.  zero
	// means 15 s; negative disables automatic primary rebalancing.
	BalanceCooldown time.Duration
	// Protocols is the protocol versions this node speaks.  zero is
	// cluster.Protocols().  tests set it to run two releases in one process.
	Protocols cluster.ProtocolRange
	// MaxActiveProtocol is the highest protocol version that this node
	// activates as the Raft leader.  zero means the newest version in
	// Protocols.  an operator sets it to the version of the previous release
	// during a deploy, so a rollback to that release stays possible.  it
	// never lowers the active version.
	MaxActiveProtocol int
	// DataDir gets the Raft log, the stable store and the snapshots.
	DataDir string
	// Transport dials the leader to forward a proposal or a report.
	Transport cluster.Transport
	// Mux gets the handlers for forwarded requests.  the caller passes its
	// Accept to Transport.Listen at Addr.
	Mux *cluster.Mux
	// HeartbeatInterval is how often nodes report.  the controller runs
	// every half of it.
	HeartbeatInterval time.Duration
	// HeartbeatTimeout is the age of a node's last report at which the
	// controller treats the node as dead.
	HeartbeatTimeout time.Duration
	// Logger receives HashiCorp Raft diagnostic logs (elections, snapshots,
	// transport errors, recovery).  nil discards Raft logs.
	Logger logger.Logger
	// LogLevel sets HashiCorp Raft's log level when Logger is non-nil
	// ("TRACE", "DEBUG", "INFO", "WARN", "ERROR").  empty defaults to "INFO".
	LogLevel string

	// RaftServerTLS, when non-nil, wraps accepted Raft TCP connections with
	// TLS (enforcing TLS 1.3 minimum if MinVersion is zero).
	RaftServerTLS *tls.Config
	// RaftClientTLS, when non-nil, dials Raft peers over TLS (enforcing
	// TLS 1.3 minimum if MinVersion is zero).
	RaftClientTLS *tls.Config
	// LoopbackOnly restricts RaftAddr listening and peer dialing to loopback
	// addresses and rejects non-loopback remote peers.
	LoopbackOnly bool
	// RaftPassword is sent on each Raft connection that this node dials, and
	// the Raft listener refuses a connection without it or an accepted
	// password.  without it any host that reaches RaftAddr can send Raft RPCs
	// and change the table.
	RaftPassword string
	// RaftAcceptedPasswords are more passwords that the Raft listener
	// accepts while the cluster changes its password.
	RaftAcceptedPasswords []string

	// RaftTransport replaces the TCP transport.  tests use it.
	RaftTransport raft.Transport
	// InMemory keeps the Raft log, the stable store and the snapshots in
	// process memory.  tests use it.  DataDir is not read.
	InMemory bool

	// tune changes the Raft config before the start.  tests use it to
	// shorten the Raft timeouts.
	tune func(*raft.Config)
	// newRaftTransport makes the Raft transport that Recover starts Raft
	// with.  Raft closes its transport when it stops, so Recover needs a
	// new one.  nil makes a TCP transport at this node's Raft address.
	newRaftTransport func() (raft.Transport, error)
	// beforeRecoverCommand runs in Recover after the Raft restart and before
	// the Recover command.  an error from it stops Recover there.  tests use
	// it to fail a recovery after Raft changed.
	beforeRecoverCommand func() error
}

// Coordinator is one node's handle to the shard table in Raft.
type Coordinator struct {
	cfg Config
	// addrs is the cluster transport address of every peer by Raft ID.  a
	// node that joined later is not in it.  the table has its address.  the
	// discovery writes it, so it is read with mu.
	addrs map[raft.ServerID]string
	// raftAddr is this node's Raft address.
	raftAddr string
	// current is the Raft instance.  Recover stops it and starts a new one
	// on the same stores.
	current atomic.Pointer[raft.Raft]
	// raftMu makes Recover and Close run one at a time.  without it these
	// events can occur.
	//  1. Recover stops the old Raft.
	//  2. Close stops the old Raft again and returns.
	//  3. Recover starts a new Raft, which keeps the Raft port open after
	//     Close.
	raftMu sync.Mutex
	// conf and the stores are what Recover starts Raft with again.
	conf   *raft.Config
	logs   raft.LogStore
	stable raft.StableStore
	snaps  raft.SnapshotStore
	// store is nil when the Raft log is in memory.
	store *raftboltdb.BoltStore
	// ctx ends at Close.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu sync.Mutex
	// table is replaced, never changed, so a caller of Table can read its
	// copy with no lock.
	table   *cluster.Table
	changed chan struct{}
	// leader is the last value from Raft's leadership channel.
	leader bool
	// reports is emptied on every leadership change of this node.
	reports map[string]report
	// registered is when this node applied the last RegisterNode of each
	// node in the table.  lsn is always nil.
	registered map[string]report
	// graceUntil is when the controller starts to plan after this node
	// became the Raft leader.
	graceUntil time.Time
	// leaderSince is when this node became the Raft leader.  a node that
	// sent this leader no report is dead from this time.
	leaderSince time.Time
	// allInSyncSince is when the table last entered a fully live, fully
	// in-sync state on this leader (or zero if not currently healthy).
	allInSyncSince time.Time
	// fresh is the sorted IDs of the nodes with no cluster that the last
	// discovery round saw, this node included.  a DiscoverReply carries it.
	fresh []string
	// fencing is the attempt ID of the recovery that sends RetireRequests
	// now, or "" when none does.  a node that gets a RetireRequest asks
	// this node with a RetireCheck and stops only when the IDs match.
	fencing string

	metrics coordMetrics

	// failed is closed when the coordinator stops because it cannot read a
	// Raft log entry, a snapshot or the active protocol version.  failErr is
	// set before the close.
	failed   chan struct{}
	failOnce sync.Once
	failErr  error

	// holdMembership stops reconcile on this node.  tests set it to stop a
	// leader between the table command and the Raft change.
	holdMembership atomic.Bool
}

type report struct {
	at     time.Time
	bootID string
	lsn    map[int]uint64
}

// New starts Raft for one node and its controller loop.  a node with an
// empty store bootstraps the cluster from cfg.Peers.  every node can do this
// because all of them write the same membership.  a node with cfg.Join does
// not bootstrap.  it asks a member to add it.
func New(cfg Config) (*Coordinator, error) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Coordinator{
		cfg:     cfg,
		addrs:   map[raft.ServerID]string{},
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		table:   &cluster.Table{},
		changed: make(chan struct{}),
		reports: map[string]report{},
		failed:  make(chan struct{}),
	}
	if c.cfg.Protocols == (cluster.ProtocolRange{}) {
		c.cfg.Protocols = cluster.Protocols()
	}
	trans := cfg.RaftTransport
	fail := func(err error) (*Coordinator, error) {
		cancel()
		if c.store != nil {
			_ = c.store.Close()
		}
		if t, ok := trans.(raft.WithClose); ok && cfg.RaftTransport == nil {
			_ = t.Close()
		}
		return nil, fmt.Errorf("raftcoord: %w", err)
	}

	var self *Peer
	var servers []raft.Server
	for i, p := range cfg.Peers {
		if p.ID == cfg.ID {
			self = &cfg.Peers[i]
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
		c.addrs[raft.ServerID(p.ID)] = p.Addr
	}
	if self == nil {
		return fail(fmt.Errorf("node %q is not in the peer list", cfg.ID))
	}
	c.raftAddr = self.RaftAddr

	logOut := io.Discard
	logLevel := "OFF"
	if cfg.Logger != nil {
		logOut = raftLogWriter{logr: cfg.Logger}
		logLevel = cmp.Or(cfg.LogLevel, "INFO")
	}

	conf := raft.DefaultConfig()
	conf.LocalID = raft.ServerID(cfg.ID)
	conf.LogOutput = logOut
	conf.LogLevel = logLevel
	if cfg.tune != nil {
		cfg.tune(conf)
	}

	var logs raft.LogStore
	var stable raft.StableStore
	var snaps raft.SnapshotStore
	if cfg.InMemory {
		store := raft.NewInmemStore()
		logs, stable, snaps = store, store, raft.NewInmemSnapshotStore()
	} else {
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			return fail(err)
		}
		store, err := raftboltdb.NewBoltStore(filepath.Join(cfg.DataDir, "raft.db"))
		if err != nil {
			return fail(err)
		}
		c.store = store
		logs, stable = store, store
		if snaps, err = raft.NewFileSnapshotStore(cfg.DataDir, 2, logOut); err != nil {
			return fail(err)
		}
	}
	// retire writes this marker before it acknowledges.  without the check a
	// retired voter that restarts on its store can elect a leader of the old
	// membership with another retired voter.
	if by, err := stable.Get([]byte(retiredKey)); err == nil && len(by) > 0 {
		return fail(fmt.Errorf("node %q was retired by the recovery on node %q.  start it under a new name with an empty store", cfg.ID, by))
	}
	if trans == nil {
		var err error
		if trans, err = tcpTransport(self.RaftAddr, logOut, cfg); err != nil {
			return fail(err)
		}
	}

	existing, err := raft.HasExistingState(logs, stable, snaps)
	if err != nil {
		return fail(err)
	}
	discover := !existing && cfg.BootstrapExpect > 0
	join := !existing && !discover && len(cfg.Join) > 0
	if !existing && !join && !discover {
		membership := raft.Configuration{Servers: servers}
		if err := raft.BootstrapCluster(conf, logs, stable, snaps, trans, membership); err != nil {
			return fail(err)
		}
	}
	r, err := raft.NewRaft(conf, (*fsm)(c), logs, stable, snaps, trans)
	if err != nil {
		return fail(err)
	}
	c.current.Store(r)
	if c.Err() != nil {
		// failStop ran during raft.NewRaft (e.g. snapshot Restore or early
		// Apply) before c.current was published, so it could not shut down r.
		c.raftMu.Lock()
		_ = r.Shutdown().Error()
		c.raftMu.Unlock()
	}
	c.conf, c.logs, c.stable, c.snaps = conf, logs, stable, snaps
	c.metrics.applyDuration, _ = metrics.PrepareConstraintStoreRaftApplyDuration(ctx, metrics.HistogramOpt{
		PkgName: storemetrics.PkgName,
	})

	cfg.Mux.Handle(ProposeRequest{}, c.handlePropose)
	cfg.Mux.Handle(ReportRequest{}, c.handleReport)
	cfg.Mux.Handle(JoinRequest{}, c.handleJoin)
	cfg.Mux.Handle(ReplaceRequest{}, c.handleReplace)
	cfg.Mux.Handle(DiscoverRequest{}, c.handleDiscover)
	cfg.Mux.Handle(RetireRequest{}, c.handleRetire)
	cfg.Mux.Handle(RetireCheck{}, c.handleRetireCheck)
	if join {
		go c.join(self.RaftAddr)
	}
	if discover {
		go c.discover()
	}
	go c.control()
	return c, nil
}

// Close stops the controller loop and Raft.  Raft closes its transport.  the
// handlers stay on the Mux and answer that the node is unavailable.
func (c *Coordinator) Close() error {
	c.cancel()
	c.raftMu.Lock()
	r := c.raft()
	var transferDone chan struct{}
	if r != nil && c.Err() == nil && r.State() == raft.Leader && voterCount(r) >= 2 {
		transferDone = make(chan struct{})
		go func() {
			_ = r.LeadershipTransfer().Error()
			close(transferDone)
		}()
		timeout := 2 * time.Second
		if c.conf != nil && c.conf.ElectionTimeout > 0 && c.conf.ElectionTimeout*2 < timeout {
			timeout = c.conf.ElectionTimeout * 2
		}
		select {
		case <-transferDone:
		case <-time.After(timeout):
		}
	}
	var err error
	if r != nil {
		err = r.Shutdown().Error()
	}
	if transferDone != nil {
		<-transferDone
	}
	c.raftMu.Unlock()
	<-c.done
	if c.store != nil {
		err = errors.Join(err, c.store.Close())
	}
	return err
}

func voterCount(r *raft.Raft) int {
	f := r.GetConfiguration()
	if f.Error() != nil {
		return 0
	}
	n := 0
	for _, s := range f.Configuration().Servers {
		if s.Suffrage == raft.Voter {
			n++
		}
	}
	return n
}

// raft returns the Raft instance that runs now.
func (c *Coordinator) raft() *raft.Raft {
	return c.current.Load()
}

// raftLogWriter bridges HashiCorp Raft's hclog line output to logger.Logger.
type raftLogWriter struct {
	logr logger.Logger
}

func (w raftLogWriter) Write(p []byte) (int, error) {
	for line := range bytes.SplitSeq(p, []byte{'\n'}) {
		s := strings.TrimSpace(string(line))
		if s == "" {
			continue
		}
		switch {
		case strings.Contains(s, "[ERROR]"):
			w.logr.Error(stripRaftPrefix(s, "[ERROR]"))
		case strings.Contains(s, "[WARN]"):
			w.logr.Warn(stripRaftPrefix(s, "[WARN]"))
		case strings.Contains(s, "[DEBUG]") || strings.Contains(s, "[TRACE]"):
			w.logr.Debug(stripRaftPrefix(s, "[DEBUG]"))
		default:
			w.logr.Info(stripRaftPrefix(s, "[INFO]"))
		}
	}
	return len(p), nil
}

func stripRaftPrefix(line, tag string) string {
	if _, after, ok := strings.Cut(line, tag); ok {
		return strings.TrimSpace(after)
	}
	return line
}

// Table returns the newest applied table and a channel that is closed when a
// newer one is applied.  the caller must not change the table.
func (c *Coordinator) Table() (*cluster.Table, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.table, c.changed
}

// Propose applies one command through Raft.  a node that is not the leader
// forwards it to the leader.  after an error that wraps
// cluster.ErrUnavailable the command can still apply later.  it refuses a
// cluster.Recover, which only Recover applies.
func (c *Coordinator) Propose(ctx context.Context, cmd cluster.Command) error {
	switch cmd.(type) {
	case cluster.Recover, *cluster.Recover:
		return errRecoverProposal
	}
	var err error
	if c.raft().State() == raft.Leader {
		err = c.apply(ctx, cmd)
	} else {
		var data []byte
		if data, err = cluster.EncodeCommand(cmd); err == nil {
			err = c.forward(ctx, ProposeRequest{Command: data})
		}
	}
	c.metrics.events.Inc(evProposals, cluster.CommandKind(cmd), statusOf(err))
	return err
}

// Report records the report in the leader's memory.  a node that is not the
// leader forwards it to the leader.  Raft does not get it.  an error that
// wraps cluster.ErrRemoved means the table replaced the node.
func (c *Coordinator) Report(ctx context.Context, r cluster.Report) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.raft().State() == raft.Leader {
		return c.record(r)
	}
	return c.forward(ctx, ReportRequest{Report: r})
}

// apply appends one command to the Raft log and waits until the state
// machine has run it or ctx ends.  it works only on the leader.  it refuses
// a command that is newer than the active protocol version, because a node
// that speaks only that version stops when it reads the command.
func (c *Coordinator) apply(ctx context.Context, cmd cluster.Command) error {
	table, _ := c.Table()
	if err := table.CheckProtocol(cmd); err != nil {
		return err
	}
	data, err := cluster.EncodeCommand(cmd)
	if err != nil {
		return err
	}
	start := time.Now()
	err = c.applyOnce(ctx, data)
	if c.metrics.applyDuration != nil {
		c.metrics.applyDuration.RecordDuration(ctx, time.Since(start))
	}
	c.metrics.events.Inc(evApplies, statusOf(err), "")
	return err
}

// applyOnce is the body of apply.
func (c *Coordinator) applyOnce(ctx context.Context, data []byte) error {
	done := make(chan error, 1)
	go func() {
		f := c.raft().Apply(data, applyTimeout)
		if err := f.Error(); err != nil {
			done <- unavailable(err)
			return
		}
		err, _ := f.Response().(error)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return unavailable(ctx.Err())
	}
}

func unavailable(err error) error {
	return fmt.Errorf("%w: %w", cluster.ErrUnavailable, err)
}

func (c *Coordinator) record(r cluster.Report) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if by, ok := c.table.Removed[r.Node]; ok {
		return fmt.Errorf("%w by node %q", cluster.ErrRemoved, by)
	}
	// a report from a boot ID the table does not have comes from a process
	// that has not registered or that was replaced.  it must not keep the
	// node live.
	if info, ok := c.table.Nodes[r.Node]; !ok || info.BootID != r.BootID {
		return nil
	}
	c.reports[r.Node] = report{
		at:     time.Now(),
		bootID: r.BootID,
		lsn:    maps.Clone(r.LSN),
	}
	c.metrics.events.Inc(evReports, "", "")
	return nil
}

// control runs the controller every half heartbeat interval while this node
// is the Raft leader.
func (c *Coordinator) control() {
	defer close(c.done)
	tick := time.NewTicker(max(c.cfg.HeartbeatInterval/2, time.Microsecond))
	defer tick.Stop()
	metricsTick := time.NewTicker(metricsEvery)
	defer metricsTick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			c.flushMetrics(context.Background(), false)
			return
		case <-metricsTick.C:
			c.flushMetrics(c.ctx, true)
		// the channel is read again on every turn.  after Recover starts a
		// new Raft, the loop sees its channel after the next tick.
		case leader := <-c.raft().LeaderCh():
			c.setLeader(leader)
		case <-tick.C:
			// HashiCorp Raft's LeaderCh is 1-buffered and non-blocking, so a
			// rapid transition can drop the latest edge and leave c.leader
			// out of sync with Raft's actual state.
			actual := c.raft().State() == raft.Leader
			c.mu.Lock()
			currentLeader := c.leader
			c.mu.Unlock()
			if actual != currentLeader {
				c.setLeader(actual)
			}
			c.plan(time.Now())
			c.reconcile()
		}
	}
}

// setLeader records a Raft leadership transition.  a new leader has no
// reports, so it waits one heartbeat timeout before acting so that every live
// node has time to report.
func (c *Coordinator) setLeader(leader bool) {
	kind := "lost"
	if leader {
		kind = "gained"
	}
	c.metrics.events.Inc(evLeaderChanges, kind, "")
	c.mu.Lock()
	c.leader = leader
	c.reports = map[string]report{}
	c.leaderSince = time.Now()
	c.graceUntil = c.leaderSince.Add(c.cfg.HeartbeatTimeout)
	c.allInSyncSince = time.Time{}
	c.mu.Unlock()
}

// plan runs the controller once.  before Init it only proposes Init.
func (c *Coordinator) plan(now time.Time) {
	var servers []raft.Server
	if f := c.raft().GetConfiguration(); f.Error() == nil {
		servers = f.Configuration().Servers
	}
	c.mu.Lock()
	if !c.leader || now.Before(c.graceUntil) {
		c.mu.Unlock()
		return
	}
	table := c.table
	live := c.liveAt(table, now)
	lastLSN := func(node string, shard int) uint64 {
		return c.reports[node].lsn[shard]
	}
	var cmds []cluster.Command
	if len(table.Shards) == 0 {
		if init, ok := c.planInit(table, live); ok {
			cmds = append(cmds, init)
		}
	} else {
		cmds = cluster.Plan(table, live, lastLSN)
		for _, cmd := range c.planReplace(table, live, now, servers) {
			cmds = append(cmds, cmd)
		}
		if len(cmds) == 0 && c.cfg.BalanceCooldown >= 0 {
			if allHealthyInSync(table, live) {
				if c.allInSyncSince.IsZero() {
					c.allInSyncSince = now
				}
				cooldown := cmp.Or(c.cfg.BalanceCooldown, defaultBalanceCooldown)
				if now.Sub(c.allInSyncSince) >= cooldown {
					if bal := cluster.PlanBalance(table, live, defaultBalanceMaxMoves); len(bal) > 0 {
						cmds = append(cmds, bal...)
						c.allInSyncSince = time.Time{}
					}
				}
			} else {
				c.allInSyncSince = time.Time{}
			}
		} else {
			c.allInSyncSince = time.Time{}
		}
	}
	if cmd, ok := cluster.PlanProtocol(table, c.protocolLimit()); ok {
		cmds = append(cmds, cmd)
	}
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(c.ctx, c.cfg.HeartbeatTimeout)
	defer cancel()
	for _, cmd := range cmds {
		err := c.apply(ctx, cmd)
		c.metrics.events.Inc(evControllerCommands, cluster.CommandKind(cmd), statusOf(err))
	}
}

// allHealthyInSync reports whether every shard has a live primary, every
// seated replica is live, and every shard is fully in sync.
func allHealthyInSync(table *cluster.Table, live func(string) bool) bool {
	if len(table.Shards) == 0 {
		return false
	}
	for i := range table.Shards {
		row := &table.Shards[i]
		if row.Primary == "" || !live(row.Primary) || len(row.InSync) < len(row.Replicas) {
			return false
		}
		for _, n := range row.Replicas {
			if !live(n) {
				return false
			}
		}
	}
	return true
}

// protocolLimit is the highest protocol version this node activates as the
// Raft leader.
func (c *Coordinator) protocolLimit() int {
	limit := c.cfg.Protocols.High()
	if c.cfg.MaxActiveProtocol > 0 {
		limit = min(limit, c.cfg.MaxActiveProtocol)
	}
	return limit
}

// Failed returns a channel that is closed when the coordinator stops because
// it cannot read a Raft log entry, a snapshot or the active protocol
// version.  its table does not change after that, and Raft shuts down.
func (c *Coordinator) Failed() <-chan struct{} {
	return c.failed
}

// Err returns why the coordinator stopped, or nil while Failed is open.
func (c *Coordinator) Err() error {
	select {
	case <-c.failed:
		return c.failErr
	default:
		return nil
	}
}

// failStop stops the coordinator.  without the stop this node keeps a table
// that differs from the table of every other node, and serves it.  Raft's
// state machine goroutine calls it, and Raft waits for that goroutine when
// it shuts down, so the shutdown runs on a new goroutine.
func (c *Coordinator) failStop(reason string, err error) {
	c.failOnce.Do(func() {
		c.failErr = err
		c.metrics.events.Inc(evFailStops, reason, "")
		if c.failed != nil {
			close(c.failed)
		}
		if c.raft() != nil {
			go func() {
				c.raftMu.Lock()
				defer c.raftMu.Unlock()
				if r := c.raft(); r != nil {
					_ = r.Shutdown().Error()
				}
			}()
		}
	})
}

// liveAt returns whether a node is live at now.  a node is live while its
// last report is younger than the heartbeat timeout and has the boot ID in
// the table.  the caller has the mutex while it calls the result.
func (c *Coordinator) liveAt(table *cluster.Table, now time.Time) func(string) bool {
	return func(node string) bool {
		r, ok := c.reports[node]
		return ok && r.bootID == table.Nodes[node].BootID && now.Sub(r.at) <= c.cfg.HeartbeatTimeout
	}
}

// planInit returns the Init from Config.Shards and Config.RF when enough
// registered nodes are live.  the caller has the mutex.
func (c *Coordinator) planInit(table *cluster.Table, live func(string) bool) (cluster.Init, bool) {
	if c.cfg.Shards < 1 || c.cfg.RF < 1 {
		return cluster.Init{}, false
	}
	var nodes []string
	for id := range table.Nodes {
		if live(id) {
			nodes = append(nodes, id)
		}
	}
	if len(nodes) < max(c.cfg.RF, c.cfg.BootstrapExpect) {
		return cluster.Init{}, false
	}
	slices.Sort(nodes)
	return cluster.Init{
		Shards: c.cfg.Shards,
		RF:     c.cfg.RF,
		Nodes:  nodes,
	}, true
}

// planReplace returns a ReplaceNode for each dead node that a spare in Raft
// can take.  the new node gets a vote when the old one had a vote, or when
// Raft has fewer voters than the target.  the caller has the mutex.
func (c *Coordinator) planReplace(table *cluster.Table, live func(string) bool, now time.Time, servers []raft.Server) []cluster.ReplaceNode {
	inRaft := map[string]bool{}
	voter := map[string]bool{}
	missing := c.targetVoters()
	for _, s := range servers {
		inRaft[string(s.ID)] = true
		if s.Suffrage == raft.Voter {
			voter[string(s.ID)] = true
			missing--
		}
	}
	// a spare must be in Raft.  without that the leader cannot give it a
	// vote, and ReplaceNode refuses it.  keep seated nodes on live alone so
	// Raft membership cannot make a live seated node look dead.
	seated := map[string]bool{}
	for _, row := range table.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
	}
	eligible := func(node string) bool {
		return live(node) && (seated[node] || inRaft[node])
	}
	deadFor := func(node string) time.Duration {
		since := c.leaderSince
		if r, ok := c.reports[node]; ok && r.bootID == table.Nodes[node].BootID {
			since = r.at
		}
		// a node with no seat is dead from its registration at the
		// earliest.  without this the controller removes a new spare
		// before its first report arrives.
		if r, ok := c.registered[node]; ok && !seated[node] && r.bootID == table.Nodes[node].BootID && r.at.After(since) {
			since = r.at
		}
		return now.Sub(since)
	}
	cmds := cluster.PlanReplace(table, eligible, deadFor, cmp.Or(c.cfg.ReplaceAfter, defaultReplaceAfter))
	// a live node that has not joined Raft yet is not eligible, but it is
	// not dead.  the removal of this node's own entry makes the next
	// reconcile remove the leader from Raft.
	cmds = slices.DeleteFunc(cmds, func(cmd cluster.ReplaceNode) bool {
		return !seated[cmd.Old] && (cmd.Old == c.cfg.ID || live(cmd.Old))
	})
	for i := range cmds {
		switch {
		case voter[cmds[i].Old]:
			cmds[i].Voter = true
		// a node with no seat gives up no seats, so it does not fill the
		// voter target.
		case missing > 0 && seated[cmds[i].Old]:
			cmds[i].Voter = true
			missing--
		}
	}
	return cmds
}

// targetVoters is the number of voters that reconcile keeps in Raft.  it is
// BootstrapExpect, or the number of voters in Config.Peers when that is zero.
func (c *Coordinator) targetVoters() int {
	if c.cfg.BootstrapExpect > 0 {
		return c.cfg.BootstrapExpect
	}
	n := 0
	for _, p := range c.cfg.Peers {
		if p.Voter {
			n++
		}
	}
	return n
}

// Member is one server of the Raft membership.
type Member struct {
	ID    string
	Voter bool
}

// Members returns the Raft membership this node has.
func (c *Coordinator) Members() ([]Member, error) {
	f := c.raft().GetConfiguration()
	if err := f.Error(); err != nil {
		return nil, unavailable(err)
	}
	var out []Member
	for _, s := range f.Configuration().Servers {
		out = append(out, Member{
			ID:    string(s.ID),
			Voter: s.Suffrage == raft.Voter,
		})
	}
	return out, nil
}

// Leader returns the Raft ID of the leader that this node knows, or "" when
// it knows none.
func (c *Coordinator) Leader() string {
	_, id := c.raft().LeaderWithID()
	return string(id)
}

// ReplaceNode gives the seats of the node old to the node by, which must
// have joined and registered.  old must be out of every in-sync set.  the
// table records the change in one command.  the Raft leader then removes old
// from Raft, and when old had a vote it gives by a vote.  a call that is
// repeated after any error is safe.
func (c *Coordinator) ReplaceNode(ctx context.Context, old, by string) error {
	if c.raft().State() != raft.Leader {
		return c.forward(ctx, ReplaceRequest{
			Old: old,
			New: by,
		})
	}
	f := c.raft().GetConfiguration()
	if err := f.Error(); err != nil {
		return unavailable(err)
	}
	voter, joined := false, false
	for _, s := range f.Configuration().Servers {
		switch string(s.ID) {
		case old:
			voter = s.Suffrage == raft.Voter
		case by:
			joined = true
		}
	}
	if !joined {
		return fmt.Errorf("%w: node %q has not joined Raft", cluster.ErrRejected, by)
	}
	return c.apply(ctx, cluster.ReplaceNode{
		Old:   old,
		New:   by,
		Voter: voter,
	})
}

// reconcile makes the Raft membership follow the table, one change per
// call.  it removes a server the table has replaced.  after that it gives a
// vote to a server that the table says must have one.  the order matters.
// a vote for the new server while the dead one still has its vote makes
// four voters with two of them not proven, and the loss of one more stops
// Raft.  last, while Raft has fewer voters than the target, it gives a vote
// to a live server that has a seat.  every Raft leader runs this, so a
// change that one leader started is finished by the next.
func (c *Coordinator) reconcile() {
	c.mu.Lock()
	leader, table := c.leader, c.table
	c.mu.Unlock()
	if !leader || c.holdMembership.Load() {
		return
	}
	f := c.raft().GetConfiguration()
	if f.Error() != nil {
		return
	}
	servers := f.Configuration().Servers
	for _, s := range servers {
		if _, ok := table.Removed[string(s.ID)]; ok {
			err := c.raft().RemoveServer(s.ID, 0, applyTimeout).Error()
			c.metrics.events.Inc(evMembership, "remove", resultOf(err))
			return
		}
	}
	for _, s := range servers {
		if s.Suffrage != raft.Voter && table.Nodes[string(s.ID)].Voter {
			err := c.raft().AddVoter(s.ID, s.Address, 0, applyTimeout).Error()
			c.metrics.events.Inc(evMembership, "add_voter", resultOf(err))
			return
		}
	}

	seated := map[string]bool{}
	for _, row := range table.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
	}
	voters := 0
	var next *raft.Server
	c.mu.Lock()
	live := c.liveAt(table, time.Now())
	for i, s := range servers {
		switch {
		case s.Suffrage == raft.Voter:
			voters++
		case seated[string(s.ID)] && live(string(s.ID)) && (next == nil || s.ID < next.ID):
			next = &servers[i]
		}
	}
	c.mu.Unlock()
	if next != nil && voters < c.targetVoters() {
		err := c.raft().AddVoter(next.ID, next.Address, 0, applyTimeout).Error()
		c.metrics.events.Inc(evMembership, "add_voter", resultOf(err))
	}
}

// join asks the members in cfg.Join to add this node to Raft until one of
// them does or the table has replaced this node.
func (c *Coordinator) join(raftAddr string) {
	req := JoinRequest{
		ID:       c.cfg.ID,
		RaftAddr: raftAddr,
		Relay:    true,
	}
	for {
		for _, addr := range c.cfg.Join {
			ctx, cancel := context.WithTimeout(c.ctx, applyTimeout)
			err := c.send(ctx, addr, req)
			cancel()
			if err == nil || errors.Is(err, cluster.ErrRemoved) {
				c.metrics.events.Inc(evDiscovery, "joined", "")
				return
			}
		}
		c.metrics.events.Inc(evDiscovery, "waiting", "")
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(max(c.cfg.HeartbeatInterval, time.Millisecond)):
		}
	}
}

// addMember adds a node to Raft with no vote.  it works only on the leader.
func (c *Coordinator) addMember(id, raftAddr string) error {
	c.mu.Lock()
	by, removed := c.table.Removed[id]
	c.mu.Unlock()
	if removed {
		return fmt.Errorf("%w by node %q", cluster.ErrRemoved, by)
	}
	f := c.raft().GetConfiguration()
	if err := f.Error(); err != nil {
		return unavailable(err)
	}
	for _, s := range f.Configuration().Servers {
		// a voter with an empty store has lost the record of its votes, and
		// it can vote two times in one term.  it must come back under a new
		// name and replace the old one.
		if string(s.ID) == id && s.Suffrage == raft.Voter {
			return fmt.Errorf("%w: node %q is a voter and cannot join again", cluster.ErrRejected, id)
		}
	}
	now := time.Now()
	for _, s := range f.Configuration().Servers {
		// only one process can listen on a Raft address, so a pod that
		// restarts with the same IP needs the dead server removed before it
		// can join.  never evict the leader itself or a server that is still
		// live (or while this leader is still in its grace period).
		if string(s.Address) == raftAddr && string(s.ID) != id {
			if string(s.ID) == c.cfg.ID {
				return fmt.Errorf("%w: Raft address %q is in use by node %q", cluster.ErrRejected, raftAddr, s.ID)
			}
			c.mu.Lock()
			_, oldRemoved := c.table.Removed[string(s.ID)]
			alive := !oldRemoved && (!c.leader || now.Before(c.graceUntil) || c.liveAt(c.table, now)(string(s.ID)))
			c.mu.Unlock()
			if alive {
				return fmt.Errorf("%w: Raft address %q is in use by live node %q", cluster.ErrRejected, raftAddr, s.ID)
			}
			err := c.raft().RemoveServer(s.ID, 0, applyTimeout).Error()
			c.metrics.events.Inc(evMembership, "remove_address_reuse", resultOf(err))
			if err != nil {
				return unavailable(err)
			}
		}
	}
	err := c.raft().AddNonvoter(raft.ServerID(id), raft.ServerAddress(raftAddr), 0, applyTimeout).Error()
	c.metrics.events.Inc(evMembership, "add_nonvoter", resultOf(err))
	if err != nil {
		return unavailable(err)
	}
	return nil
}
