package cluster

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var (
	// ErrNotLeader is returned when a mutating or leader-only coordinator call
	// reaches a non-leader instance.
	ErrNotLeader = errors.New("cluster: not coordinator leader")
	// ErrEpochMismatch is returned when a shard command's ExpectedEpoch does
	// not match the shard's current epoch.
	ErrEpochMismatch = errors.New("cluster: shard epoch mismatch")
	// ErrStaleCandidateTerm is returned when CmdElectPrimary attempts to elect
	// a candidate whose highest durable WAL term is below MinCommittedTerm.
	ErrStaleCandidateTerm = errors.New("cluster: candidate term below min committed term")
	// ErrClockSkewTooHigh is returned when a run ULID timestamp or new epoch
	// start time violates clock-skew bounds relative to the Raft leader clock.
	ErrClockSkewTooHigh = errors.New("cluster: clock skew exceeds maximum allowed")
	// ErrCircuitBreakerOpen is returned when a latency-triggered ShrinkInSync
	// is blocked by the cluster RF=1 circuit breaker or AZ brownout guard.
	ErrCircuitBreakerOpen = errors.New("cluster: latency shrink blocked by circuit breaker")
	// ErrInvalidCommand is returned when a Table command fails validation.
	ErrInvalidCommand = errors.New("cluster: invalid command")
	// ErrShardNotFound is returned when a command references an unknown shard.
	ErrShardNotFound = errors.New("cluster: shard not found")
	// ErrNodeNotFound is returned when a command references an unknown node.
	ErrNodeNotFound = errors.New("cluster: node not found")
	// ErrAlreadyExists is returned when initializing an already initialized
	// table or adding an already-present member.
	ErrAlreadyExists = errors.New("cluster: already exists")
)

// ShardReport carries one replica's local WAL progress and health telemetry for
// a single shard.
type ShardReport struct {
	ShardID            uint32 `json:"shard_id"`
	Epoch              uint64 `json:"epoch"`
	Term               uint64 `json:"term"`
	LastTerm           uint64 `json:"last_term"`
	DurableLSN         uint64 `json:"durable_lsn"`
	AppliedLSN         uint64 `json:"applied_lsn"`
	CommittedLSN       uint64 `json:"committed_lsn"`
	PrefixHash         uint64 `json:"prefix_hash"`
	Role               string `json:"role"`
	Open               bool   `json:"open"`
	TermBarrierDurable bool   `json:"term_barrier_durable"`
	NeedsCatchup       bool   `json:"needs_catchup,omitempty"`
	// KeptData reports that this node keeps the replica's local files (and
	// private WAL copy) until a primary begins sending a full snapshot.
	KeptData bool `json:"kept_data,omitempty"`
	Stuck    bool `json:"stuck,omitempty"`
	// HasLocalData explicitly reports whether this replica currently holds
	// local shard data of its own (not freshly empty and not wiped for install).
	// Nil preserves backward compatibility with older nodes, falling back to
	// non-zero LSN/PrefixHash watermarks.
	HasLocalData     *bool             `json:"has_local_data,omitempty"`
	LocalApplyP99US  uint64            `json:"local_apply_p99_us"`
	DiskReadP99US    uint64            `json:"disk_read_p99_us"`
	QueueDepth       uint32            `json:"queue_depth"`
	FollowerAckP99US map[string]uint64 `json:"follower_ack_p99_us,omitempty"`
}

// LocalDataPresent reports whether sr indicates the replica currently holds
// local shard data of its own.
func (sr ShardReport) LocalDataPresent() bool {
	if sr.HasLocalData != nil {
		return *sr.HasLocalData
	}
	return sr.KeptData || sr.DurableLSN > 0 || sr.AppliedLSN > 0 || sr.CommittedLSN > 0 || sr.PrefixHash != 0
}

// NodeReport is sent periodically by each storage node to renew its monotonic
// lease and publish shard replication progress and latency metrics.
type NodeReport struct {
	NodeID            string                 `json:"node_id"`
	BootID            string                 `json:"boot_id"`
	SentMono          time.Duration          `json:"sent_mono"`
	KnownTableVersion uint64                 `json:"known_table_version,omitempty"`
	DiskFreeBytes     uint64                 `json:"disk_free_bytes"`
	DiskTotalBytes    uint64                 `json:"disk_total_bytes"`
	Shards            map[uint32]ShardReport `json:"shards,omitempty"`
}

// NodeReportState pairs a node's latest report with the leader's monotonic
// receipt timestamp and conservative lease expiry bound.
type NodeReportState struct {
	Report           NodeReport
	ReceivedMono     time.Duration
	GrantedUntilMono time.Duration
}

// EmptyPeerShardInfo describes another replica in a shard's routing table that
// currently reports having no local data of its own. The coordinator attaches
// these summaries to ReportReply so primaries enforce the A2 full-snapshot wipe
// admission limit without direct peer-to-peer gossip.
type EmptyPeerShardInfo struct {
	NodeID       string        `json:"node_id"`
	ReportAge    time.Duration `json:"report_age,omitempty"`
	LastReportMS int64         `json:"last_report_ms,omitempty"`
}

// ReportReply is returned by Coordinator.Report when a heartbeat is accepted.
type ReportReply struct {
	TableVersion    uint64                          `json:"table_version"`
	RaftLeaderNowMS int64                           `json:"raft_leader_now_ms"`
	LeaseTTL        time.Duration                   `json:"lease_ttl"`
	LeaderID        string                          `json:"leader_id"`
	Table           *Table                          `json:"table,omitempty"`
	GrantedShards   map[uint32]uint64               `json:"granted_shards,omitempty"`
	EmptyPeerShards map[uint32][]EmptyPeerShardInfo `json:"empty_peer_shards,omitempty"`
}

// ComputeEmptyPeerShards computes, for each shard where primaryNodeID is the
// current primary in t, all other table replicas whose latest valid node report
// indicates no local shard data, along with the report staleness age at nowMono.
func ComputeEmptyPeerShards(
	t *Table,
	primaryNodeID, primaryBootID string,
	nowMono time.Duration,
	leaderNowMS int64,
	reports map[string]NodeReportState,
) map[uint32][]EmptyPeerShardInfo {
	if t == nil || len(t.Shards) == 0 || len(reports) == 0 {
		return nil
	}
	var out map[uint32][]EmptyPeerShardInfo
	for sid, sr := range t.Shards {
		if sr.Primary != primaryNodeID {
			continue
		}
		if sr.PrimaryBootID != "" && sr.PrimaryBootID != primaryBootID {
			continue
		}
		var peers []EmptyPeerShardInfo
		for _, peerID := range sr.Replicas {
			if peerID == primaryNodeID {
				continue
			}
			node, hasNode := t.Nodes[peerID]
			if hasNode && node.Removed {
				continue
			}
			st, hasRep := reports[peerID]
			if !hasRep {
				continue
			}
			if hasNode && node.BootID != "" && st.Report.BootID != node.BootID {
				continue
			}
			peerSR, hasShard := st.Report.Shards[sid]
			if hasShard && peerSR.LocalDataPresent() {
				continue
			}
			age := max(nowMono-st.ReceivedMono, 0)
			var lastReportMS int64
			if leaderNowMS > 0 {
				lastReportMS = leaderNowMS - age.Milliseconds()
			}
			peers = append(peers, EmptyPeerShardInfo{
				NodeID:       peerID,
				ReportAge:    age,
				LastReportMS: lastReportMS,
			})
		}
		if len(peers) == 0 {
			continue
		}
		slices.SortFunc(peers, func(a, b EmptyPeerShardInfo) int {
			if c := cmp.Compare(a.ReportAge, b.ReportAge); c != 0 {
				return c
			}
			return cmp.Compare(a.NodeID, b.NodeID)
		})
		if out == nil {
			out = make(map[uint32][]EmptyPeerShardInfo)
		}
		out[sid] = peers
	}
	return out
}

// Coordinator is the control-plane handle used by storage nodes and the
// reconciliation controller to observe and mutate the routing table.
type Coordinator interface {
	Table() *Table
	Watch(ctx context.Context, afterVersion uint64) (*Table, error)
	Propose(ctx context.Context, cmd Command) (*Table, error)
	Report(ctx context.Context, rep NodeReport) (ReportReply, error)
	LatestReports() map[string]NodeReportState
	IsLeader() bool
	LeaderAddr() string
	LeaderGraceUntil() time.Duration
	Close() error
}

// MemCoordinatorConfig configures a deterministic in-memory Coordinator.
type MemCoordinatorConfig struct {
	Clock      sys.Clock
	LeaderID   string
	LeaderAddr string
	LeaseTTL   time.Duration
	MaxDrift   time.Duration
}

// MemCoordinator is an in-memory Coordinator driven entirely by an injected
// sys.Clock for unit tests and discrete-event simulation.
type MemCoordinator struct {
	clock      sys.Clock
	leaderID   string
	leaderAddr string
	leases     *CoordinatorLeaseBook

	mu       sync.Mutex
	table    *Table
	changed  chan struct{}
	isLeader bool
	closed   bool
	onApply  func(cmd Command, prev, next *Table)
}

// NewMemCoordinator creates an in-memory Coordinator acting as the active
// leader with default lease timings.
func NewMemCoordinator(clock sys.Clock) *MemCoordinator {
	return NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clock,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
	})
}

// NewMemCoordinatorWithConfig creates an in-memory Coordinator using cfg.
func NewMemCoordinatorWithConfig(cfg MemCoordinatorConfig) *MemCoordinator {
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	leaderID := cfg.LeaderID
	if leaderID == "" {
		leaderID = "mem-leader"
	}
	leaderAddr := cfg.LeaderAddr
	if leaderAddr == "" {
		leaderAddr = leaderID
	}
	leases := NewCoordinatorLeaseBook(cfg.LeaseTTL, cfg.MaxDrift)
	return &MemCoordinator{
		clock:      clk,
		leaderID:   leaderID,
		leaderAddr: leaderAddr,
		leases:     leases,
		table:      NewTable(),
		changed:    make(chan struct{}),
		isLeader:   true,
	}
}

// Table returns the latest committed immutable routing table.
func (c *MemCoordinator) Table() *Table {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.table
}

// GetAuthoritativeTable returns a linearizable snapshot of the committed
// routing table if this coordinator is the current leader, or ErrNotLeader.
func (c *MemCoordinator) GetAuthoritativeTable(ctx context.Context) (*Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, context.Canceled
	}
	if !c.isLeader {
		return nil, ErrNotLeader
	}
	return c.table, nil
}

// Watch blocks until the committed table version exceeds afterVersion, ctx is
// cancelled, or the coordinator is closed.
func (c *MemCoordinator) Watch(ctx context.Context, afterVersion uint64) (*Table, error) {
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

// SetOnApply registers an optional observer invoked synchronously in commit
// order whenever Propose commits a table transition. The callback must not
// re-enter the MemCoordinator.
func (c *MemCoordinator) SetOnApply(fn func(cmd Command, prev, next *Table)) {
	c.mu.Lock()
	c.onApply = fn
	c.mu.Unlock()
}

// Propose applies cmd deterministically to the routing table if this instance
// is the leader.
func (c *MemCoordinator) Propose(ctx context.Context, cmd Command) (*Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.isLeader {
		return nil, ErrNotLeader
	}
	if cmd.Type == CmdAddEpoch {
		// Always stamp the leader's wall clock so callers cannot bypass the
		// minimum epoch lead-time guard.
		if nowMS := c.clock.NowMS(); nowMS > 0 {
			cmd.LeaderNowMS = nowMS
		}
	}
	prev := c.table
	next, err := prev.Apply(cmd)
	if err != nil {
		return nil, err
	}
	c.table = next
	if next.LeaseTTLMS > 0 || next.MaxDriftMS > 0 {
		c.leases.SetBounds(next.LeaseTTL(), next.MaxDrift())
	}
	if c.onApply != nil {
		c.onApply(cmd, prev, next)
	}
	close(c.changed)
	c.changed = make(chan struct{})
	return next, nil
}

// Report records a node heartbeat in the monotonic lease book against the
// committed routing table and returns the leader wall-clock timestamp,
// table-gated per-shard lease grants, and updated table metadata.
func (c *MemCoordinator) Report(ctx context.Context, rep NodeReport) (ReportReply, error) {
	if err := ctx.Err(); err != nil {
		return ReportReply{}, err
	}
	nowMono := c.clock.MonoNow()
	leaderNowMS := c.clock.NowMS()
	c.mu.Lock()
	if c.closed || !c.isLeader {
		c.mu.Unlock()
		return ReportReply{}, ErrNotLeader
	}
	t := c.table
	_, leaseGranted, grantedShards := c.leases.RecordReport(t, rep, nowMono)
	var reports map[string]NodeReportState
	if leaseGranted && len(grantedShards) > 0 {
		reports = c.leases.LatestReports()
	}
	c.mu.Unlock()

	leaseTTL := time.Duration(0)
	if leaseGranted {
		if t != nil && t.LeaseTTLMS > 0 {
			leaseTTL = t.LeaseTTL()
		} else {
			leaseTTL = c.leases.LeaseTTL()
		}
	}

	var emptyPeerShards map[uint32][]EmptyPeerShardInfo
	if len(reports) > 0 {
		emptyPeerShards = ComputeEmptyPeerShards(t, rep.NodeID, rep.BootID, nowMono, leaderNowMS, reports)
	}

	reply := ReportReply{
		TableVersion:    t.Version,
		RaftLeaderNowMS: leaderNowMS,
		LeaseTTL:        leaseTTL,
		LeaderID:        c.leaderID,
		GrantedShards:   grantedShards,
		EmptyPeerShards: emptyPeerShards,
	}
	if rep.KnownTableVersion == 0 || rep.KnownTableVersion < t.Version {
		reply.Table = t
	}
	return reply, nil
}

// LatestReports returns a snapshot of the most recent node reports.
func (c *MemCoordinator) LatestReports() map[string]NodeReportState {
	return c.leases.LatestReports()
}

// IsLeader reports whether this coordinator instance currently is the leader.
func (c *MemCoordinator) IsLeader() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isLeader && !c.closed
}

// LeaderAddr returns the network address of the current leader.
func (c *MemCoordinator) LeaderAddr() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaderAddr
}

// LeaderGraceUntil returns the monotonic instant after which primary elections
// are permitted following a leadership change.
func (c *MemCoordinator) LeaderGraceUntil() time.Duration {
	return c.leases.LeaderGraceUntil()
}

// LeaseBook exposes the underlying CoordinatorLeaseBook for inspection in tests.
func (c *MemCoordinator) LeaseBook() *CoordinatorLeaseBook {
	return c.leases
}

// SetLeader toggles whether this in-memory coordinator acts as leader.
func (c *MemCoordinator) SetLeader(isLeader bool) {
	c.mu.Lock()
	wasLeader := c.isLeader
	c.isLeader = isLeader
	c.mu.Unlock()

	if isLeader && !wasLeader {
		c.leases.OnBecomeLeader(c.clock.MonoNow())
	} else if !isLeader && wasLeader {
		c.leases.OnLoseLeadership()
	}
}

// SimulateLeaderTurnover simulates a Raft leader failover: volatile reports are
// cleared and a fresh leaseTTL + maxDrift leadership grace window begins at the
// current monotonic clock instant.
func (c *MemCoordinator) SimulateLeaderTurnover() {
	c.mu.Lock()
	c.isLeader = true
	c.mu.Unlock()
	c.leases.OnBecomeLeader(c.clock.MonoNow())
}

// Close marks the coordinator closed and wakes any active Watch callers.
func (c *MemCoordinator) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.changed)
	}
	return nil
}
