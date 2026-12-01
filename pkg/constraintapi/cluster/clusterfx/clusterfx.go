// Package clusterfx runs one node of the replicated constraint store in an Fx
// app.  the node finds the other nodes through seeds, forms a cluster with
// them, and keeps the Raft log and every shard in process memory.  every
// start is a new node with a new name.
package clusterfx

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/admin"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/tcp"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"go.uber.org/fx"
)

// ErrReplaced is the error of the task's Run when another node got the
// seats of this node.  the node is closed then, and its name is never used
// again.
var ErrReplaced = errors.New("clusterfx: the node was replaced")

// ErrIncompatible is the error of the task's Run when the node stopped
// because it cannot follow the cluster.  the table refused its protocol
// versions, or its coordinator could not read a Raft log entry, a snapshot
// or the active protocol version.  a process with the same release cannot
// join, so the operator must start a release that speaks the active version.
var ErrIncompatible = errors.New("clusterfx: the node cannot follow the cluster")

// Config configures one node.
type Config struct {
	// NamePrefix starts the node's name.  the name is the prefix, a dash and
	// a random suffix that is drawn at every start.  empty means the host
	// name.
	NamePrefix string
	// Addr is where the cluster transport listens.  other nodes and clients
	// dial it, so it must be an address they can reach.
	Addr string
	// RaftAddr is where the Raft TCP transport listens.  other nodes dial
	// it, so it must be an address they can reach.
	RaftAddr string
	// Seeds are cluster transport addresses of other nodes as host and
	// port.  every discovery round looks up the host in DNS again.
	Seeds []string
	// BootstrapExpect is the number of Raft voters.  a new cluster forms
	// when this many nodes with no cluster see each other.
	BootstrapExpect int
	// Shards and RF are the shards that the Raft leader creates once
	// BootstrapExpect nodes are live.  zero Shards turns this off, and an
	// operator must send Init.
	Shards int
	RF     int
	// HealthAddr is where the HTTP server with /health and /ready listens.
	// empty turns the server off.
	HealthAddr string
	// Pprof adds /debug/pprof to the server on HealthAddr.  anyone who can
	// reach that address can then read profiles of the process and stop it
	// for the time of a CPU profile.
	Pprof bool
	// Metrics is where the metrics of the process go.  MetricsPrometheus
	// serves the default Prometheus registry at /metrics on HealthAddr,
	// with the Go runtime metrics in it.  MetricsOTLP sends them to the
	// collector at OTEL_METRICS_COLLECTOR_ENDPOINT.  Run sets up the meter
	// provider for both.  an app that adds Module sets up its own provider.
	// empty or MetricsNone sends them nowhere.
	Metrics string

	// AckTimeout, DialBackoff, TailBytes and TailWindow are passed to
	// cluster.Config.  zero takes the default of package cluster.
	AckTimeout  time.Duration
	DialBackoff time.Duration
	TailBytes   int
	TailWindow  time.Duration
	// HeartbeatInterval is how often the node reports to the Raft leader.
	// zero means 200 ms.
	HeartbeatInterval time.Duration
	// HeartbeatTimeout is the age of a node's last report at which the Raft
	// leader treats the node as dead.  zero means 1 s.
	HeartbeatTimeout time.Duration
	// ReplaceAfter is how long a dead node keeps its seats before the Raft
	// leader gives them to a node with no seats.  zero means 10 s.
	ReplaceAfter time.Duration
	// ConstraintCheckTTL is how long a shard keeps the answer of a
	// constraint check for its idempotency key.  zero means 60 s.
	ConstraintCheckTTL time.Duration
	// DrainTimeout limits the drain when the app stops.  zero means 30 s.
	DrainTimeout time.Duration
	// MaxActiveProtocol is the highest protocol version that the node
	// activates as the Raft leader.  zero means the newest version of this
	// release.  set it to the version of the previous release on every node
	// during a deploy, so a rollback stays possible.  after the leader
	// raises the version, a node of an older release cannot join.
	MaxActiveProtocol int

	// Logger receives the log lines of the node.  nil means the logger of
	// the app's context.
	Logger logger.Logger

	// Password is the shared password used on the cluster and Raft ports.
	// Optional; when empty (and AcceptedPasswords is empty), no auth handshake
	// is performed.
	Password string
	// AcceptedPasswords lists additional passwords accepted by the listener
	// for zero-downtime password rotation.
	AcceptedPasswords []string
	// ServerTLS, when non-nil, enables TLS on Addr (and on RaftAddr unless
	// RaftServerTLS is set).
	ServerTLS *tls.Config
	// ClientTLS, when non-nil, enables TLS for outbound cluster dials (and
	// outbound Raft dials unless RaftClientTLS is set).
	ClientTLS *tls.Config
	// RaftServerTLS overrides ServerTLS for the Raft listener on RaftAddr.
	// If nil and ServerTLS is non-nil, ServerTLS is used.
	RaftServerTLS *tls.Config
	// RaftClientTLS overrides ClientTLS for outbound Raft dials.
	// If nil and ClientTLS is non-nil, ClientTLS is used.
	RaftClientTLS *tls.Config
	// LoopbackOnly restricts Addr, RaftAddr, HealthAddr, and all outbound/inbound
	// cluster and Raft TCP connections to loopback addresses.  Intended for
	// in-process dev mode; TLS and Password remain optional when enabled.
	LoopbackOnly bool
	// SkipDrain skips draining shard leadership during Stop.  Intended for
	// single-node (RF=1) in-process dev mode where there is no follower to
	// transfer seats to.
	SkipDrain bool

	// protocols replaces the protocol versions of this release.  tests set
	// it to run two releases in one process.
	protocols cluster.ProtocolRange
}

// ClientTransport returns a *tcp.Transport pre-configured with this config's
// ClientTLS, Password, and LoopbackOnly settings so callers (such as in-process
// clients or tests) can dial the cluster directly.
func (c Config) ClientTransport() *tcp.Transport {
	return &tcp.Transport{
		ClientTLS:    c.ClientTLS,
		Password:     c.Password,
		LoopbackOnly: c.LoopbackOnly,
	}
}

// the values of Config.Metrics.
const (
	MetricsNone       = "none"
	MetricsPrometheus = "prometheus"
	MetricsOTLP       = "otlp"
)

func (c *Config) defaults() error {
	switch c.Metrics {
	case "", MetricsNone, MetricsPrometheus, MetricsOTLP:
	default:
		return fmt.Errorf("clusterfx: metrics must be %s, %s or %s, not %q", MetricsNone, MetricsPrometheus, MetricsOTLP, c.Metrics)
	}
	if c.Addr == "" || c.RaftAddr == "" {
		return errors.New("clusterfx: the cluster address and the Raft address are required")
	}
	if c.LoopbackOnly {
		if !tcp.IsLoopbackAddr(c.Addr) {
			return fmt.Errorf("clusterfx: %w: Addr %q", tcp.ErrLoopbackOnly, c.Addr)
		}
		if !tcp.IsLoopbackAddr(c.RaftAddr) {
			return fmt.Errorf("clusterfx: %w: RaftAddr %q", tcp.ErrLoopbackOnly, c.RaftAddr)
		}
		if c.HealthAddr != "" && !tcp.IsLoopbackAddr(c.HealthAddr) {
			return fmt.Errorf("clusterfx: %w: HealthAddr %q", tcp.ErrLoopbackOnly, c.HealthAddr)
		}
	}
	if c.Password == "" && len(c.AcceptedPasswords) > 0 {
		return errors.New("clusterfx: accepted passwords need a password.  the listeners ask for a password and the dials send none, so every node refuses every other node")
	}
	if c.BootstrapExpect < 1 {
		return errors.New("clusterfx: the expected number of voters must be at least 1")
	}
	if c.NamePrefix == "" {
		c.NamePrefix, _ = os.Hostname()
		if c.NamePrefix == "" {
			c.NamePrefix = "node"
		}
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 200 * time.Millisecond
	}
	if c.HeartbeatTimeout <= 0 {
		c.HeartbeatTimeout = time.Second
	}
	if c.ConstraintCheckTTL <= 0 {
		c.ConstraintCheckTTL = 60 * time.Second
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = 30 * time.Second
	}
	return nil
}

// Store is one node with its Raft coordinator, its admin server and its
// health server.  the task of Module opens all of them when the app starts.
type Store struct {
	cfg  Config
	name string
	logr logger.Logger

	tr       *tcp.Transport
	mux      *cluster.Mux
	listener io.Closer
	coord    *raftcoord.Coordinator
	node     *cluster.Node
	health   *http.Server

	// started is closed when start has opened everything.  Node and
	// Coordinator return nil before that.
	started chan struct{}
	// closed is true from the start of the close.  /health then fails.
	closed atomic.Bool
	// cut is closed to stop the drain at once.
	cut     chan struct{}
	cutOnce sync.Once

	// lastReady tracks readiness transitions in Store.run so we log once on
	// becoming ready or dropping out of ready without per-second spam.
	wasReady          bool
	lastUnreadyReason admin.UnreadyReason
}

// Module provides a *Store and adds its servicefx.Task.  the app must also
// have servicefx.Module, which runs the task.
func Module(cfg Config) fx.Option {
	return fx.Module(
		"constraint-store",
		fx.Provide(func(ctx context.Context) (*Store, error) {
			return newStore(ctx, cfg)
		}),
		servicefx.ProvideTasks(func(s *Store) servicefx.Task {
			return s.task()
		}),
	)
}

// NewStore constructs a Store from cfg without opening any listeners.  Call
// Start, WaitReady, and Stop to manage its lifecycle directly outside of
// Module.
func NewStore(ctx context.Context, cfg Config) (*Store, error) {
	return newStore(ctx, cfg)
}

func newStore(ctx context.Context, cfg Config) (*Store, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	suffix := make([]byte, 3)
	_, _ = rand.Read(suffix)
	logr := cfg.Logger
	if logr == nil {
		logr = logger.StdlibLogger(ctx)
	}
	return &Store{
		cfg:  cfg,
		name: cfg.NamePrefix + "-" + hex.EncodeToString(suffix),
		logr: logr,
		tr: &tcp.Transport{
			ServerTLS:         cfg.ServerTLS,
			ClientTLS:         cfg.ClientTLS,
			Password:          cfg.Password,
			AcceptedPasswords: cfg.AcceptedPasswords,
			LoopbackOnly:      cfg.LoopbackOnly,
			Logger:            logr.With("component", "transport"),
		},
		mux:     cluster.NewMux(),
		started: make(chan struct{}),
		cut:     make(chan struct{}),
	}, nil
}

// ClientTransport returns a *tcp.Transport pre-configured with this store's
// ClientTLS, Password, and LoopbackOnly settings.
func (s *Store) ClientTransport() *tcp.Transport {
	return s.cfg.ClientTransport()
}

// Name is the node's name in the table.
func (s *Store) Name() string {
	return s.name
}

// Node returns the node.  it is nil until the task of Module has started.
func (s *Store) Node() *cluster.Node {
	select {
	case <-s.started:
		return s.node
	default:
		return nil
	}
}

// Coordinator returns the Raft coordinator.  it is nil until the task of
// Module has started.
func (s *Store) Coordinator() *raftcoord.Coordinator {
	select {
	case <-s.started:
		return s.coord
	default:
		return nil
	}
}

// Start opens the listener, Raft coordinator, node, admin server, and
// optional health server.
func (s *Store) Start(ctx context.Context) error {
	return s.start(ctx)
}

// WaitReady blocks until the node is ready to serve requests, the coordinator
// fails, or ctx ends.  Start must be called before WaitReady.
func (s *Store) WaitReady(ctx context.Context) error {
	select {
	case <-s.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.unready() == "" {
		return nil
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("clusterfx: store not ready (%s): %w", s.unready(), ctx.Err())
		case <-s.coord.Failed():
			return s.incompatible(s.coord.Err())
		case <-tick.C:
			if s.unready() == "" {
				return nil
			}
		}
	}
}

// Stop drains the node (unless Config.SkipDrain is true) and closes everything.
func (s *Store) Stop(ctx context.Context) error {
	return s.stop(ctx)
}

func (s *Store) task() servicefx.Task {
	return servicefx.Task{
		Name:  "constraint-store",
		Start: s.start,
		Run:   s.run,
		Stop:  s.stop,
	}
}

// start opens the listener, Raft, the node, the admin server and the health
// server.  on an error it closes what it opened, because Fx does not stop a
// task whose start failed.
func (s *Store) start(context.Context) error {
	cfg := &s.cfg
	var err error
	if s.listener, err = s.tr.Listen(cfg.Addr, s.mux.Accept); err != nil {
		return fmt.Errorf("clusterfx: listen at %s: %w", cfg.Addr, err)
	}
	s.coord, err = raftcoord.New(raftcoord.Config{
		ID:   s.name,
		Addr: cfg.Addr,
		Peers: []raftcoord.Peer{{
			ID:       s.name,
			RaftAddr: cfg.RaftAddr,
			Addr:     cfg.Addr,
		}},
		Join:              cfg.Seeds,
		BootstrapExpect:   cfg.BootstrapExpect,
		Shards:            cfg.Shards,
		RF:                cfg.RF,
		ReplaceAfter:      cfg.ReplaceAfter,
		Transport:         s.tr,
		Mux:               s.mux,
		HeartbeatInterval: cfg.HeartbeatInterval,
		HeartbeatTimeout:  cfg.HeartbeatTimeout,
		Logger:            s.logr.With("component", "raft"),
		Protocols:         cfg.protocols,
		MaxActiveProtocol: cfg.MaxActiveProtocol,
		RaftServerTLS:     cmp.Or(cfg.RaftServerTLS, cfg.ServerTLS),
		RaftClientTLS:     cmp.Or(cfg.RaftClientTLS, cfg.ClientTLS),
		LoopbackOnly:      cfg.LoopbackOnly,
		InMemory:          true,

		RaftPassword:          cfg.Password,
		RaftAcceptedPasswords: cfg.AcceptedPasswords,
	})
	if err != nil {
		s.close()
		return err
	}
	s.node, err = cluster.NewNode(cluster.Config{
		Name:              s.name,
		Addr:              cfg.Addr,
		Transport:         s.tr,
		Coordinator:       s.coord,
		Mux:               s.mux,
		AckTimeout:        cfg.AckTimeout,
		HeartbeatInterval: cfg.HeartbeatInterval,
		DialBackoff:       cfg.DialBackoff,
		TailBytes:         cfg.TailBytes,
		TailWindow:        cfg.TailWindow,
		Protocols:         cfg.protocols,
		ManagerOptions: []memory.Option{
			memory.WithConstraintCheckIdempotencyTTL(cfg.ConstraintCheckTTL),
		},
		Logger: s.logr,
	})
	if err != nil {
		s.close()
		return err
	}
	// Admin RPCs share Addr with cluster traffic (admin.Client discovers nodes
	// through Table.Nodes[].Addr); isolate Addr at the network layer and keep
	// RecoverRequest.Confirmed as the server-side guard.
	admin.NewServer(s.node, s.coord, s.mux)
	if err := s.startHealth(); err != nil {
		s.close()
		return err
	}
	s.logr.Info("constraint store node started",
		"node", s.name,
		"addr", cfg.Addr,
		"raft_addr", cfg.RaftAddr,
		"health_addr", cfg.HealthAddr,
	)
	close(s.started)
	return nil
}

// run returns ErrReplaced when the table replaced the node, and an error
// that wraps ErrIncompatible when the node cannot follow the cluster.  it
// returns nil when the app stops.
func (s *Store) run(ctx context.Context) error {
	tick := time.NewTicker(s.cfg.HeartbeatInterval)
	defer tick.Stop()
	metricsTick := time.NewTicker(metricsEvery)
	defer metricsTick.Stop()
	var removedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-metricsTick.C:
			s.reportReady(ctx)
		case <-s.coord.Failed():
			return s.incompatible(s.coord.Err())
		case <-tick.C:
			if s.node.Removed() {
				// Keep the Raft coordinator alive until Raft membership
				// reconciliation removes this node as a voter, so a replaced
				// voter (e.g. in a 2-voter cluster) does not shut down before
				// its vote is used to commit RemoveServer(self).
				if s.isRaftVoter() {
					if removedAt.IsZero() {
						removedAt = time.Now()
					}
					if time.Since(removedAt) < s.cfg.DrainTimeout {
						continue
					}
				}
				return ErrReplaced
			}
			if err := s.node.Refused(); err != nil {
				return s.incompatible(err)
			}
		}
	}
}

func (s *Store) isRaftVoter() bool {
	if s.coord == nil {
		return false
	}
	members, err := s.coord.Members()
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.ID == s.name && m.Voter {
			return true
		}
	}
	return false
}

// incompatible logs why the node cannot follow the cluster and returns the
// error of run.
func (s *Store) incompatible(err error) error {
	s.logr.Error("the node cannot follow the cluster and stops.  start a release that speaks the active protocol version",
		"node", s.name,
		"err", err,
	)
	return fmt.Errorf("%w: %w", ErrIncompatible, err)
}

// stopped reports whether the node stopped before the app stops.  such a
// node has nothing to drain.
func (s *Store) stopped() bool {
	return s.node == nil || s.coord == nil || s.node.Removed() || s.node.Refused() != nil || s.coord.Err() != nil
}

// stop drains the node and closes everything.  the drain ends at
// DrainTimeout, when ctx ends, or when cutDrain is called.  a node that
// stopped before or has SkipDrain set has nothing to drain.
func (s *Store) stop(ctx context.Context) error {
	var err error
	if !s.cfg.SkipDrain && !s.stopped() && !s.drainCut() {
		started := time.Now()
		dctx, cancel := context.WithTimeout(ctx, s.cfg.DrainTimeout)
		go func() {
			select {
			case <-s.cut:
				cancel()
			case <-dctx.Done():
			}
		}()
		if err = s.node.Drain(dctx); err != nil {
			err = fmt.Errorf("clusterfx: drain: %w", err)
		}
		cancel()
		s.logr.Info("constraint store node drained",
			"node", s.name,
			"duration", time.Since(started),
			"err", err,
		)
	}
	s.close()
	return err
}

// cutDrain stops the drain at once, or skips it when it has not started.
func (s *Store) cutDrain() {
	s.cutOnce.Do(func() { close(s.cut) })
}

func (s *Store) drainCut() bool {
	select {
	case <-s.cut:
		return true
	default:
		return false
	}
}

// close closes what start opened.  the health server and listener close
// first so no new inbound connections or probes are accepted while the node
// and coordinator shut down.  the node closes before the coordinator because
// outbound RPCs use the transport dialer, not the listener.
func (s *Store) close() {
	s.closed.Store(true)
	s.reportReady(context.Background())
	if s.health != nil {
		_ = s.health.Close()
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
	if s.node != nil {
		_ = s.node.Close()
	}
	if s.coord != nil {
		_ = s.coord.Close()
	}
}
