package raftcoord

import (
	"context"
	"errors"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// metricsEvery is how often a coordinator sends its metrics.
const metricsEvery = time.Second

// the events of a coordinator.
var (
	evReports = &storemetrics.Event{
		Add: metrics.IncrConstraintStoreControllerReportsCounter,
	}
	evApplies = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRaftAppliesCounter,
		Tag1: "status",
	}
	evForwards = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRaftForwardsCounter,
		Tag1: "kind",
		Tag2: "status",
	}
	evMembership = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRaftMembershipChangesCounter,
		Tag1: "kind",
		Tag2: "result",
	}
	evLeaderChanges = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRaftLeaderChangesCounter,
		Tag1: "kind",
	}
	evProposals = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreTableProposalsCounter,
		Tag1: "kind",
		Tag2: "status",
	}
	evCommands = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreTableCommandsCounter,
		Tag1: "kind",
		Tag2: "result",
	}
	evControllerCommands = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreControllerCommandsCounter,
		Tag1: "kind",
		Tag2: "status",
	}
	evDiscovery = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreDiscoveryRoundsCounter,
		Tag1: "result",
	}
	evRecoveries = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRecoveriesCounter,
		Tag1: "stage",
		Tag2: "result",
	}
	evRetires = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreRetireRequestsCounter,
		Tag1: "status",
	}
	evFailStops = &storemetrics.Event{
		Add:  metrics.IncrConstraintStoreFailStopsCounter,
		Tag1: "reason",
	}
)

// the reason tags of a fail-stop.
const (
	failCommand  = "command"
	failSnapshot = "snapshot"
	failProtocol = "protocol"
)

// coordMetrics is the metrics of one coordinator.
type coordMetrics struct {
	events        storemetrics.Events
	applyDuration *metrics.PreparedHistogram
}

// statusOf is the status tag of an error, with the names of the Reply
// statuses.
func statusOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, cluster.ErrRemoved):
		return "removed"
	case errors.Is(err, cluster.ErrRejected):
		return "rejected"
	case errors.Is(err, cluster.ErrUnavailable):
		return "unavailable"
	}
	return "failed"
}

// resultOf is the result tag of an error.
func resultOf(err error) string {
	if err == nil {
		return "ok"
	}
	return "error"
}

// requestKind is the kind tag of a forwarded request.
func requestKind(req cluster.Message) string {
	switch req.(type) {
	case ProposeRequest:
		return "propose"
	case ReportRequest:
		return "report"
	case JoinRequest:
		return "join"
	case ReplaceRequest:
		return "replace"
	}
	return "unknown"
}

// commandKind is the kind tag of an encoded command.
func commandKind(data []byte) string {
	cmd, err := cluster.DecodeCommand(data)
	if err != nil {
		return "unknown"
	}
	return cluster.CommandKind(cmd)
}

// raftRoles is the role tag of each Raft state.
var raftRoles = []raft.RaftState{raft.Follower, raft.Candidate, raft.Leader, raft.Shutdown}

// controllerGauges is what the controller of the Raft leader reads from the
// table and the reports.
type controllerGauges struct {
	live             int64
	deadSeated       int64
	spare            int64
	removed          int64
	withoutPrimary   int64
	reportAgeMax     time.Duration
	liveReportAgeMax time.Duration
}

// controllerGauges returns zeros on a node that is not the leader and on a
// leader that waits for the first reports, because nobody has reported to
// it yet.
func (c *Coordinator) controllerGauges(now time.Time) controllerGauges {
	c.mu.Lock()
	defer c.mu.Unlock()
	var g controllerGauges
	if !c.leader || now.Before(c.graceUntil) {
		return g
	}
	table := c.table
	live := c.liveAt(table, now)
	seated := map[string]bool{}
	for _, row := range table.Shards {
		for _, n := range row.Replicas {
			seated[n] = true
		}
		if row.Primary == "" || !live(row.Primary) {
			g.withoutPrimary++
		}
	}
	for n := range seated {
		if _, removed := table.Removed[n]; !removed && !live(n) {
			g.deadSeated++
		}
	}
	for n, info := range table.Nodes {
		since := c.leaderSince
		if r, ok := c.reports[n]; ok && r.bootID == info.BootID {
			since = r.at
		}
		age := now.Sub(since)
		g.reportAgeMax = max(g.reportAgeMax, age)
		if live(n) {
			g.live++
			g.liveReportAgeMax = max(g.liveReportAgeMax, age)
			if !seated[n] {
				g.spare++
			}
		}
	}
	g.removed = int64(len(table.Removed))
	return g
}

// flushMetrics sends the coordinator's metrics.  open is false after the
// coordinator stopped, and the Raft gauges are then zero.
func (c *Coordinator) flushMetrics(ctx context.Context, open bool) {
	gauge := func(fn func(context.Context, int64, metrics.GaugeOpt), v int64, tags map[string]any) {
		fn(ctx, v, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName,
			Tags:    tags,
		})
	}
	b2i := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	now := time.Now()
	r := c.raft()
	state := raft.Shutdown
	var leaderKnown bool
	var term, commitLag, lastContact, voters, nonvoters int64
	if open {
		state = r.State()
		_, id := r.LeaderWithID()
		leaderKnown = id != ""
		term = int64(r.CurrentTerm())
		if commit, applied := r.CommitIndex(), r.AppliedIndex(); commit > applied {
			commitLag = int64(commit - applied)
		}
		if at := r.LastContact(); state != raft.Leader && !at.IsZero() {
			lastContact = now.Sub(at).Milliseconds()
		}
		if f := r.GetConfiguration(); f.Error() == nil {
			for _, s := range f.Configuration().Servers {
				if s.Suffrage == raft.Voter {
					voters++
				} else {
					nonvoters++
				}
			}
		}
	}
	gauge(metrics.GaugeConstraintStoreRaftLeader, b2i(state == raft.Leader), nil)
	gauge(metrics.GaugeConstraintStoreRaftLeaderKnown, b2i(leaderKnown), nil)
	for _, s := range raftRoles {
		gauge(metrics.GaugeConstraintStoreRaftRole, b2i(s == state), map[string]any{"role": roleOf(s)})
	}
	gauge(metrics.GaugeConstraintStoreRaftTerm, term, nil)
	gauge(metrics.GaugeConstraintStoreRaftCommitLag, commitLag, nil)
	gauge(metrics.GaugeConstraintStoreRaftLastContact, lastContact, nil)
	gauge(metrics.GaugeConstraintStoreRaftVoters, voters, nil)
	gauge(metrics.GaugeConstraintStoreRaftVotersTarget, int64(c.targetVoters()), nil)
	gauge(metrics.GaugeConstraintStoreRaftNonvoters, nonvoters, nil)

	tbl, _ := c.Table()
	gauge(metrics.GaugeConstraintStoreTableVersion, int64(tbl.Version), nil)
	gauge(metrics.GaugeConstraintStoreProtocolActive, int64(tbl.ActiveProtocol()), nil)
	gauge(metrics.GaugeConstraintStoreProtocolMax, int64(c.cfg.Protocols.High()), nil)

	var g controllerGauges
	if open {
		g = c.controllerGauges(now)
	}
	gauge(metrics.GaugeConstraintStoreControllerLiveNodes, g.live, nil)
	gauge(metrics.GaugeConstraintStoreControllerDeadSeatedNodes, g.deadSeated, nil)
	gauge(metrics.GaugeConstraintStoreControllerSpareNodes, g.spare, nil)
	gauge(metrics.GaugeConstraintStoreControllerRemovedNodes, g.removed, nil)
	gauge(metrics.GaugeConstraintStoreControllerShardsWithoutPrimary, g.withoutPrimary, nil)
	gauge(metrics.GaugeConstraintStoreControllerReportAgeMax, g.reportAgeMax.Milliseconds(), nil)
	gauge(metrics.GaugeConstraintStoreControllerLiveReportAgeMax, g.liveReportAgeMax.Milliseconds(), nil)

	c.metrics.events.Flush(ctx)
}

// roleOf is the role tag of a Raft state.
func roleOf(s raft.RaftState) string {
	switch s {
	case raft.Follower:
		return "follower"
	case raft.Candidate:
		return "candidate"
	case raft.Leader:
		return "leader"
	}
	return "shutdown"
}

// recoverResult is the result tag of a Recover call.
func recoverResult(err error, dryRun bool) string {
	if err == nil && dryRun {
		return "dry_run"
	}
	return statusOf(err)
}

// recoverStage is the stage tag of a Recover call.
func recoverStage(s RecoverStage) string {
	if s == RecoverUnchanged {
		return "unchanged"
	}
	return string(s)
}
