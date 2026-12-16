package cluster

import (
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultLeaseTTL is the monotonic lease duration granted to a node on each
	// acknowledged coordinator heartbeat report.
	DefaultLeaseTTL = 1500 * time.Millisecond
	// DefaultMaxLeaseDrift is the safety margin added to the coordinator's
	// tracked lease expiry to absorb bounded monotonic clock frequency drift.
	DefaultMaxLeaseDrift = 20 * time.Millisecond
)

// LeaseTracker tracks a primary replica's monotonic read/write lease.
// Renewal deadlines are anchored to the local monotonic timestamp captured
// before sending the Report RPC so delayed acknowledgements strictly shorten
// remaining lease time and never extend it.
//
// All operations are lock-free and safe for concurrent hot-path reads/writes.
// The single atomic word encodes "no lease" as 0 (making the zero value valid)
// and any active lease deadline d as int64(d) ^ math.MinInt64.
type LeaseTracker struct {
	state atomic.Int64
}

// NewLeaseTracker returns an initially unleased LeaseTracker.
func NewLeaseTracker() *LeaseTracker {
	return &LeaseTracker{}
}

// RecordRenewal updates the tracked lease expiry to reqStartMono + leaseTTL if
// that extends the current expiry. Non-positive leaseTTL values are ignored.
func (l *LeaseTracker) RecordRenewal(reqStartMono time.Duration, leaseTTL time.Duration) {
	if leaseTTL <= 0 {
		return
	}
	candidate := reqStartMono + leaseTTL
	if reqStartMono > 0 && candidate < reqStartMono {
		candidate = math.MaxInt64
	}
	if int64(candidate) == math.MinInt64 {
		candidate = math.MinInt64 + 1
	}
	nextRaw := int64(candidate) ^ math.MinInt64
	for {
		curRaw := l.state.Load()
		if curRaw != 0 && candidate <= time.Duration(curRaw^math.MinInt64) {
			return
		}
		if l.state.CompareAndSwap(curRaw, nextRaw) {
			return
		}
	}
}

// Valid reports whether the lease is currently active at nowMono.
func (l *LeaseTracker) Valid(nowMono time.Duration) bool {
	raw := l.state.Load()
	return raw != 0 && nowMono < time.Duration(raw^math.MinInt64)
}

// Remaining returns the remaining monotonic lease duration at nowMono, or 0 if
// the lease is absent or expired.
func (l *LeaseTracker) Remaining(nowMono time.Duration) time.Duration {
	raw := l.state.Load()
	if raw == 0 {
		return 0
	}
	expiry := time.Duration(raw ^ math.MinInt64)
	if nowMono >= expiry {
		return 0
	}
	return expiry - nowMono
}

// Expiry returns the tracked monotonic expiry instant and whether a lease is held.
func (l *LeaseTracker) Expiry() (time.Duration, bool) {
	raw := l.state.Load()
	if raw == 0 {
		return 0, false
	}
	return time.Duration(raw ^ math.MinInt64), true
}

// Revoke immediately invalidates the lease.
func (l *LeaseTracker) Revoke() {
	l.state.Store(0)
}

// CoordinatorLeaseBook tracks per-node lease bounds and leadership grace
// windows on the coordinator leader using monotonic time.
type CoordinatorLeaseBook struct {
	mu               sync.Mutex
	isLeader         bool
	leaderGen        uint64
	leaseTTL         time.Duration
	maxDrift         time.Duration
	becomeLeaderAt   time.Duration
	leaderGraceUntil time.Duration
	grantedUntil     map[string]time.Duration
	reports          map[string]NodeReportState
}

// NewCoordinatorLeaseBook creates a lease book with the given lease TTL and
// clock-drift safety margin. Zero values fall back to package defaults.
func NewCoordinatorLeaseBook(leaseTTL, maxDrift time.Duration) *CoordinatorLeaseBook {
	if leaseTTL <= 0 {
		leaseTTL = DefaultLeaseTTL
	}
	if maxDrift <= 0 {
		maxDrift = DefaultMaxLeaseDrift
	}
	return &CoordinatorLeaseBook{
		isLeader:     true,
		leaseTTL:     leaseTTL,
		maxDrift:     maxDrift,
		grantedUntil: map[string]time.Duration{},
		reports:      map[string]NodeReportState{},
	}
}

// SetBounds updates the lease TTL and drift bounds from an authoritative Table.
// If a leadership grace window is active, it extends leaderGraceUntil so a
// table with larger bounds than startup defaults never truncates the window.
func (b *CoordinatorLeaseBook) SetBounds(leaseTTL, maxDrift time.Duration) {
	b.mu.Lock()
	if leaseTTL > 0 {
		b.leaseTTL = leaseTTL
	}
	if maxDrift > 0 {
		b.maxDrift = maxDrift
	}
	if b.isLeader && b.leaderGraceUntil > 0 {
		b.leaderGraceUntil = max(b.leaderGraceUntil, b.becomeLeaderAt+b.leaseTTL+b.maxDrift)
	}
	b.mu.Unlock()
}

// LeaseTTL returns the configured lease duration.
func (b *CoordinatorLeaseBook) LeaseTTL() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.leaseTTL
}

// MaxDrift returns the configured clock-drift margin.
func (b *CoordinatorLeaseBook) MaxDrift() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.maxDrift
}

// OnBecomeLeader clears stale reports from any prior term and starts a
// leadership grace window lasting leaseTTL + maxDrift from nowMono. No new
// primary may be elected before the grace window elapses because the previous
// leader may have granted leases just before losing leadership.
func (b *CoordinatorLeaseBook) OnBecomeLeader(nowMono time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.isLeader = true
	b.leaderGen++
	b.reports = map[string]NodeReportState{}
	b.grantedUntil = map[string]time.Duration{}
	b.becomeLeaderAt = nowMono
	b.leaderGraceUntil = nowMono + b.leaseTTL + b.maxDrift
}

// OnLoseLeadership drops volatile report, lease, and grace-window state when
// this node is no longer the coordinator leader.
func (b *CoordinatorLeaseBook) OnLoseLeadership() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.isLeader = false
	b.leaderGen++
	b.reports = map[string]NodeReportState{}
	b.grantedUntil = map[string]time.Duration{}
	b.becomeLeaderAt = 0
	b.leaderGraceUntil = 0
}

// RecordReport validates rep against the committed routing table t, records
// the heartbeat at leader monotonic time nowMono, and returns the conservative
// upper bound until which the node may use a lease, whether the report was
// accepted, and the exact per-shard (shardID -> term) lease grants authorized
// by t. Reports from unknown, removed, or superseded-BootID processes and
// stale out-of-order reports are rejected without overwriting latest telemetry.
func (b *CoordinatorLeaseBook) RecordReport(t *Table, rep NodeReport, nowMono time.Duration) (time.Duration, bool, map[uint32]uint64) {
	cloned := cloneNodeReport(rep)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isLeader {
		return 0, false, nil
	}

	if t != nil && t.Version > 0 {
		node, ok := t.Nodes[rep.NodeID]
		if !ok || node.Removed {
			return b.grantedUntil[rep.NodeID], false, nil
		}
		if node.BootID != "" && rep.BootID != node.BootID {
			return b.grantedUntil[rep.NodeID], false, nil
		}
	}

	prev, hasPrev := b.reports[rep.NodeID]
	if hasPrev && prev.Report.BootID != "" && rep.BootID == "" {
		return b.grantedUntil[rep.NodeID], false, nil
	}
	if hasPrev && prev.Report.BootID == rep.BootID && rep.SentMono < prev.Report.SentMono {
		return b.grantedUntil[rep.NodeID], false, nil
	}

	if hasPrev && nowMono < prev.ReceivedMono {
		nowMono = prev.ReceivedMono
	}

	ttl := b.leaseTTL
	drift := b.maxDrift
	if t != nil && t.LeaseTTLMS > 0 {
		ttl = t.LeaseTTL()
	}
	if t != nil && t.MaxDriftMS > 0 {
		drift = t.MaxDrift()
	}

	granted := nowMono + ttl + drift
	if prevGranted, ok := b.grantedUntil[rep.NodeID]; ok && granted < prevGranted {
		granted = prevGranted
	}
	b.grantedUntil[rep.NodeID] = granted
	b.reports[rep.NodeID] = NodeReportState{
		Report:           cloned,
		ReceivedMono:     nowMono,
		GrantedUntilMono: granted,
	}

	var grantedShards map[uint32]uint64
	if t != nil && len(t.Shards) > 0 {
		for sid, sr := range t.Shards {
			if sr.Primary != rep.NodeID {
				continue
			}
			if sr.PrimaryBootID != "" && sr.PrimaryBootID != rep.BootID {
				continue
			}
			if grantedShards == nil {
				grantedShards = make(map[uint32]uint64)
			}
			grantedShards[sid] = sr.Term
		}
	}
	return granted, true, grantedShards
}

// LeaderGraceUntil returns the monotonic instant after which this leader may
// safely elect primaries. Returns 0 when no grace window is active.
func (b *CoordinatorLeaseBook) LeaderGraceUntil() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.leaderGraceUntil
}

// GraceState returns the active leader's grace deadline and true when this
// lease book is the leader.  When not leader it fails closed by returning
// (math.MaxInt64, false) so callers never mistake a cleared grace deadline for
// an elapsed grace window.
func (b *CoordinatorLeaseBook) GraceState() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isLeader {
		return math.MaxInt64, false
	}
	return b.leaderGraceUntil, true
}

// LeaseBookSnapshot is an atomic point-in-time snapshot of leader lease state.
type LeaseBookSnapshot struct {
	IsLeader   bool
	LeaderGen  uint64
	GraceUntil time.Duration
	Reports    map[string]NodeReportState
}

// Snapshot captures leadership status, grace deadline, and latest reports
// under a single lock acquisition. When not leader, GraceUntil is
// math.MaxInt64 and Reports is nil.
func (b *CoordinatorLeaseBook) Snapshot() LeaseBookSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isLeader {
		return LeaseBookSnapshot{
			IsLeader:   false,
			LeaderGen:  b.leaderGen,
			GraceUntil: math.MaxInt64,
		}
	}
	out := make(map[string]NodeReportState, len(b.reports))
	for id, st := range b.reports {
		st.Report = cloneNodeReport(st.Report)
		out[id] = st
	}
	return LeaseBookSnapshot{
		IsLeader:   true,
		LeaderGen:  b.leaderGen,
		GraceUntil: b.leaderGraceUntil,
		Reports:    out,
	}
}

// PruneRemoved deletes report and lease entries for nodes marked Removed in t
// once their tracked lease upper bound has elapsed at nowMono.
func (b *CoordinatorLeaseBook) PruneRemoved(t *Table, nowMono time.Duration) int {
	if t == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	pruned := 0
	for id, granted := range b.grantedUntil {
		row, ok := t.Nodes[id]
		if !ok || !row.Removed || nowMono < granted {
			continue
		}
		delete(b.grantedUntil, id)
		delete(b.reports, id)
		pruned++
	}
	for id := range b.reports {
		row, ok := t.Nodes[id]
		if !ok || !row.Removed {
			continue
		}
		if granted, hasGranted := b.grantedUntil[id]; !hasGranted || nowMono >= granted {
			delete(b.reports, id)
			pruned++
		}
	}
	return pruned
}

// GrantedUntil returns the tracked lease upper bound for nodeID.
func (b *CoordinatorLeaseBook) GrantedUntil(nodeID string) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.grantedUntil[nodeID]
	return t, ok
}

// LatestReports returns a defensive snapshot of the latest heartbeat state for
// each reporting node.
func (b *CoordinatorLeaseBook) LatestReports() map[string]NodeReportState {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]NodeReportState, len(b.reports))
	for id, st := range b.reports {
		st.Report = cloneNodeReport(st.Report)
		out[id] = st
	}
	return out
}

func cloneNodeReport(rep NodeReport) NodeReport {
	out := rep
	if rep.Shards != nil {
		out.Shards = make(map[uint32]ShardReport, len(rep.Shards))
		for id, sr := range rep.Shards {
			sr.FollowerAckP99US = maps.Clone(sr.FollowerAckP99US)
			out.Shards[id] = sr
		}
	}
	return out
}
