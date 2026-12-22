// Package raftcoord implements a HashiCorp Raft backed cluster.Coordinator for
// the State Store control plane.
package raftcoord

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/logger"
)

const (
	defaultApplyTimeout = 10 * time.Second
	learnerPollInterval = 25 * time.Millisecond

	// storeGenerationKey is the key in the Raft stable store (raft.db) that
	// keeps the store generation.  New writes it once, when it creates a new
	// store.
	storeGenerationKey = "raftcoord_store_generation"
	// raftIDGenSep separates the node ID and the store generation in a Raft
	// server ID.
	raftIDGenSep = "@g"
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
	// RaftAdvertiseAddr is the routable Raft TCP address advertised to peers;
	// defaults to the bound RaftAddr when empty.
	RaftAdvertiseAddr string
	Peers             []Peer
	// NoBootstrap skips Raft bootstrap when starting a new node that will be
	// added to an existing cluster via AddNonvoter/AddVoter.
	NoBootstrap bool

	// Join lists seed addresses (static IP:port, DNS A/AAAA host:port, or DNS
	// SRV names) used for automatic cluster discovery and joining.
	Join []string
	// BootstrapExpect is the number of initial voting peers required before
	// unclustered peers discovered via Join bootstrap a new Raft cluster.
	// Zero disables automatic seed-based bootstrap (Join-only mode joins an
	// existing cluster without ever bootstrapping).
	BootstrapExpect int
	// Resolve optionally overrides seed resolution during discovery. When nil,
	// ResolveSeed is called with DNSResolver (or net.DefaultResolver).
	Resolve func(ctx context.Context, seed string) ([]string, error)
	// DNSResolver optionally overrides net.DefaultResolver for DNS A/AAAA and
	// SRV seed resolution.
	DNSResolver DNSResolver
	// DiscoveryClient exchanges discovery and join RPCs with seed peers. When
	// nil and Transport is set, an RPCTransport-backed client is used.
	DiscoveryClient DiscoveryClient
	// Transport optionally supplies a cluster.RPCTransport for peer discovery
	// and join RPCs when DiscoveryClient is nil.
	Transport cluster.RPCTransport
	// DiscoveryInterval controls how often unclustered nodes retry seed
	// discovery. Defaults to 250ms when zero.
	DiscoveryInterval time.Duration
	// DiscoveryTimeout bounds each discovery and join RPC round. Defaults to
	// min(2s, ApplyTimeout) when zero.
	DiscoveryTimeout time.Duration

	// DataDir contains the BoltDB log/stable store and file snapshots when
	// InMemory is false.
	DataDir  string
	InMemory bool

	// Clock supplies monotonic time for lease tracking and wall-clock time for
	// RaftLeaderNowMS. Defaults to sys.NewRealClock() when nil.
	Clock        sys.Clock
	LeaseTTL     time.Duration
	MaxDrift     time.Duration
	ApplyTimeout time.Duration

	// TLSConfig is a convenience fallback used for both RaftServerTLS and
	// RaftClientTLS when either side is nil.
	TLSConfig *tls.Config
	// RaftServerTLS, when non-nil, wraps accepted Raft TCP connections with
	// TLS (enforcing TLS 1.3 minimum when MinVersion is zero).
	RaftServerTLS *tls.Config
	// RaftClientTLS, when non-nil, dials Raft peers over TLS (enforcing
	// TLS 1.3 minimum when MinVersion is zero).
	RaftClientTLS *tls.Config
	// LoopbackOnly restricts RaftAddr listening and peer dialing to loopback
	// addresses and rejects non-loopback remote peers.
	LoopbackOnly bool
	// RaftHandshakeTimeout bounds server-side TLS handshakes on accepted Raft
	// connections. Defaults to 5 seconds when zero.
	RaftHandshakeTimeout time.Duration

	// Logger optionally receives HashiCorp Raft and TLS refusal logs. When
	// nil, Raft logs are discarded.
	Logger logger.Logger
	// LogLevel sets HashiCorp Raft's log level when Logger is non-nil
	// ("TRACE", "DEBUG", "INFO", "WARN", "ERROR"). Empty defaults to "INFO".
	LogLevel string
	// MetricsInterval controls how often coordinator metrics are flushed.
	// Defaults to 1 second when zero.
	MetricsInterval time.Duration

	// VoterReplaceAfter is how long a non-leader Raft voter must remain
	// continuously dead/unresponsive (or marked Drain/Removed in the routing
	// table) before the Raft leader automatically replaces it with a healthy,
	// caught-up non-voting peer. Defaults to 5 minutes when zero. Set to a
	// negative duration or set DisableAutoVoterReplace to opt out.
	VoterReplaceAfter time.Duration
	// VoterReplaceCheckInterval controls how often the Raft leader checks
	// voter liveness for automatic dead-voter replacement. Defaults to 5
	// seconds when zero.
	VoterReplaceCheckInterval time.Duration
	// VoterDeadAfter is how long without a heartbeat report before a non-leader
	// Raft voter counts as dead/unresponsive. Defaults to 10 seconds when zero.
	VoterDeadAfter time.Duration
	// DisableAutoVoterReplace disables leader-driven automatic dead-voter
	// replacement and 2-voter quorum recovery. False by default (enabled).
	DisableAutoVoterReplace bool

	// RaftTransport injects a custom Raft transport (e.g., InmemTransport for
	// multi-node tests). When nil, a TCP transport is bound to RaftAddr.
	RaftTransport raft.Transport
	// TuneRaft optionally adjusts HashiCorp Raft timeouts before startup.
	TuneRaft func(*raft.Config)
	// OnVoterReplaceStep optionally observes committed intermediate steps
	// during ReplaceVoter ("nonvoter_caught_up", "old_removed", "new_promoted")
	// along with the current voting quorum size.
	OnVoterReplaceStep func(stage string, voterCount int)
	// OnBeforeAddVoter runs after the leader term checks and just before each
	// AddVoter call to Raft, with the prevIndex that call uses.  this includes
	// the AddVoter of the leader itself that pins a configuration index.  it
	// is nil in production.  tests set it to change leadership or membership
	// between the decision and the Raft call.
	OnBeforeAddVoter func(id string, prevIndex uint64)
}

type barrierFlight struct {
	done chan struct{}
	err  error
}

// RaftCoordinator is a HashiCorp Raft backed implementation of
// cluster.Coordinator.
type RaftCoordinator struct {
	cfg Config
	// raftID is the Raft server ID of this process.  it is cfg.ID followed
	// by the store generation.
	raftID raft.ServerID
	// rejoinAfter is how long a process in discovery mode waits without
	// contact from a Raft leader before it checks that the cluster still has
	// it in its configuration.
	rejoinAfter time.Duration
	// bootstrapVoters names the node IDs that can bootstrap a cluster with
	// static Peers.  it is nil in Join mode, where any fresh node can.
	bootstrapVoters map[string]bool
	gate            *rpcGate
	clock           sys.Clock
	applyTimeout    time.Duration
	raftAddr        string
	logr            *slog.Logger
	discoveryClient DiscoveryClient
	leases          *cluster.CoordinatorLeaseBook
	raft            *raft.Raft
	boltStore       *raftboltdb.BoltStore
	ownedTrans      raft.Transport
	progress        *progressTracker

	ctx    context.Context
	cancel context.CancelFunc

	isLeader        atomic.Bool
	leaderTerm      atomic.Uint64
	leaderMu        sync.Mutex
	leaderSinceMono time.Duration
	observer        *raft.Observer
	stopCh          chan struct{}
	bgWG            sync.WaitGroup

	barrierMu      sync.Mutex
	barrierRunning *barrierFlight
	barrierNext    *barrierFlight

	discoverRoundMu     sync.Mutex
	discoverRoundFlight *discoverFlight
	discoverWarn        storemetrics.WarnLimiter

	autoReplaceMu   sync.Mutex
	autoReplace     autoVoterReplaceState
	autoReplaceWake chan struct{}

	// voterOpSem is a buffer-1 semaphore serializing multi-step Raft
	// membership mutations (ReplaceVoter, promoteCaughtUpNonvoter,
	// pruneRemovedNonvoters, addJoiningMember, and single-step membership
	// calls) while honoring context cancellation and coordinator shutdown.
	// Lock ordering: voterOpSem is always acquired at the outer boundary and
	// NEVER with mu locked, leaderMu, or autoReplaceMu.
	voterOpSem chan struct{}

	onBeforeFSMApply atomic.Pointer[func(*raft.Log)]

	metrics coordMetrics

	closeOnce sync.Once
	closeErr  error

	mu      sync.Mutex
	table   *cluster.Table
	addrs   map[raft.ServerID]string
	fresh   []string
	changed chan struct{}
	closed  bool

	// lastSeenMS maps a node ID to the leader wall clock when a leader last
	// saw the node live.  CmdMarkNodesSeen sets it about every 30s, and a new
	// leader reads it to know how long a member is dead.  a Raft snapshot
	// keeps it with the table.  mu guards it.
	lastSeenMS map[string]int64

	// missingSeeds lists the seeds that did not answer in the last
	// discovery round.  /ready shows them.  mu guards it.
	missingSeeds []string
}

// New starts a RaftCoordinator backed by HashiCorp Raft and begins tracking
// leadership transitions and monotonic leases.
func New(cfg Config) (*RaftCoordinator, error) {
	if cfg.ID == "" {
		return nil, fmt.Errorf("raftcoord: node ID is required")
	}
	if strings.Contains(cfg.ID, "@") {
		return nil, fmt.Errorf("raftcoord: node ID %q must not contain '@'", cfg.ID)
	}
	var (
		peerSeeds  []string
		peerVoters = map[string]bool{}
	)
	for _, p := range cfg.Peers {
		if strings.Contains(p.ID, "@") {
			return nil, fmt.Errorf("raftcoord: peer ID %q must not contain '@'", p.ID)
		}
		if p.Voter {
			peerVoters[p.ID] = true
		}
		if p.ID == cfg.ID {
			continue
		}
		if p.Addr == "" && len(cfg.Join) == 0 && cfg.BootstrapExpect == 0 && !cfg.NoBootstrap {
			return nil, fmt.Errorf("raftcoord: peer %q needs Addr, because static Peers find their cluster through it", p.ID)
		}
		peerSeeds = append(peerSeeds, p.Addr)
	}
	// each process gets a new Raft server ID when its store is empty, so a
	// process with static Peers learns the IDs of the other peers through
	// discovery.  it joins when a peer is in a cluster, and the voter Peers
	// bootstrap together only when none is.
	if len(peerSeeds) > 0 && cfg.BootstrapExpect > 0 && len(cfg.Join) == 0 {
		return nil, errors.New("raftcoord: static Peers cannot be combined with BootstrapExpect without Join")
	}
	var bootstrapVoters map[string]bool
	if len(peerSeeds) > 0 && len(cfg.Join) == 0 && cfg.BootstrapExpect == 0 && !cfg.NoBootstrap {
		cfg.Join = peerSeeds
		cfg.BootstrapExpect = len(peerVoters)
		bootstrapVoters = peerVoters
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	applyTimeout := cfg.ApplyTimeout
	if applyTimeout <= 0 {
		applyTimeout = defaultApplyTimeout
	}

	var logr *slog.Logger
	if cfg.Logger != nil {
		logr = cfg.Logger.SLog()
	}
	if logr == nil {
		logr = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := &RaftCoordinator{
		cfg:             cfg,
		clock:           clk,
		applyTimeout:    applyTimeout,
		logr:            logr,
		leases:          cluster.NewCoordinatorLeaseBook(cfg.LeaseTTL, cfg.MaxDrift),
		ctx:             ctx,
		cancel:          cancel,
		bootstrapVoters: bootstrapVoters,
		stopCh:          make(chan struct{}),
		autoReplaceWake: make(chan struct{}, 1),
		voterOpSem:      make(chan struct{}, 1),
		gate:            &rpcGate{stop: make(chan struct{})},
		table:           cluster.NewTable(),
		lastSeenMS:      map[string]int64{},
		addrs:           map[raft.ServerID]string{},
		changed:         make(chan struct{}),
	}
	c.initAutoVoterReplace()
	// Start the lease book in non-leader mode until Raft elects this node and
	// finishes its leadership barrier.
	c.leases.OnLoseLeadership()
	if cfg.DiscoveryClient != nil {
		c.discoveryClient = cfg.DiscoveryClient
	} else if cfg.Transport != nil {
		c.discoveryClient = NewRPCDiscoveryClient(cfg.Transport)
	}

	raftAddr := cfg.RaftAddr
	for _, p := range cfg.Peers {
		if p.ID == cfg.ID && raftAddr == "" {
			raftAddr = p.RaftAddr
		}
		if p.Addr != "" {
			c.addrs[raft.ServerID(p.ID)] = p.Addr
		}
	}
	if cfg.Addr != "" {
		c.addrs[raft.ServerID(cfg.ID)] = cfg.Addr
	}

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
	if cfg.TuneRaft != nil {
		cfg.TuneRaft(conf)
	}
	// requestPreVote of hashicorp/raft refuses a candidate that is a nonvoter
	// in the configuration of the receiver, and the rpcGate cannot remove that
	// check.  with PreVote, a promoted server that has the committed promotion
	// entry never starts the election that it must win.  a follower still
	// refuses each vote while it has contact with a leader.
	conf.PreVoteDisabled = true
	// a follower that gets no heartbeat for HeartbeatTimeout starts an
	// election.  after two heartbeat timeouts and two elections, a live
	// cluster that has this server has sent it a heartbeat.
	c.rejoinAfter = 2 * (conf.HeartbeatTimeout + conf.ElectionTimeout)

	fail := func(err error) (*RaftCoordinator, error) {
		cancel()
		close(c.gate.stop)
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
		if err := sys.MkdirAllSynced(dataDirs, cfg.DataDir); err != nil {
			return fail(err)
		}
		store, err := raftboltdb.NewBoltStore(filepath.Join(cfg.DataDir, "raft.db"))
		if err != nil {
			return fail(err)
		}
		c.boltStore = store
		logs, stable = store, store
		snaps, err = raft.NewFileSnapshotStore(cfg.DataDir, 2, logOut)
		if err != nil {
			return fail(err)
		}
		// raft.db and the snapshots dir are entries in DataDir.  a power loss
		// can delete them until DataDir is synced, and the node then restarts
		// with no stored term or vote.
		if err := dataDirs.SyncDir(cfg.DataDir); err != nil {
			return fail(err)
		}
	}

	trans := cfg.RaftTransport
	if trans == nil {
		if raftAddr == "" {
			return fail(errors.New("RaftAddr or RaftTransport is required"))
		}
		var err error
		trans, err = tcpTransport(raftAddr, applyTimeout, logOut, cfg)
		if err != nil {
			return fail(err)
		}
		c.ownedTrans = trans
	}
	if local := string(trans.LocalAddr()); local != "" {
		c.raftAddr = local
	} else {
		c.raftAddr = cmp.Or(cfg.RaftAdvertiseAddr, raftAddr)
	}

	progress, raftTrans := wrapProgressTransport(trans, c.gate)
	progress.nowMono = clk.MonoNow
	c.progress = progress

	existing, err := raft.HasExistingState(logs, stable, snaps)
	if err != nil {
		return fail(err)
	}
	discoverMode := len(cfg.Join) > 0 || cfg.BootstrapExpect > 0
	if discoverMode && c.discoveryClient == nil {
		if bootstrapVoters != nil {
			return fail(errors.New("static Peers with other peers need Transport or DiscoveryClient"))
		}
		return fail(errors.New("discovery mode needs Transport or DiscoveryClient"))
	}
	c.raftID, err = storeRaftID(cfg.ID, stable, existing)
	if err != nil {
		return fail(err)
	}
	conf.LocalID = c.raftID
	// a process that discovers its cluster answers Raft RPCs only after it
	// joins.  with NoBootstrap, with Peers that name only this process or with
	// a store that has state, it answers once Raft is open unless its local
	// persisted configuration records a stale Raft address (e.g. pod IP
	// changed on restart); in that case the gate stays closed until the
	// cluster updates its address so it never acknowledges RPCs intended for a
	// previous occupant of a recycled IP.
	if !existing && !cfg.NoBootstrap && !discoverMode && len(cfg.Peers) > 0 {
		// Peers names only this process, because other peers start discovery.
		membership := raft.Configuration{}
		for _, p := range cfg.Peers {
			suffrage := raft.Nonvoter
			if p.Voter {
				suffrage = raft.Voter
			}
			membership.Servers = append(membership.Servers, raft.Server{
				Suffrage: suffrage,
				ID:       c.raftID,
				Address:  raft.ServerAddress(cmp.Or(c.raftAddr, p.RaftAddr)),
			})
		}
		if err := raft.BootstrapCluster(conf, logs, stable, snaps, raftTrans, membership); err != nil {
			return fail(err)
		}
	}

	r, err := raft.NewRaft(conf, (*fsm)(c), logs, stable, snaps, raftTrans)
	if err != nil {
		return fail(err)
	}
	c.raft = r
	c.gate.joined.Store((existing || !discoverMode) && !c.selfRaftAddrStale())
	isVoter := c.selfIsVoter
	c.gate.isVoter.Store(&isVoter)
	mayVote := c.selfMayVote
	c.gate.mayVote.Store(&mayVote)
	lastEntry := c.lastLogEntry
	c.gate.lastEntry.Store(&lastEntry)
	c.observer = raft.NewObserver(nil, false, c.onRaftObservation)
	c.raft.RegisterObserver(c.observer)
	c.bgWG.Add(2)
	go c.watchLeadership()
	go c.metricsLoop()
	if c.autoReplace.enabled {
		c.bgWG.Add(1)
		go c.voterAutoReplaceLoop()
	}
	if discoverMode {
		c.bgWG.Add(1)
		go c.discoverLoop()
	}
	return c, nil
}

// storeRaftID returns the Raft server ID of this process.  a new Raft store,
// on disk or in memory, gets a random generation in its ID.  so a process
// that restarts with an empty store never answers as the server that
// acknowledged the lost log.
func storeRaftID(nodeID string, stable raft.StableStore, existing bool) (raft.ServerID, error) {
	gen, err := stable.GetUint64([]byte(storeGenerationKey))
	if err != nil && !errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return "", fmt.Errorf("read store generation: %w", err)
	}
	if gen == 0 {
		if existing {
			return "", errors.New("the Raft store has state but no store generation")
		}
		for gen == 0 {
			gen = rand.Uint64()
		}
		if err := stable.SetUint64([]byte(storeGenerationKey), gen); err != nil {
			return "", fmt.Errorf("write store generation: %w", err)
		}
	}
	return raftServerID(nodeID, gen), nil
}

func raftServerID(nodeID string, gen uint64) raft.ServerID {
	return raft.ServerID(nodeID + raftIDGenSep + strconv.FormatUint(gen, 36))
}

// parseRaftServerID returns the node ID of a Raft server ID of the form
// <node>@g<gen>.  hasGen is true when the ID ends in a valid base-36 store
// generation.
func parseRaftServerID(id raft.ServerID) (nodeID string, hasGen bool) {
	s := string(id)
	i := strings.LastIndex(s, raftIDGenSep)
	if i <= 0 {
		return s, false
	}
	if _, err := strconv.ParseUint(s[i+len(raftIDGenSep):], 36, 64); err != nil {
		return s, false
	}
	return s[:i], true
}

// nodeIDOf returns the node ID of a Raft server ID.  the routing table, the
// heartbeat reports and the leases use node IDs.  the Raft configuration uses
// Raft server IDs.
func nodeIDOf(id raft.ServerID) string {
	nodeID, _ := parseRaftServerID(id)
	return nodeID
}

// RaftID returns the Raft server ID of this process.
func (c *RaftCoordinator) RaftID() string {
	return string(c.raftID)
}

// RaftAddr returns the advertised Raft TCP address of this coordinator.
func (c *RaftCoordinator) RaftAddr() string {
	return c.raftAddr
}

// selfIsVoter reports whether this server is a voter in its own latest Raft
// configuration.  GetConfiguration reads a copy that raft keeps for readers,
// so this call never waits for the raft main loop.
func (c *RaftCoordinator) selfIsVoter() bool {
	f := c.raft.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	for _, srv := range f.Configuration().Servers {
		if srv.ID == c.raftID {
			return srv.Suffrage == raft.Voter
		}
	}
	return false
}

// selfMayVote reports whether this server is in its own latest Raft
// configuration, as a voter or a nonvoter, and no other server of that
// configuration has the Raft address of this process.  a process on the Raft
// address of a removed or dead server gets the votes requested from that
// server, and it must not give them.
func (c *RaftCoordinator) selfMayVote() bool {
	f := c.raft.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	member := false
	for _, srv := range f.Configuration().Servers {
		if srv.ID == c.raftID {
			member = true
		} else if string(srv.Address) == c.raftAddr {
			return false
		}
	}
	return member
}

// lastLogEntry returns the index and term of the last entry of the Raft log
// of this server, or of its last snapshot when that is newer.  requestVote of
// hashicorp/raft compares the same two values with those of the candidate.
func (c *RaftCoordinator) lastLogEntry() (index, term uint64) {
	s := c.raft.Stats()
	logIndex, _ := strconv.ParseUint(s["last_log_index"], 10, 64)
	logTerm, _ := strconv.ParseUint(s["last_log_term"], 10, 64)
	snapIndex, _ := strconv.ParseUint(s["last_snapshot_index"], 10, 64)
	snapTerm, _ := strconv.ParseUint(s["last_snapshot_term"], 10, 64)
	if logIndex >= snapIndex {
		return logIndex, logTerm
	}
	return snapIndex, snapTerm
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
	for {
		if c.ctx.Err() != nil {
			return
		}
		term := c.raft.CurrentTerm()
		if term == 0 || c.raft.State() != raft.Leader {
			return
		}
		if c.leaderTerm.Load() == term && c.isLeader.Load() {
			return
		}

		// Ensure the local FSM has applied every committed log entry through
		// this term before advertising leadership or accepting reports.
		if err := c.barrierLeader(c.ctx); err != nil {
			if c.ctx.Err() != nil || c.raft.State() != raft.Leader {
				return
			}
			if c.raft.CurrentTerm() != term {
				continue
			}
			if errors.Is(err, cluster.ErrNotLeader) {
				return
			}
			select {
			case <-c.stopCh:
				return
			case <-c.ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}

		c.leaderMu.Lock()
		if c.ctx.Err() != nil || c.raft.State() != raft.Leader {
			c.leaderMu.Unlock()
			return
		}
		curTerm := c.raft.CurrentTerm()
		if curTerm != term {
			// Leadership flipped to a newer term while waiting on Barrier;
			// run a fresh barrier for the new term before advertising leader.
			c.leaderMu.Unlock()
			continue
		}
		if c.leaderTerm.Load() == term && c.isLeader.Load() {
			c.leaderMu.Unlock()
			return
		}

		nowMono := c.clock.MonoNow()
		c.leases.OnBecomeLeader(nowMono)

		// Re-check after initializing the grace window in case Raft stepped down
		// just before its observer acquired leaderMu.
		if c.raft.State() != raft.Leader || c.raft.CurrentTerm() != term {
			c.leaderTerm.Store(0)
			c.leaderSinceMono = 0
			c.isLeader.Store(false)
			c.leases.OnLoseLeadership()
			c.leaderMu.Unlock()
			return
		}

		c.leaderSinceMono = nowMono
		c.leaderTerm.Store(term)
		if !c.isLeader.Swap(true) {
			c.metrics.events.Inc(evLeaderChanges, "gained", "")
		}
		c.leaderMu.Unlock()
		return
	}
}

func (c *RaftCoordinator) onLoseLeadership() {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()

	wasLeader := c.isLeader.Swap(false)
	c.leaderTerm.Store(0)
	c.leaderSinceMono = 0
	c.leases.OnLoseLeadership()
	c.resetAutoVoterReplaceTracking()
	if wasLeader {
		c.metrics.events.Inc(evLeaderChanges, "lost", "")
	}
	if c.progress != nil {
		c.progress.clearMatched()
	}
}

func (c *RaftCoordinator) watchLeadership() {
	defer c.bgWG.Done()
	leaderCh := c.raft.LeaderCh()
	var (
		selfAddrTimer *time.Timer
		selfAddrCh    <-chan time.Time
	)
	stopSelfAddrTimer := func() {
		if selfAddrTimer != nil {
			selfAddrTimer.Stop()
			selfAddrTimer = nil
			selfAddrCh = nil
		}
	}
	defer stopSelfAddrTimer()

	scheduleSelfAddrRetry := func() {
		stopSelfAddrTimer()
		delay := c.cfg.DiscoveryInterval
		if delay <= 0 {
			delay = defaultDiscoveryInterval
		}
		selfAddrTimer = time.NewTimer(delay)
		selfAddrCh = selfAddrTimer.C
	}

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
			c.logr.Info("raftcoord: leadership state changed",
				"node_id", c.cfg.ID,
				"is_leader", isLeader,
				"term", c.raft.CurrentTerm(),
			)
			if isLeader {
				c.onBecomeLeader()
				if c.IsLeader() && c.selfRaftAddrStale() {
					if !c.tryUpdateSelfRaftAddr() && c.IsLeader() && c.selfRaftAddrStale() {
						scheduleSelfAddrRetry()
					}
				}
			} else {
				stopSelfAddrTimer()
				c.onLoseLeadership()
			}
		case <-selfAddrCh:
			stopSelfAddrTimer()
			if c.IsLeader() && c.selfRaftAddrStale() {
				if !c.tryUpdateSelfRaftAddr() && c.IsLeader() && c.selfRaftAddrStale() {
					scheduleSelfAddrRetry()
				}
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
		if !n.Removed && n.Addr != "" {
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

// GetAuthoritativeTable executes a coalesced Raft barrier and returns a
// linearizable committed routing table only if this node remains the active
// Raft leader for the same term. Non-leaders return cluster.ErrNotLeader.
func (c *RaftCoordinator) GetAuthoritativeTable(ctx context.Context) (*cluster.Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	term, ok := c.activeLeaderTerm()
	if !ok {
		return nil, cluster.ErrNotLeader
	}
	if err := c.barrierLeader(ctx); err != nil {
		return nil, err
	}
	c.leaderMu.Lock()
	if !c.isLeaderForTermLocked(term) {
		c.leaderMu.Unlock()
		return nil, cluster.ErrNotLeader
	}
	t := c.Table()
	c.leaderMu.Unlock()
	return t, nil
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
func (c *RaftCoordinator) Propose(ctx context.Context, cmd cluster.Command) (tbl *cluster.Table, err error) {
	term, ok := c.activeLeaderTerm()
	if !ok {
		kind := string(cmd.Type)
		if kind == "" {
			kind = "unknown"
		}
		c.metrics.events.Inc(evProposals, kind, proposeStatusOf(cluster.ErrNotLeader))
		return nil, cluster.ErrNotLeader
	}
	return c.ProposeForTerm(ctx, term, cmd)
}

// ProposeForTerm replicates cmd through Raft only if this node remains the
// active Raft leader for expectedTerm. This prevents decisions computed under
// one leadership term from committing after a rapid step-down and re-election.
func (c *RaftCoordinator) ProposeForTerm(ctx context.Context, expectedTerm uint64, cmd cluster.Command) (tbl *cluster.Table, err error) {
	defer func() {
		kind := string(cmd.Type)
		if kind == "" {
			kind = "unknown"
		}
		c.metrics.events.Inc(evProposals, kind, proposeStatusOf(err))
	}()

	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if !c.isLeaderForTerm(expectedTerm) {
		return nil, cluster.ErrNotLeader
	}
	if cmd.Type == cluster.CmdAddEpoch {
		// Always stamp the leader's wall clock before encoding so remote
		// callers cannot bypass the minimum epoch lead-time guard.
		cmd.LeaderNowMS = c.clock.NowMS()
	}
	if cmd.Type == cluster.CmdInit {
		cmd.TargetVoters = c.configTargetVoters()
	}
	cmd.ExpectedRaftTerm = expectedTerm
	data, err := cluster.EncodeCommand(cmd)
	if err != nil {
		return nil, err
	}
	if !c.isLeaderForTerm(expectedTerm) {
		return nil, cluster.ErrNotLeader
	}

	start := time.Now()
	future := c.raft.Apply(data, c.applyTimeout)
	done := make(chan error, 1)
	go func() {
		done <- future.Error()
	}()

	select {
	case <-ctx.Done():
		err = ctx.Err()
		c.metrics.recordApplyDuration(ctx, time.Since(start))
		c.metrics.events.Inc(evApplies, applyStatusOf(err), "")
		return nil, err
	case <-c.stopCh:
		err = cluster.ErrNotLeader
		c.metrics.recordApplyDuration(ctx, time.Since(start))
		c.metrics.events.Inc(evApplies, applyStatusOf(err), "")
		return nil, err
	case applyErr := <-done:
		c.metrics.recordApplyDuration(ctx, time.Since(start))
		if applyErr != nil {
			err = mapRaftErr(applyErr)
			c.metrics.events.Inc(evApplies, applyStatusOf(err), "")
			return nil, err
		}
		c.metrics.events.Inc(evApplies, "ok", "")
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
func (c *RaftCoordinator) Report(ctx context.Context, rep cluster.NodeReport) (reply cluster.ReportReply, err error) {
	defer func() {
		c.metrics.events.Inc(evReports, reportStatusOf(err), "")
	}()

	if err = ctx.Err(); err != nil {
		return cluster.ReportReply{}, err
	}
	// Sample leader monotonic clock BEFORE waiting on Raft so any barrier
	// latency strictly shortens remaining lease time rather than extending it.
	nowMono := c.clock.MonoNow()
	term, ok := c.activeLeaderTerm()
	if !ok {
		return cluster.ReportReply{}, cluster.ErrNotLeader
	}
	if err = c.barrierLeader(ctx); err != nil {
		return cluster.ReportReply{}, err
	}

	c.leaderMu.Lock()
	if !c.isLeaderForTermLocked(term) {
		c.leaderMu.Unlock()
		return cluster.ReportReply{}, cluster.ErrNotLeader
	}
	t := c.Table()
	_, leaseGranted, grantedShards := c.leases.RecordReport(t, rep, nowMono)
	var reports map[string]cluster.NodeReportState
	if leaseGranted && len(grantedShards) > 0 {
		reports = c.leases.LatestReports()
	}
	c.leaderMu.Unlock()

	leaseTTL := time.Duration(0)
	if leaseGranted {
		if t != nil && t.LeaseTTLMS > 0 {
			leaseTTL = t.LeaseTTL()
		} else {
			leaseTTL = c.leases.LeaseTTL()
		}
	}

	leaderNowMS := c.clock.NowMS()
	var emptyPeerShards map[uint32][]cluster.EmptyPeerShardInfo
	if len(reports) > 0 {
		emptyPeerShards = cluster.ComputeEmptyPeerShards(t, rep.NodeID, rep.BootID, nowMono, leaderNowMS, reports)
	}

	reply = cluster.ReportReply{
		TableVersion:    t.Version,
		RaftLeaderNowMS: leaderNowMS,
		LeaseTTL:        leaseTTL,
		LeaderID:        c.cfg.ID,
		GrantedShards:   grantedShards,
		EmptyPeerShards: emptyPeerShards,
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

func (c *RaftCoordinator) isLeaderForTerm(term uint64) bool {
	c.leaderMu.Lock()
	ok := c.isLeaderForTermLocked(term)
	c.leaderMu.Unlock()
	return ok
}

// LeaderSnapshot atomically captures the active Raft leader term, committed
// routing table, and lease-book snapshot under leaderMu. When this node is not
// the active leader, ok is false and snap.GraceUntil is math.MaxInt64.
func (c *RaftCoordinator) LeaderSnapshot() (uint64, *cluster.Table, cluster.LeaseBookSnapshot, bool) {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()
	term, ok := c.activeLeaderTerm()
	if !ok {
		return 0, nil, cluster.LeaseBookSnapshot{GraceUntil: math.MaxInt64}, false
	}
	snap := c.leases.Snapshot()
	if !snap.IsLeader {
		return 0, nil, snap, false
	}
	return term, c.Table(), snap, true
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
	c.addrs[raft.ServerID(nodeIDOf(raft.ServerID(nodeID)))] = appAddr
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
	addr := c.addrs[raft.ServerID(nodeIDOf(id))]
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

func (c *RaftCoordinator) acquireVoterOp(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.stopCh:
		return cluster.ErrNotLeader
	default:
	}
	select {
	case c.voterOpSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopCh:
		return cluster.ErrNotLeader
	}
}

func (c *RaftCoordinator) releaseVoterOp() {
	<-c.voterOpSem
}

// pinConfigIndexLocked commits an idempotent AddVoter for this leader to obtain
// a fresh non-zero Raft configuration index suitable for prevIndex CAS on the
// next membership change, and returns the configuration observed afterward.
func (c *RaftCoordinator) pinConfigIndexLocked(ctx context.Context, term uint64) (uint64, raft.Configuration, error) {
	if err := ctx.Err(); err != nil {
		return 0, raft.Configuration{}, err
	}
	if !c.isLeaderForTerm(term) {
		return 0, raft.Configuration{}, cluster.ErrNotLeader
	}
	cfg, err := c.Configuration()
	if err != nil {
		return 0, raft.Configuration{}, mapRaftErr(err)
	}
	var selfAddr raft.ServerAddress
	for _, srv := range cfg.Servers {
		if srv.ID == c.raftID && srv.Suffrage == raft.Voter {
			selfAddr = srv.Address
			break
		}
	}
	if selfAddr == "" {
		return 0, raft.Configuration{}, cluster.ErrNotLeader
	}
	if c.cfg.OnBeforeAddVoter != nil {
		c.cfg.OnBeforeAddVoter(string(c.raftID), 0)
	}
	// this call has no earlier index to pass, so prevIndex is 0.  the entry
	// adds and removes no server while this leader is a voter at selfAddr.
	f := c.raft.AddVoter(c.raftID, selfAddr, 0, c.applyTimeout)
	if err := c.waitIndexFuture(ctx, f); err != nil {
		return 0, raft.Configuration{}, err
	}
	if !c.isLeaderForTerm(term) {
		return 0, raft.Configuration{}, cluster.ErrNotLeader
	}
	cfgNow, err := c.Configuration()
	if err != nil {
		return 0, raft.Configuration{}, mapRaftErr(err)
	}
	return f.Index(), cfgNow, nil
}

// AddNonvoter adds a learning (non-voting) member to the Raft configuration so
// it can catch up via snapshot and log replication before being promoted.
func (c *RaftCoordinator) AddNonvoter(ctx context.Context, id, raftAddr string) error {
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	_, err := c.addNonvoterWithAddrIndexLocked(ctx, id, raftAddr, "", 0)
	return err
}

// AddNonvoterWithAddr registers the peer's application RPC address and adds it
// as a learning (non-voting) member to the Raft configuration.
func (c *RaftCoordinator) AddNonvoterWithAddr(ctx context.Context, id, raftAddr, appAddr string) error {
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	_, err := c.addNonvoterWithAddrIndexLocked(ctx, id, raftAddr, appAddr, 0)
	return err
}

func (c *RaftCoordinator) addNonvoterWithAddrIndexLocked(ctx context.Context, id, raftAddr, appAddr string, prevIndex uint64) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !c.IsLeader() {
		return 0, cluster.ErrNotLeader
	}
	if appAddr != "" {
		c.SetPeerAddr(id, appAddr)
	}
	f := c.raft.AddNonvoter(raft.ServerID(id), raft.ServerAddress(raftAddr), prevIndex, c.applyTimeout)
	err := c.waitIndexFuture(ctx, f)
	c.metrics.events.Inc(evMembership, "add_nonvoter", resultOf(err))
	if err != nil {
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
func (c *RaftCoordinator) ReplaceVoter(ctx context.Context, oldID, newID, newRaftAddr, newAppAddr string) (retErr error) {
	defer func() {
		c.metrics.events.Inc(evMembership, "replace_voter", resultOf(retErr))
	}()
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
	if oldID == string(c.raftID) {
		return fmt.Errorf("raftcoord: cannot replace active leader %q; transfer leadership first", oldID)
	}

	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	if err := ctx.Err(); err != nil {
		return err
	}
	term, ok := c.activeLeaderTerm()
	if !ok {
		return cluster.ErrNotLeader
	}

	// the AddNonvoter below passes pinIdx, so it fails when the configuration
	// changes after this check.
	pinIdx, cfg, err := c.pinConfigIndexLocked(ctx, term)
	if err != nil {
		return err
	}
	var (
		oldIsVoter bool
		voterCount int
	)
	for _, srv := range cfg.Servers {
		if srv.Suffrage == raft.Voter {
			voterCount++
		}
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
	if voterCount <= 2 {
		return fmt.Errorf("raftcoord: refusing to replace voter %q while quorum is degraded (%d voters); promote a non-voter first", oldID, voterCount)
	}

	// Reset any prior match progress for newID before adding it as a learner so
	// catch-up requires a fresh replication acknowledgement at or past addIdx.
	c.progress.resetPeer(raft.ServerID(newID))

	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	addIdx, err := c.addNonvoterWithAddrIndexLocked(ctx, newID, newRaftAddr, newAppAddr, pinIdx)
	if err != nil {
		return err
	}
	targetIndex := max(addIdx, c.raft.CommitIndex())
	if err := c.waitLearnerCaughtUp(ctx, term, newID, targetIndex); err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	c.notifyVoterReplaceStep("nonvoter_caught_up")

	// Remove the old voter BEFORE promoting the caught-up learner so voter
	// count transitions 3 -> 2 -> 3 and never creates an even 4-voter quorum.
	// prevIndex=addIdx atomically fences against any concurrent config change.
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	rmIdx, err := c.removeServerLocked(ctx, oldID, addIdx)
	if err != nil {
		return err
	}
	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	c.notifyVoterReplaceStep("old_removed")

	if !c.isLeaderForTerm(term) {
		return cluster.ErrNotLeader
	}
	if _, err := c.addVoterLocked(ctx, newID, newRaftAddr, newAppAddr, rmIdx); err != nil {
		return err
	}
	c.notifyVoterReplaceStep("new_promoted")
	c.syncPromotedVoterMetadata(ctx, term, newID)
	return nil
}

func (c *RaftCoordinator) waitLearnerCaughtUp(ctx context.Context, term uint64, id string, targetIndex uint64) error {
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
		if !c.isLeaderForTerm(term) {
			return cluster.ErrNotLeader
		}

		matched, waitCh := c.progress.matchAndWaitCh(peerID)
		if matched >= targetIndex {
			if err := c.verifyLeader(ctx); err != nil {
				return err
			}
			if !c.isLeaderForTerm(term) {
				return cluster.ErrNotLeader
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
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	_, err := c.addVoterLocked(ctx, id, raftAddr, "", 0)
	return err
}

// AddVoterWithAddr registers the peer's application RPC address and adds or
// promotes it to a voting Raft peer.
func (c *RaftCoordinator) AddVoterWithAddr(ctx context.Context, id, raftAddr, appAddr string) error {
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	_, err := c.addVoterLocked(ctx, id, raftAddr, appAddr, 0)
	return err
}

func (c *RaftCoordinator) addVoterLocked(ctx context.Context, id, raftAddr, appAddr string, prevIndex uint64) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !c.IsLeader() {
		return 0, cluster.ErrNotLeader
	}
	if appAddr != "" {
		c.SetPeerAddr(id, appAddr)
	}
	if c.cfg.OnBeforeAddVoter != nil {
		c.cfg.OnBeforeAddVoter(id, prevIndex)
	}
	f := c.raft.AddVoter(raft.ServerID(id), raft.ServerAddress(raftAddr), prevIndex, c.applyTimeout)
	err := c.waitIndexFuture(ctx, f)
	c.metrics.events.Inc(evMembership, "add_voter", resultOf(err))
	if err != nil {
		return 0, err
	}
	return f.Index(), nil
}

// RemoveServer removes a member from the Raft configuration.
func (c *RaftCoordinator) RemoveServer(ctx context.Context, id string) error {
	if err := c.acquireVoterOp(ctx); err != nil {
		return err
	}
	defer c.releaseVoterOp()
	_, err := c.removeServerLocked(ctx, id, 0)
	return err
}

func (c *RaftCoordinator) removeServerLocked(ctx context.Context, id string, prevIndex uint64) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !c.IsLeader() {
		return 0, cluster.ErrNotLeader
	}
	f := c.raft.RemoveServer(raft.ServerID(id), prevIndex, c.applyTimeout)
	err := c.waitIndexFuture(ctx, f)
	c.metrics.events.Inc(evMembership, "remove_server", resultOf(err))
	if err != nil {
		return 0, err
	}
	if c.progress != nil {
		c.progress.resetPeer(raft.ServerID(id))
	}
	c.pruneRemovedAddrs()
	return f.Index(), nil
}

func (c *RaftCoordinator) pruneRemovedAddrs() {
	if c == nil || c.raft == nil {
		return
	}
	cfg, err := c.Configuration()
	if err != nil {
		return
	}
	inRaft := make(map[raft.ServerID]struct{}, len(cfg.Servers))
	inRaftNodes := make(map[raft.ServerID]struct{}, len(cfg.Servers))
	for _, s := range cfg.Servers {
		inRaft[s.ID] = struct{}{}
		inRaftNodes[raft.ServerID(nodeIDOf(s.ID))] = struct{}{}
	}
	if c.progress != nil {
		c.progress.prunePeers(inRaft)
	}
	c.mu.Lock()
	tbl := c.table
	if tbl != nil {
		for id := range c.addrs {
			if _, member := inRaftNodes[id]; member {
				continue
			}
			if row, ok := tbl.Nodes[string(id)]; ok && row.Removed {
				delete(c.addrs, id)
			}
		}
	}
	c.mu.Unlock()
}

func (c *RaftCoordinator) pruneRemovedState(nowMono time.Duration) {
	if c == nil {
		return
	}
	if c.leases != nil {
		c.leases.PruneRemoved(c.Table(), nowMono)
	}
	c.pruneRemovedAddrs()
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

// TransferLeadership asks HashiCorp Raft to transfer leadership to another
// caught-up voter in the cluster. It is a no-op when this coordinator is not
// the leader or when the cluster has fewer than two voting members.
func (c *RaftCoordinator) TransferLeadership(ctx context.Context) error {
	if c.raft == nil || c.raft.State() != raft.Leader {
		return nil
	}
	cfgFuture := c.raft.GetConfiguration()
	if err := cfgFuture.Error(); err == nil {
		voters := 0
		for _, srv := range cfgFuture.Configuration().Servers {
			if srv.Suffrage == raft.Voter {
				voters++
			}
		}
		if voters < 2 {
			return nil
		}
	}
	f := c.raft.LeadershipTransfer()
	done := make(chan error, 1)
	go func() {
		done <- f.Error()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if errors.Is(err, raft.ErrNotLeader) {
			return nil
		}
		return mapRaftErr(err)
	}
}

// Close gracefully transfers Raft leadership when this coordinator is the
// leader, then shuts down background loops, the Raft instance, and backing
// stores. Concurrent callers block until shutdown completes and receive the
// same error.
func (c *RaftCoordinator) Close() error {
	return c.close(true)
}

// CloseImmediate shuts down background loops, the Raft instance, and backing
// stores without attempting a Raft leadership transfer first. Callers that
// already handled (or deliberately skipped/aborted) leadership transfer, such
// as Store.Stop, use CloseImmediate to avoid blocking up to 2s on a redundant
// or unwanted transfer. Concurrent callers block until shutdown completes and
// receive the same error.
func (c *RaftCoordinator) CloseImmediate() error {
	return c.close(false)
}

func (c *RaftCoordinator) close(transferLeadership bool) error {
	c.closeOnce.Do(func() {
		if transferLeadership && c.raft != nil && c.raft.State() == raft.Leader {
			transferTimeout := min(2*time.Second, c.applyTimeout)
			ctx, cancel := context.WithTimeout(context.Background(), transferTimeout)
			err := c.TransferLeadership(ctx)
			cancel()
			if err != nil {
				c.logr.Warn("raftcoord: graceful leadership transfer before shutdown failed",
					"node_id", c.cfg.ID,
					"err", err,
				)
			}
		}

		c.mu.Lock()
		if !c.closed {
			c.closed = true
			close(c.changed)
		}
		c.mu.Unlock()

		c.cancel()
		close(c.stopCh)
		close(c.gate.stop)
		c.bgWG.Wait()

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
		c.flushMetrics(context.Background(), false)
		c.closeErr = firstErr
	})
	return c.closeErr
}
