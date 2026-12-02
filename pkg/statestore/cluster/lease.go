package cluster

import (
	"maps"
	"sync"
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
type LeaseTracker struct {
	mu       sync.Mutex
	hasLease bool
	expiry   time.Duration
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
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.hasLease || candidate > l.expiry {
		l.expiry = candidate
		l.hasLease = true
	}
}

// Valid reports whether the lease is currently active at nowMono.
func (l *LeaseTracker) Valid(nowMono time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hasLease && nowMono < l.expiry
}

// Remaining returns the remaining monotonic lease duration at nowMono, or 0 if
// the lease is absent or expired.
func (l *LeaseTracker) Remaining(nowMono time.Duration) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.hasLease || nowMono >= l.expiry {
		return 0
	}
	return l.expiry - nowMono
}

// Expiry returns the tracked monotonic expiry instant and whether a lease is held.
func (l *LeaseTracker) Expiry() (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.expiry, l.hasLease
}

// Revoke immediately invalidates the lease.
func (l *LeaseTracker) Revoke() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hasLease = false
	l.expiry = 0
}

// CoordinatorLeaseBook tracks per-node lease bounds and leadership grace
// windows on the coordinator leader using monotonic time.
type CoordinatorLeaseBook struct {
	mu                sync.Mutex
	leaseTTL          time.Duration
	maxDrift          time.Duration
	leaderGraceUntil  time.Duration
	grantedUntil      map[string]time.Duration
	reports           map[string]NodeReportState
	promoting         map[string]int
	renewalBlockedTil map[string]time.Duration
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
		leaseTTL:          leaseTTL,
		maxDrift:          maxDrift,
		grantedUntil:      map[string]time.Duration{},
		reports:           map[string]NodeReportState{},
		promoting:         map[string]int{},
		renewalBlockedTil: map[string]time.Duration{},
	}
}

// LeaseTTL returns the configured lease duration.
func (b *CoordinatorLeaseBook) LeaseTTL() time.Duration {
	return b.leaseTTL
}

// MaxDrift returns the configured clock-drift margin.
func (b *CoordinatorLeaseBook) MaxDrift() time.Duration {
	return b.maxDrift
}

// OnBecomeLeader clears stale reports from any prior term and starts a
// leadership grace window lasting leaseTTL + maxDrift from nowMono. No new
// primary may be elected before the grace window elapses because the previous
// leader may have granted leases just before losing leadership.
func (b *CoordinatorLeaseBook) OnBecomeLeader(nowMono time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reports = map[string]NodeReportState{}
	b.grantedUntil = map[string]time.Duration{}
	b.promoting = map[string]int{}
	b.renewalBlockedTil = map[string]time.Duration{}
	b.leaderGraceUntil = nowMono + b.leaseTTL + b.maxDrift
}

// OnLoseLeadership drops volatile report and lease state when this node is no
// longer the coordinator leader.
func (b *CoordinatorLeaseBook) OnLoseLeadership() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reports = map[string]NodeReportState{}
	b.grantedUntil = map[string]time.Duration{}
	b.promoting = map[string]int{}
	b.renewalBlockedTil = map[string]time.Duration{}
}

// RecordReport records a node heartbeat acknowledged at leader monotonic time
// nowMono and returns the conservative upper bound until which the node may
// still consider its lease valid, along with whether a fresh lease renewal was
// granted. Stale out-of-order reports (older SentMono for the same BootID) are
// ignored, and nodes with an in-flight promotion over them do not have their
// lease extended.
func (b *CoordinatorLeaseBook) RecordReport(rep NodeReport, nowMono time.Duration) (time.Duration, bool) {
	cloned := cloneNodeReport(rep)
	b.mu.Lock()
	defer b.mu.Unlock()

	prev, hasPrev := b.reports[rep.NodeID]
	if hasPrev && prev.Report.BootID == rep.BootID && rep.SentMono < prev.Report.SentMono {
		return b.grantedUntil[rep.NodeID], false
	}

	if hasPrev && nowMono < prev.ReceivedMono {
		nowMono = prev.ReceivedMono
	}

	if b.promoting[rep.NodeID] > 0 || nowMono < b.renewalBlockedTil[rep.NodeID] {
		granted := b.grantedUntil[rep.NodeID]
		b.reports[rep.NodeID] = NodeReportState{
			Report:           cloned,
			ReceivedMono:     nowMono,
			GrantedUntilMono: granted,
		}
		return granted, false
	}
	delete(b.renewalBlockedTil, rep.NodeID)

	granted := nowMono + b.leaseTTL + b.maxDrift
	if prevGranted, ok := b.grantedUntil[rep.NodeID]; ok && granted < prevGranted {
		granted = prevGranted
	}
	b.grantedUntil[rep.NodeID] = granted
	b.reports[rep.NodeID] = NodeReportState{
		Report:           cloned,
		ReceivedMono:     nowMono,
		GrantedUntilMono: granted,
	}
	return granted, true
}

// BeginPromotion atomically checks whether promoting over oldPrimary is safe at
// nowMono and, if so, blocks concurrent lease renewals for oldPrimary until
// EndPromotion is called.
func (b *CoordinatorLeaseBook) BeginPromotion(oldPrimary string, nowMono time.Duration, fenced bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.canPromoteOverLocked(oldPrimary, nowMono, fenced) {
		return false
	}
	if oldPrimary != "" {
		b.promoting[oldPrimary]++
	}
	return true
}

// EndPromotion releases a promotion guard acquired by BeginPromotion.
func (b *CoordinatorLeaseBook) EndPromotion(oldPrimary string) {
	if oldPrimary == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := b.promoting[oldPrimary]; n > 1 {
		b.promoting[oldPrimary] = n - 1
	} else {
		delete(b.promoting, oldPrimary)
	}
}

// BlockRenewalUntil suppresses fresh lease renewals for nodeID until leader
// monotonic time reaches untilMono.
func (b *CoordinatorLeaseBook) BlockRenewalUntil(nodeID string, untilMono time.Duration) {
	if nodeID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if prev, ok := b.renewalBlockedTil[nodeID]; !ok || untilMono > prev {
		b.renewalBlockedTil[nodeID] = untilMono
	}
}

// LeaderGraceUntil returns the monotonic instant after which this leader may
// safely elect primaries.
func (b *CoordinatorLeaseBook) LeaderGraceUntil() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.leaderGraceUntil
}

// GrantedUntil returns the tracked lease upper bound for nodeID.
func (b *CoordinatorLeaseBook) GrantedUntil(nodeID string) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.grantedUntil[nodeID]
	return t, ok
}

// CanPromoteOver reports whether it is safe at nowMono to promote a new primary
// over oldPrimary. Promotion requires the leader grace window to have elapsed
// and either explicit fencing confirmation or expiration of oldPrimary's
// granted lease window.
func (b *CoordinatorLeaseBook) CanPromoteOver(oldPrimary string, nowMono time.Duration, fenced bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.canPromoteOverLocked(oldPrimary, nowMono, fenced)
}

func (b *CoordinatorLeaseBook) canPromoteOverLocked(oldPrimary string, nowMono time.Duration, fenced bool) bool {
	if nowMono < b.leaderGraceUntil {
		return false
	}
	if oldPrimary == "" || fenced {
		return true
	}
	granted, ok := b.grantedUntil[oldPrimary]
	if !ok {
		return true
	}
	return nowMono >= granted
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
