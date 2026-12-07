package raftcoord

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	metricsPkgName         = "statestore_raftcoord"
	metricsPrefix          = "statestore_raftcoord_"
	defaultMetricsInterval = time.Second
)

var raftApplyDurationBoundaries = []float64{
	1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 5000, 10_000,
}

type eventSpec struct {
	name string
	desc string
	tag1 string
	tag2 string
}

type eventKey struct {
	spec   *eventSpec
	v1, v2 string
}

// eventCounters batches coordinator counter increments by metric and fixed
// low-cardinality tag values until Flush sends them to pkg/telemetry/metrics.
type eventCounters struct {
	mu sync.Mutex
	m  map[eventKey]int64
}

func (e *eventCounters) Inc(spec *eventSpec, v1, v2 string) {
	e.Add(spec, 1, v1, v2)
}

func (e *eventCounters) Add(spec *eventSpec, n int64, v1, v2 string) {
	if spec == nil || n == 0 {
		return
	}
	e.mu.Lock()
	if e.m == nil {
		e.m = map[eventKey]int64{}
	}
	e.m[eventKey{spec: spec, v1: v1, v2: v2}] += n
	e.mu.Unlock()
}

func (e *eventCounters) Flush(ctx context.Context) {
	e.mu.Lock()
	m := e.m
	e.m = nil
	e.mu.Unlock()

	for k, n := range m {
		var tags map[string]any
		if k.spec.tag1 != "" || k.spec.tag2 != "" {
			tags = make(map[string]any, 2)
			if k.spec.tag1 != "" {
				tags[k.spec.tag1] = k.v1
			}
			if k.spec.tag2 != "" {
				tags[k.spec.tag2] = k.v2
			}
		}
		metrics.RecordCounterMetric(ctx, n, metrics.CounterOpt{
			PkgName:     metricsPkgName,
			MetricName:  metricsPrefix + k.spec.name,
			Description: k.spec.desc,
			Tags:        tags,
		})
	}
}

var (
	evLeaderChanges = &eventSpec{
		name: "raft_leader_changes_total",
		desc: "Times this coordinator gained or lost Raft leadership, tagged by kind",
		tag1: "kind",
	}
	evApplies = &eventSpec{
		name: "raft_applies_total",
		desc: "Commands appended to the Raft log on the leader, tagged by status",
		tag1: "status",
	}
	evProposals = &eventSpec{
		name: "table_proposals_total",
		desc: "Routing table commands proposed to this coordinator, tagged by kind and status",
		tag1: "kind",
		tag2: "status",
	}
	evCommands = &eventSpec{
		name: "table_commands_total",
		desc: "Routing table commands applied from the Raft log by the FSM, tagged by kind and result",
		tag1: "kind",
		tag2: "result",
	}
	evReports = &eventSpec{
		name: "reports_total",
		desc: "Node heartbeat reports handled by this coordinator, tagged by status",
		tag1: "status",
	}
	evMembership = &eventSpec{
		name: "raft_membership_changes_total",
		desc: "Raft membership changes executed by this leader, tagged by kind and result",
		tag1: "kind",
		tag2: "result",
	}
	evDiscovery = &eventSpec{
		name: "discovery_rounds_total",
		desc: "Seed discovery rounds executed while unclustered, tagged by result",
		tag1: "result",
	}
)

type coordMetrics struct {
	events eventCounters
}

func (m *coordMetrics) recordApplyDuration(ctx context.Context, d time.Duration) {
	metrics.RecordIntHistogramMetric(ctx, d.Milliseconds(), metrics.HistogramOpt{
		PkgName:     metricsPkgName,
		MetricName:  metricsPrefix + "raft_apply_duration",
		Description: "Duration in milliseconds of Raft Apply calls on the leader",
		Unit:        "ms",
		Boundaries:  raftApplyDurationBoundaries,
	})
}

var raftRoles = []raft.RaftState{raft.Follower, raft.Candidate, raft.Leader, raft.Shutdown}

// roleOf maps a HashiCorp Raft state to its fixed metric tag value.
func roleOf(s raft.RaftState) string {
	switch s {
	case raft.Follower:
		return "follower"
	case raft.Candidate:
		return "candidate"
	case raft.Leader:
		return "leader"
	default:
		return "shutdown"
	}
}

func resultOf(err error) string {
	if err == nil {
		return "ok"
	}
	return "error"
}

func applyStatusOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, cluster.ErrNotLeader):
		return "not_leader"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "failed"
	}
}

func proposeStatusOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, cluster.ErrNotLeader):
		return "not_leader"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, cluster.ErrInvalidCommand),
		errors.Is(err, cluster.ErrEpochMismatch),
		errors.Is(err, cluster.ErrStaleCandidateTerm),
		errors.Is(err, cluster.ErrClockSkewTooHigh),
		errors.Is(err, cluster.ErrCircuitBreakerOpen),
		errors.Is(err, cluster.ErrShardNotFound),
		errors.Is(err, cluster.ErrNodeNotFound),
		errors.Is(err, cluster.ErrAlreadyExists):
		return "rejected"
	default:
		return "failed"
	}
}

func reportStatusOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, cluster.ErrNotLeader):
		return "not_leader"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "failed"
	}
}

// leaderGauges summarizes node liveness and shard primary health computed on
// the active Raft leader after its leadership grace window elapses.
type leaderGauges struct {
	live           int64
	dead           int64
	removed        int64
	withoutPrimary int64
	reportAgeMax   time.Duration
}

// computeLeaderGauges returns zeros on non-leaders and while a newly elected
// leader is still within its leadership grace window.
func (c *RaftCoordinator) computeLeaderGauges(nowMono time.Duration) leaderGauges {
	var g leaderGauges
	c.leaderMu.Lock()
	_, active := c.activeLeaderTerm()
	if !active || c.leases == nil {
		c.leaderMu.Unlock()
		return g
	}
	snap := c.leases.Snapshot()
	leaderSince := c.leaderSinceMono
	c.leaderMu.Unlock()
	if !snap.IsLeader || nowMono < snap.GraceUntil {
		return g
	}

	tbl := c.Table()
	reports := snap.Reports
	liveNodes := make(map[string]bool, len(tbl.Nodes))

	for id, row := range tbl.Nodes {
		if row.Removed {
			g.removed++
			continue
		}
		since := leaderSince
		isLive := false
		if rep, ok := reports[id]; ok && (row.BootID == "" || rep.Report.BootID == row.BootID) {
			since = rep.ReceivedMono
			if nowMono < rep.GrantedUntilMono {
				isLive = true
			}
		}
		if nowMono > since {
			g.reportAgeMax = max(g.reportAgeMax, nowMono-since)
		}
		if isLive {
			g.live++
			liveNodes[id] = true
		} else {
			g.dead++
		}
	}

	for _, sr := range tbl.Shards {
		if sr.Primary == "" || !liveNodes[sr.Primary] {
			g.withoutPrimary++
		}
	}
	return g
}

// FlushMetrics emits the coordinator's current gauges and buffered counter
// deltas immediately.
func (c *RaftCoordinator) FlushMetrics(ctx context.Context) {
	c.mu.Lock()
	open := !c.closed
	c.mu.Unlock()
	c.flushMetrics(ctx, open)
}

func (c *RaftCoordinator) flushMetrics(ctx context.Context, open bool) {
	recordGauge := func(name, desc, unit string, val int64, tags map[string]any) {
		metrics.RecordGaugeMetric(ctx, val, metrics.GaugeOpt{
			PkgName:     metricsPkgName,
			MetricName:  metricsPrefix + name,
			Description: desc,
			Unit:        unit,
			Tags:        tags,
		})
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}

	now := time.Now()
	state := raft.Shutdown
	var (
		leaderKnown bool
		term        int64
		commitLag   int64
		lastContact int64
		voters      int64
		nonvoters   int64
	)
	if open && c.raft != nil {
		c.pruneRemovedState(c.clock.MonoNow())
		state = c.raft.State()
		_, id := c.raft.LeaderWithID()
		leaderKnown = id != ""
		term = int64(c.raft.CurrentTerm())
		if commit, applied := c.raft.CommitIndex(), c.raft.AppliedIndex(); commit > applied {
			commitLag = int64(commit - applied)
		}
		if at := c.raft.LastContact(); state != raft.Leader && !at.IsZero() {
			if delta := now.Sub(at); delta > 0 {
				lastContact = delta.Milliseconds()
			}
		}
		if f := c.raft.GetConfiguration(); f.Error() == nil {
			for _, s := range f.Configuration().Servers {
				if s.Suffrage == raft.Voter {
					voters++
				} else {
					nonvoters++
				}
			}
		}
	}

	recordGauge("raft_leader", "1 while this coordinator is the active Raft leader", "", b2i(open && c.IsLeader()), nil)
	recordGauge("raft_leader_known", "1 while this coordinator knows a Raft leader", "", b2i(leaderKnown), nil)
	for _, role := range raftRoles {
		recordGauge("raft_role", "1 for the current Raft state of this coordinator, tagged by role", "", b2i(role == state), map[string]any{"role": roleOf(role)})
	}
	recordGauge("raft_term", "Current Raft term known by this coordinator", "", term, nil)
	recordGauge("raft_commit_lag", "Committed Raft log entries not yet applied by the local FSM", "", commitLag, nil)
	recordGauge("raft_last_contact", "Milliseconds since last contact from the Raft leader, 0 on the leader", "ms", lastContact, nil)
	recordGauge("raft_voters", "Number of voting servers in the local Raft configuration", "", voters, nil)
	recordGauge("raft_nonvoters", "Number of non-voting servers in the local Raft configuration", "", nonvoters, nil)

	tbl := c.Table()
	var tableVersion int64
	if tbl != nil {
		tableVersion = int64(tbl.Version)
	}
	recordGauge("table_version", "Version of the latest committed routing table", "", tableVersion, nil)

	var g leaderGauges
	if open {
		g = c.computeLeaderGauges(c.clock.MonoNow())
	}
	recordGauge("leader_live_nodes", "Registered nodes with an active lease on the Raft leader", "", g.live, nil)
	recordGauge("leader_dead_nodes", "Registered non-removed nodes without an active lease on the Raft leader", "", g.dead, nil)
	recordGauge("leader_removed_nodes", "Removed nodes in the routing table, on the Raft leader", "", g.removed, nil)
	recordGauge("leader_shards_without_primary", "Shards without a live primary, on the Raft leader", "", g.withoutPrimary, nil)
	recordGauge("leader_report_age_max", "Age in milliseconds of the oldest last report of a registered node, on the Raft leader", "ms", g.reportAgeMax.Milliseconds(), nil)

	c.metrics.events.Flush(ctx)
}

func (c *RaftCoordinator) metricsLoop() {
	defer c.bgWG.Done()
	interval := c.cfg.MetricsInterval
	if interval <= 0 {
		interval = defaultMetricsInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.flushMetrics(c.ctx, true)
		}
	}
}
