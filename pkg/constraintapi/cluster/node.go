package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/logger"
)

// Config configures one Node.
type Config struct {
	// Name is the node's ID in the table.  required.
	Name string
	// Addr is where other nodes dial this node.  it defaults to Name.
	Addr string

	Transport   Transport
	Coordinator Coordinator
	// Mux routes inbound streams.  when it is set the caller listens with
	// it, and the node only adds its handlers.  when it is nil the node
	// makes one and listens at Addr.
	Mux *Mux

	// AckTimeout is how long an in-sync follower may stay silent with
	// records outstanding before the primary proposes to remove it.
	AckTimeout time.Duration
	// FenceTimeout is how long a new primary waits for the other in-sync
	// members to answer its Fence before it proposes to remove them.
	FenceTimeout time.Duration
	// HeartbeatInterval is how often the node reports to the coordinator.
	HeartbeatInterval time.Duration
	// DialBackoff is the wait between two dials and between two proposals
	// for the same thing.
	DialBackoff time.Duration
	// TailBytes is how many bytes of encoded log records a replica keeps
	// for resumes, for a follower that joins, and for a new primary to
	// pull.  every replica of every shard has its own tail.
	TailBytes int
	// TailWindow is how long a replica keeps a record in its tail.  a
	// follower that joins must take the state and reach the end of the log
	// inside both limits, or it starts again.
	TailWindow time.Duration

	// Protocols is the protocol versions the node speaks.  zero is the range
	// of this binary.  tests set it to run two releases in one process.
	Protocols ProtocolRange

	// ManagerOptions are passed to every memory.Manager the node builds.
	ManagerOptions []memory.Option

	// Logger receives the log lines of the node.  nil means the standard
	// logger.
	Logger logger.Logger
}

func (c *Config) defaults() error {
	if c.Name == "" {
		return errors.New("cluster: node name is empty")
	}
	if c.Transport == nil || c.Coordinator == nil {
		return errors.New("cluster: node needs a transport and a coordinator")
	}
	if c.Addr == "" {
		c.Addr = c.Name
	}
	c.Protocols = c.Protocols.orBinary()
	if c.AckTimeout <= 0 {
		c.AckTimeout = 300 * time.Millisecond
	}
	if c.FenceTimeout <= 0 {
		c.FenceTimeout = c.AckTimeout
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 200 * time.Millisecond
	}
	if c.DialBackoff <= 0 {
		c.DialBackoff = 50 * time.Millisecond
	}
	if c.TailBytes <= 0 {
		c.TailBytes = 64 << 20
	}
	if c.TailWindow <= 0 {
		c.TailWindow = 10 * time.Second
	}
	return nil
}

// proposeTimeout bounds one proposal to the coordinator.
func (c *Config) proposeTimeout() time.Duration {
	return 4 * c.AckTimeout
}

// slowCommit is how long records may wait for the acknowledgement of a
// follower before the primary logs a warning.  it is below AckTimeout, so
// the warning comes before the primary proposes to remove the follower.
func (c *Config) slowCommit() time.Duration {
	return min(slowCommitAfter, c.AckTimeout/2)
}

// retryInterval is how often a replica looks at its row again with no
// change to it, so a failed step is tried again.
func (c *Config) retryInterval() time.Duration {
	return max(c.AckTimeout/2, 10*time.Millisecond)
}

// Node is one process of the cluster.  it runs a replica of every shard the
// table gives it and follows the table.
type Node struct {
	cfg    Config
	bootID string
	logr   logger.Logger

	listener io.Closer
	table    atomic.Pointer[Table]
	draining atomic.Bool
	// removed is true after the table replaced this node.
	removed atomic.Bool
	// seenOwnBoot is true once this node has observed a table containing its
	// own bootID.  a later table with a different bootID for the same name
	// means a newer process superseded this one.
	seenOwnBoot atomic.Bool
	// refused is the error of the registration that the table refused
	// because the node does not speak the active protocol version.
	refused atomic.Pointer[error]

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	replicas map[int]*replica
	closed   bool

	stats   nodeStats
	metrics nodeMetrics
	started time.Time
}

// nodeStats counts the state transfers this node started as a primary.
type nodeStats struct {
	transfers    atomic.Uint64
	stateRecords atomic.Uint64
	stateBytes   atomic.Uint64
}

// NodeStats is a copy of a node's counters.
type NodeStats struct {
	// Transfers is how many state transfers this node started as a primary.
	Transfers uint64
	// StateRecords and StateBytes are the records and the encoded bytes of
	// every state it exported for them.
	StateRecords uint64
	StateBytes   uint64
}

// Stats returns the node's counters.
func (n *Node) Stats() NodeStats {
	return NodeStats{
		Transfers:    n.stats.transfers.Load(),
		StateRecords: n.stats.stateRecords.Load(),
		StateBytes:   n.stats.stateBytes.Load(),
	}
}

// NewNode starts a node.  it registers with a new boot ID, so the table
// removes any seat an earlier process with this name had.
func NewNode(cfg Config) (*Node, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	logr := cfg.Logger
	if logr == nil {
		logr = logger.StdlibLogger(ctx)
	}
	n := &Node{
		cfg:      cfg,
		bootID:   uuid.NewString(),
		logr:     logr.With("node", cfg.Name),
		ctx:      ctx,
		cancel:   cancel,
		replicas: map[int]*replica{},
		started:  time.Now(),
	}
	n.table.Store(&Table{})
	n.metrics.prepare(ctx)

	mux := cfg.Mux
	if mux == nil {
		mux = NewMux()
	}
	mux.Handle(Hello{}, n.onHello)
	mux.Handle(Fence{}, n.onFence)
	mux.Handle(TailRequest{}, n.onTail)
	mux.Handle(RequestFrame{}, n.onRequests)
	mux.Handle(TableRequest{}, n.onTable)
	if cfg.Mux == nil {
		l, err := cfg.Transport.Listen(cfg.Addr, mux.Accept)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("cluster: listen at %s: %w", cfg.Addr, err)
		}
		n.listener = l
	}

	n.wg.Add(3)
	go n.run()
	go n.heartbeat()
	go n.reportMetrics()
	return n, nil
}

func (n *Node) log() logger.Logger {
	return n.logr
}

// run registers the node and then follows the table.
func (n *Node) run() {
	defer n.wg.Done()
	for {
		err := n.propose(n.ctx, RegisterNode{
			ID:        n.cfg.Name,
			Addr:      n.cfg.Addr,
			BootID:    n.bootID,
			Protocols: n.cfg.Protocols,
		})
		if err == nil {
			break
		}
		if errors.Is(err, ErrRemoved) {
			n.retire()
			return
		}
		if errors.Is(err, ErrUnsupportedProtocol) {
			n.refuse(err)
			return
		}
		select {
		case <-time.After(n.cfg.DialBackoff):
		case <-n.ctx.Done():
			return
		}
	}
	for {
		tbl, ch := n.cfg.Coordinator.Table()
		if _, ok := tbl.Removed[n.cfg.Name]; ok {
			n.retire()
			return
		}
		if boot := tbl.Nodes[n.cfg.Name].BootID; boot == n.bootID {
			n.seenOwnBoot.Store(true)
			n.observe(tbl)
		} else if boot != "" && n.seenOwnBoot.Load() {
			n.retire()
			return
		}
		select {
		case <-ch:
		case <-n.ctx.Done():
			return
		}
	}
}

// Removed reports whether the table replaced this node.  the node is closed
// then, and a process with this name cannot join again.
func (n *Node) Removed() bool {
	return n.removed.Load()
}

// retire closes the node after another node got its seats.  a node that
// goes on would answer requests from state that no primary sends records
// to.
func (n *Node) retire() {
	if !n.removed.CompareAndSwap(false, true) {
		return
	}
	n.logr.Warn("the node was replaced and stops")
	// Close waits for the goroutine that calls retire.
	go func() { _ = n.Close() }()
}

// Refused returns the error of the registration that the table refused
// because the node does not speak the active protocol version, or nil.  the
// node closes then.
func (n *Node) Refused() error {
	if err := n.refused.Load(); err != nil {
		return *err
	}
	return nil
}

// refuse closes the node after the table refused its registration.  the
// node cannot read what the other nodes send, so it must not serve.
func (n *Node) refuse(err error) {
	if !n.refused.CompareAndSwap(nil, &err) {
		return
	}
	n.metrics.events.Inc(evFailStops, "registration", "")
	n.logr.Error("the table refused the node, and the node stops.  start a release that speaks the active protocol version", "err", err)
	// Close waits for the goroutine that calls refuse.
	go func() { _ = n.Close() }()
}

// observe gives every replica its row.  a table that does not have this
// process's boot ID is older than the registration, or belongs to a newer
// process with the same name.  the node does not act on it.
func (n *Node) observe(tbl *Table) {
	if tbl.Nodes[n.cfg.Name].BootID != n.bootID {
		return
	}
	n.table.Store(tbl)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	for i := range tbl.Shards {
		row := tbl.Shards[i]
		if !slices.Contains(row.Replicas, n.cfg.Name) {
			continue
		}
		if r := n.replicas[i]; r != nil {
			r.setRow(tbl.Version, row)
			continue
		}
		r, err := newReplica(n, i, tbl.Version, row)
		if err != nil {
			n.logr.Error("building a replica failed", "shard", i, "err", err)
			continue
		}
		n.replicas[i] = r
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			r.run(n.ctx)
		}()
	}
}

// heartbeat reports this node as alive, with the last LSN of every replica.
func (n *Node) heartbeat() {
	defer n.wg.Done()
	tick := time.NewTicker(n.cfg.HeartbeatInterval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-n.ctx.Done():
			return
		}
		if !n.seenOwnBoot.Load() {
			continue
		}
		lsn := map[int]uint64{}
		now := time.Now()
		n.mu.Lock()
		for i, r := range n.replicas {
			lsn[i] = r.lastLSN.Load()
			// an idle shard appends nothing, so its tail ages out here.
			r.tail.evict(now)
		}
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(n.ctx, n.cfg.proposeTimeout())
		err := n.cfg.Coordinator.Report(ctx, Report{
			Node:   n.cfg.Name,
			BootID: n.bootID,
			LSN:    lsn,
		})
		cancel()
		// a node that Raft no longer sends the table to learns here that it
		// was replaced.
		if errors.Is(err, ErrRemoved) {
			n.retire()
			return
		}
	}
}

func (n *Node) propose(ctx context.Context, cmd Command) error {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.proposeTimeout())
	defer cancel()
	return n.cfg.Coordinator.Propose(ctx, cmd)
}

// dial opens a stream to the node peer.  first is the first message of the
// stream.  it refuses without a dial when the table says that peer cannot
// read first.
func (n *Node) dial(ctx context.Context, peer string, first Message) (Stream, error) {
	info := n.table.Load().Nodes[peer]
	if info.Addr == "" {
		return nil, ErrDialRefused
	}
	if err := checkSend(first, n.cfg.Protocols, info.Protocols); err != nil {
		return nil, err
	}
	return n.cfg.Transport.Dial(ctx, info.Addr)
}

// call opens a stream to the node peer, sends req and returns the first
// answer.
func (n *Node) call(ctx context.Context, peer string, req Message) (Message, error) {
	s, err := n.dial(ctx, peer, req)
	if err != nil {
		return nil, err
	}
	// the close also ends the receive when ctx ends first.
	defer s.Close()
	if err := s.Send(req); err != nil {
		return nil, err
	}
	type answer struct {
		m   Message
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		m, err := s.Recv()
		ch <- answer{
			m:   m,
			err: err,
		}
	}()
	select {
	case a := <-ch:
		return a.m, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// metricShardName is the shard tag on the metrics of every manager of a
// node.
const metricShardName = "cluster"

// newManager builds an empty follower manager for a shard.
func (n *Node) newManager(shard int, nonce uint32) (*memory.Manager, error) {
	// the metrics of every manager carry one shard tag.  a tag with the node
	// name and the shard makes up to one new series for each shard and
	// metric at every process start, because every start has a new name.
	opts := []memory.Option{
		memory.WithShardName(fmt.Sprintf("%s-%d", n.cfg.Name, shard)),
		memory.WithMetricShardName(metricShardName),
	}
	opts = append(opts, n.cfg.ManagerOptions...)
	opts = append(opts, memory.WithNonce(nonce), memory.WithFollower())
	return memory.NewManager(opts...)
}

func (n *Node) replica(shard int) *replica {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil
	}
	return n.replicas[shard]
}

func (n *Node) onHello(first Message, s Stream) {
	h := first.(Hello)
	r := n.replica(h.Shard)
	if r == nil {
		_ = s.Close()
		return
	}
	r.acceptHello(h, s)
}

func (n *Node) onFence(first Message, s Stream) {
	defer s.Close()
	f := first.(Fence)
	r := n.replica(f.Shard)
	if r == nil {
		return
	}
	lsn, ok := r.fence(f.Term)
	_ = s.Send(FenceReply{
		OK:      ok,
		LastLSN: lsn,
	})
}

func (n *Node) onTail(first Message, s Stream) {
	defer s.Close()
	req := first.(TailRequest)
	r := n.replica(req.Shard)
	if r == nil {
		return
	}
	from, count, data, ok := r.tail.read(req.FromLSN, maxTailReplyBytes)
	_ = s.Send(TailReply{
		OK:       ok,
		FirstLSN: from,
		Count:    count,
		Data:     data,
	})
}

// Primary returns the shard's manager while this node is its open primary.
// otherwise the error is a *NotPrimaryError.
func (n *Node) Primary(shard int) (*memory.Manager, error) {
	if r := n.replica(shard); r != nil && r.open.Load() {
		return r.mgr.Load(), nil
	}
	tbl := n.table.Load()
	e := &NotPrimaryError{
		Shard:   shard,
		Version: tbl.Version,
	}
	if shard >= 0 && shard < len(tbl.Shards) {
		e.Primary = tbl.Shards[shard].Primary
		e.Addr = tbl.Nodes[e.Primary].Addr
	}
	return nil, e
}

// Replica returns the shard's manager while this node is its primary or an
// in-sync follower with valid state, or nil otherwise.  a follower's manager
// serves reads at most one replication lag behind.
func (n *Node) Replica(shard int) *memory.Manager {
	r := n.replica(shard)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	ok := !r.closed && !r.transferring && (r.mode == modePrimary || (r.mode == modeFollower && r.row.Primary != "" && slices.Contains(r.row.InSync, n.cfg.Name)))
	r.mu.Unlock()
	if !ok {
		return nil
	}
	return r.mgr.Load()
}

// Table returns the newest table the node has acted on.
func (n *Node) Table() *Table {
	return n.table.Load()
}

// NodeStatus is what one node reports about itself to an operator.
type NodeStatus struct {
	Name     string
	BootID   string
	Draining bool
	Removed  bool
	// Replicas is sorted by shard.
	Replicas []ReplicaStatus
}

// ReplicaStatus is the state of one replica of a node.
type ReplicaStatus struct {
	Shard int
	// Role is primary, follower, deposed or broken.
	Role string
	// Open is true while the replica answers requests as the primary.
	Open       bool
	LastLSN    uint64
	AppliedLSN uint64
	// Transferring is true while the replica receives the state of the
	// shard from its primary.
	Transferring bool
}

// Status returns the node's own view of itself and of its replicas.
func (n *Node) Status() NodeStatus {
	n.mu.Lock()
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()
	sort.Slice(replicas, func(i, j int) bool { return replicas[i].shard < replicas[j].shard })

	st := NodeStatus{
		Name:     n.cfg.Name,
		BootID:   n.bootID,
		Draining: n.draining.Load(),
		Removed:  n.removed.Load(),
		Replicas: make([]ReplicaStatus, 0, len(replicas)),
	}
	for _, r := range replicas {
		r.mu.Lock()
		mode, transferring := r.mode, r.transferring
		r.mu.Unlock()
		st.Replicas = append(st.Replicas, ReplicaStatus{
			Shard:        r.shard,
			Role:         mode.role(),
			Open:         r.open.Load(),
			LastLSN:      r.lastLSN.Load(),
			AppliedLSN:   r.applied.Load(),
			Transferring: transferring,
		})
	}
	return st
}

// RecoverCheck returns an error that wraps ErrRejected when this node cannot
// be the only copy of every shard of tbl.  each replica must exist, must not
// be broken, must have no state transfer running, and as a follower must
// have applied every record it received.  the table can still list a broken
// follower in sync when Raft has no leader, and a recovery from it loses
// the state of the shard.  a replica that saw a higher term than recovery
// gives it refuses to become primary, so that shard would stay closed.
func (n *Node) RecoverCheck(tbl *Table) error {
	var bad []string
	for i, row := range tbl.Shards {
		r := n.replica(i)
		if r == nil {
			bad = append(bad, fmt.Sprintf("%d (no replica)", i))
			continue
		}
		r.mu.Lock()
		mode, transferring, term := r.mode, r.transferring, r.term
		r.mu.Unlock()
		applied, last := r.applied.Load(), r.lastLSN.Load()
		recoveryTerm := row.Term + 1
		switch {
		case mode == modeBroken:
			bad = append(bad, fmt.Sprintf("%d (broken)", i))
		case transferring:
			bad = append(bad, fmt.Sprintf("%d (state transfer running)", i))
		case term > recoveryTerm:
			bad = append(bad, fmt.Sprintf("%d (replica term %d is higher than recovery term %d)", i, term, recoveryTerm))
		case mode == modeFollower && applied != last:
			bad = append(bad, fmt.Sprintf("%d (applied %d of %d records)", i, applied, last))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: node %q cannot be the only copy of shards %s", ErrRejected, n.cfg.Name, strings.Join(bad, ", "))
	}
	return nil
}

// role is the name of the mode in ReplicaStatus.Role.
func (m replicaMode) role() string {
	switch m {
	case modePrimary:
		return "primary"
	case modeDeposed:
		return "deposed"
	case modeBroken:
		return "broken"
	}
	return "follower"
}

// ShardDebug is one replica of a node as an operator sees it.  each part is
// read under its own lock, so two parts can come from different moments.
type ShardDebug struct {
	ReplicaStatus
	// Term is the highest term the replica has seen, from the table or from
	// a Fence.
	Term    uint64
	Nonce   uint32
	Version uint64
	Row     ShardRow
	Tail    TailDebug
	// Replicator is set while the replica has a replicator, which is while
	// it is the primary.
	Replicator *ReplicatorDebug `json:",omitempty"`
	// Follower is set while the replica follows a primary.
	Follower *FollowerDebug `json:",omitempty"`
	Manager  ManagerDebug
}

// TailDebug is the tail of one replica.
type TailDebug struct {
	// FirstLSN is the lowest LSN the tail can send.  NextLSN is the LSN
	// after its last record.
	FirstLSN uint64
	NextLSN  uint64
	Records  int
	Chunks   int
	// Bytes is what the tail counts against MaxBytes.
	Bytes    int
	MaxBytes int
	Window   time.Duration
	// OldestAge is the age of the oldest chunk.  a chunk older than Window
	// leaves the tail at the next append or report.
	OldestAge time.Duration
}

// ReplicatorDebug is the primary side of one shard.
type ReplicatorDebug struct {
	Term uint64
	// Epoch is the epoch of the row the replicator acts on.
	Epoch   uint64
	LastLSN uint64
	// Pending is the number of drain cycles whose records wait for an
	// acknowledgement.  PendingTwo of them are acknowledged at level two.
	Pending    int
	PendingTwo int
	// OldestPending is how long the oldest of them has waited.
	OldestPending time.Duration
	Stopped       bool
	// Followers is every replica of the row, every connected follower and
	// every follower the replicator has state for, sorted by name.
	Followers []ReplicaFollowerDebug
}

// ReplicaFollowerDebug is one follower as its primary sees it.
type ReplicaFollowerDebug struct {
	Node      string
	InSync    bool
	Connected bool
	// Acked is the last LSN the follower acknowledged on its newest stream.
	Acked uint64
	// Silent is the time since the follower last acknowledged or last had
	// every record.  an in-sync follower that is behind and silent for
	// AckTimeout leaves the in-sync set.
	Silent time.Duration
	// Next is the LSN the sender sends next.  Ready is false until a
	// follower that takes the whole state has acknowledged it.
	Next     uint64
	Ready    bool
	Transfer bool
	// Broken is true when the stream of an in-sync follower broke.
	Broken bool
	// Expanding is true while the primary waits on the follower before it
	// enters the in-sync set.  the primary proposes ExpandInSync when the
	// follower has ExpandTarget.
	Expanding      bool
	ExpandTarget   uint64
	ExpandProposed bool
}

// FollowerDebug is the follower side of one shard.
type FollowerDebug struct {
	Primary string
	Term    uint64
	// Connected is true while the follower has an open stream to the
	// primary.
	Connected bool
}

// ManagerDebug is the clock of a shard's manager and its idempotency
// records.
type ManagerDebug struct {
	NowMS int64
	// IdempotencyEndMS is when every acquire and extend idempotency record
	// in the manager has expired.
	IdempotencyEndMS int64
}

// ShardDebug returns the state of this node's replica of a shard.  it is
// false when the node has no replica of the shard.
func (n *Node) ShardDebug(shard int) (ShardDebug, bool) {
	r := n.replica(shard)
	if r == nil {
		return ShardDebug{}, false
	}
	now := time.Now()
	r.mu.Lock()
	d := ShardDebug{
		ReplicaStatus: ReplicaStatus{
			Shard:        r.shard,
			Role:         r.mode.role(),
			Transferring: r.transferring,
		},
		Term:    r.term,
		Nonce:   r.nonce,
		Version: r.version,
		Row:     r.row,
	}
	fol, rep := r.fol, r.rep
	r.mu.Unlock()
	d.Open = r.open.Load()
	d.LastLSN = r.lastLSN.Load()
	d.AppliedLSN = r.applied.Load()
	d.Tail = r.tail.debug(now)
	if rep != nil {
		d.Replicator = rep.debug(now)
	}
	if fol != nil {
		fol.mu.Lock()
		d.Follower = &FollowerDebug{
			Primary:   fol.primary,
			Term:      fol.term,
			Connected: fol.s != nil,
		}
		fol.mu.Unlock()
	}
	if mgr := r.mgr.Load(); mgr != nil {
		d.Manager = ManagerDebug{
			NowMS:            mgr.NowMS(),
			IdempotencyEndMS: mgr.IdempotencyEnd(),
		}
	}
	return d, true
}

// TopK returns rolling heavy-hitter, unique-key, and live active-set statistics
// for open primary shards on this node, along with the number of shards queried.
//
// When shard >= 0, only that shard is queried (returning ErrNotPrimary if this
// node is not its open primary).  When shard < 0 and opts.AccountID is non-nil,
// only the shard owning opts.AccountID is queried.  Otherwise, all open primary
// shards on this node are queried and merged via memory.MergeTopK.
func (n *Node) TopK(opts memory.TopKOptions, shard int) (memory.TopKSnapshot, int, error) {
	if shard >= 0 {
		mgr, err := n.Primary(shard)
		if err != nil {
			return memory.TopKSnapshot{}, 0, err
		}
		return mgr.TopK(opts), 1, nil
	}
	if opts.AccountID != uuid.Nil {
		tbl := n.table.Load()
		s := tbl.ShardOf(opts.AccountID)
		if s < 0 {
			return memory.TopKSnapshot{}, 0, nil
		}
		mgr, err := n.Primary(s)
		if err != nil {
			return memory.TopKSnapshot{}, 0, err
		}
		return mgr.TopK(opts), 1, nil
	}

	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return memory.TopKSnapshot{}, 0, nil
	}
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()

	var snaps []memory.TopKSnapshot
	for _, r := range replicas {
		if !r.open.Load() {
			continue
		}
		if mgr := r.mgr.Load(); mgr != nil {
			snaps = append(snaps, mgr.TopK(opts))
		}
	}
	return memory.MergeTopK(snaps, opts.TopN), len(snaps), nil
}

// InspectAccount returns the live counter state for opts.AccountID (optionally
// narrowed to opts.FunctionID) on the shard that owns opts.AccountID, along
// with the shard number.  Returns ErrNotPrimary if this node is not the open
// primary of that shard.
func (n *Node) InspectAccount(opts memory.AccountInspectOptions) (memory.AccountInspectSnapshot, int, error) {
	if opts.AccountID == uuid.Nil {
		return memory.AccountInspectSnapshot{}, -1, errors.New("cluster: account_id is required")
	}
	tbl := n.table.Load()
	shard := tbl.ShardOf(opts.AccountID)
	if shard < 0 {
		return memory.AccountInspectSnapshot{}, -1, errors.New("cluster: table has no shards")
	}
	mgr, err := n.Primary(shard)
	if err != nil {
		return memory.AccountInspectSnapshot{}, shard, err
	}
	return mgr.InspectAccount(opts), shard, nil
}

// ShardSummary is a compact per-shard health, replication, and load summary
// for one open primary shard on a node.
type ShardSummary struct {
	Shard             int     `json:"shard"`
	Node              string  `json:"node"`
	Open              bool    `json:"open"`
	Term              uint64  `json:"term"`
	Epoch             uint64  `json:"epoch"`
	InSync            int     `json:"in_sync"`
	Replicas          int     `json:"replicas"`
	WindowSeconds     float64 `json:"window_seconds"`
	EstRPS            float64 `json:"est_rps"`
	EstLimitedRPS     float64 `json:"est_limited_rps"`
	RollingUniqueKeys uint64  `json:"rolling_unique_keys"`
	LiveLeases        int64   `json:"live_leases"`
	LiveSets          int64   `json:"live_sets"`
	LiveSemaphores    int64   `json:"live_semaphores"`
	LiveGCRA          int64   `json:"live_gcra"`
	TailBytes         int     `json:"tail_bytes"`
	TailRecords       int     `json:"tail_records"`
	Pending           int     `json:"pending"`
	MaxLag            uint64  `json:"max_lag"`
}

// ShardsSummary returns a ShardSummary for every open primary shard on this
// node, sorted by shard ID.
func (n *Node) ShardsSummary() []ShardSummary {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()

	sort.Slice(replicas, func(i, j int) bool { return replicas[i].shard < replicas[j].shard })

	now := time.Now()
	out := make([]ShardSummary, 0, len(replicas))
	for _, r := range replicas {
		if !r.open.Load() {
			continue
		}
		r.mu.Lock()
		if r.closed || r.mode != modePrimary {
			r.mu.Unlock()
			continue
		}
		term := r.term
		row := r.row
		rep := r.rep
		r.mu.Unlock()

		s := ShardSummary{
			Shard:    r.shard,
			Node:     n.cfg.Name,
			Open:     r.open.Load(),
			Term:     term,
			Epoch:    row.Epoch,
			InSync:   len(row.InSync),
			Replicas: len(row.Replicas),
		}

		td := r.tail.debug(now)
		s.TailBytes = td.Bytes
		s.TailRecords = td.Records

		if rep != nil {
			rep.mu.Lock()
			s.Pending = len(rep.pending)
			var maxLag uint64
			for _, peer := range rep.row.InSync {
				if peer == n.cfg.Name {
					continue
				}
				ack := rep.acks[peer]
				if rep.lastLSN > ack {
					if lag := rep.lastLSN - ack; lag > maxLag {
						maxLag = lag
					}
				}
			}
			s.MaxLag = maxLag
			rep.mu.Unlock()
		}

		if mgr := r.mgr.Load(); mgr != nil {
			ms := mgr.ShardMetricsSummary()
			s.WindowSeconds = ms.WindowSeconds
			s.EstRPS = ms.EstRPS
			s.EstLimitedRPS = ms.EstLimitedRPS
			s.RollingUniqueKeys = ms.RollingUniqueKeys
			s.LiveLeases = ms.LiveLeases
			s.LiveSets = ms.LiveSets
			s.LiveSemaphores = ms.LiveSemaphores
			s.LiveGCRA = ms.LiveGCRA
		}

		out = append(out, s)
	}
	return out
}

func (t *tail) debug(now time.Time) TailDebug {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := TailDebug{
		FirstLSN: t.firstLocked(),
		NextLSN:  t.next,
		Chunks:   t.n,
		Bytes:    t.bytes,
		MaxBytes: t.maxBytes,
		Window:   t.window,
	}
	for i := range t.n {
		d.Records += t.chunk(i).count
	}
	if t.n > 0 {
		d.OldestAge = now.Sub(t.chunk(0).at)
	}
	return d
}

func (rp *replicator) debug(now time.Time) *ReplicatorDebug {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	d := &ReplicatorDebug{
		Term:       rp.term,
		Epoch:      rp.row.Epoch,
		LastLSN:    rp.lastLSN,
		Pending:    len(rp.pending),
		PendingTwo: rp.twoDone,
		Stopped:    rp.stopped,
	}
	if len(rp.pending) > 0 {
		d.OldestPending = now.Sub(rp.pending[0].at)
	}
	names := map[string]bool{}
	for _, node := range rp.row.Replicas {
		names[node] = true
	}
	for node := range rp.broken {
		names[node] = true
	}
	for node := range rp.conns {
		names[node] = true
	}
	for node := range rp.acks {
		names[node] = true
	}
	for node := range rp.expanding {
		names[node] = true
	}
	delete(names, rp.r.n.cfg.Name)
	for _, node := range slices.Sorted(maps.Keys(names)) {
		f := ReplicaFollowerDebug{
			Node:   node,
			InSync: slices.Contains(rp.row.InSync, node),
			Acked:  rp.acks[node],
			Broken: rp.broken[node],
		}
		if at, ok := rp.progress[node]; ok {
			f.Silent = now.Sub(at)
		}
		if fc := rp.conns[node]; fc != nil {
			f.Connected = true
			f.Next = fc.next
			f.Ready = fc.ready
			f.Transfer = fc.transfer
		}
		if ex := rp.expanding[node]; ex != nil {
			f.Expanding = true
			f.ExpandTarget = ex.target
			f.ExpandProposed = ex.proposed
		}
		d.Followers = append(d.Followers, f)
	}
	return d
}

// Drain is the planned stop.  it moves every primary seat this node has to
// an in-sync follower and takes the node out of every in-sync set, so a
// Close after it loses nothing and stalls nobody.  the node starts no new
// follower stream afterwards.
func (n *Node) Drain(ctx context.Context) error {
	n.draining.Store(true)
	n.mu.Lock()
	replicas := make([]*replica, 0, len(n.replicas))
	for _, r := range n.replicas {
		replicas = append(replicas, r)
	}
	n.mu.Unlock()
	sort.Slice(replicas, func(i, j int) bool { return replicas[i].shard < replicas[j].shard })

	var errs []error
	for _, r := range replicas {
		if err := r.movePrimary(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	for _, r := range replicas {
		if err := r.leaveInSync(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close stops the node at once.  it proposes nothing, so the rest of the
// cluster sees the same as after a crash.
func (n *Node) Close() error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	replicas := n.replicas
	n.mu.Unlock()

	n.cancel()
	if n.listener != nil {
		_ = n.listener.Close()
	}
	// the replica goroutines end first, so none of them swaps a manager in
	// after its replica was closed.
	n.wg.Wait()
	for _, r := range replicas {
		r.close()
	}
	return nil
}
