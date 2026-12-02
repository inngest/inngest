package cluster

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sys"
)

// FenceFunc actively fences an old primary for (nodeID, shardID, term).
// Returning nil confirms the old primary has stopped serving and allows the
// controller to promote a new primary without waiting for the old lease bound.
type FenceFunc func(ctx context.Context, nodeID string, shardID uint32, term uint64) error

// TransferPrepareFunc asks the current primary on nodeID to quiesce writes and
// flush its WAL before proposing CmdTransferPrimary for shardID at expectedTerm.
type TransferPrepareFunc func(ctx context.Context, nodeID string, shardID uint32, expectedTerm uint64) error

type leaseBookProvider interface {
	LeaseBook() *CoordinatorLeaseBook
}

// ControllerConfig configures thresholds and timings for Controller.
// Any zero-valued field defaults to the package production baseline.
type ControllerConfig struct {
	Clock                         sys.Clock
	LeaseTTL                      time.Duration
	MaxDrift                      time.Duration
	StepInterval                  time.Duration
	NodeDeadAfter                 time.Duration
	ReplaceAfter                  time.Duration
	SlowPrimaryThresholdUS        uint64
	SlowPrimaryDuration           time.Duration
	SlowPrimaryHealthyFollowerUS  uint64
	SlowFollowerThresholdUS       uint64
	SlowFollowerDuration          time.Duration
	AntiFlapCooldown              time.Duration
	AntiFlapHealthyLatencyUS      uint64
	AntiFlapWindow                time.Duration
	AntiFlapMaxShrinks            int
	RF1CircuitBreakerRatio        float64
	CorrelatedAZBrownoutThreshold int
	FenceFunc                     FenceFunc
	TransferPrepareFunc           TransferPrepareFunc
	AllowUnfencedTransferForTest  bool
}

func (cfg ControllerConfig) withDefaults() ControllerConfig {
	if cfg.Clock == nil {
		cfg.Clock = sys.NewRealClock()
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = DefaultLeaseTTL
	}
	if cfg.MaxDrift <= 0 {
		cfg.MaxDrift = DefaultMaxLeaseDrift
	}
	if cfg.StepInterval <= 0 {
		cfg.StepInterval = 250 * time.Millisecond
	}
	if cfg.NodeDeadAfter <= 0 {
		cfg.NodeDeadAfter = 2000 * time.Millisecond
	}
	if cfg.ReplaceAfter <= 0 {
		cfg.ReplaceAfter = 5 * time.Minute
	}
	if cfg.SlowPrimaryThresholdUS == 0 {
		cfg.SlowPrimaryThresholdUS = 8000
	}
	if cfg.SlowPrimaryDuration <= 0 {
		cfg.SlowPrimaryDuration = 5 * time.Second
	}
	if cfg.SlowPrimaryHealthyFollowerUS == 0 {
		cfg.SlowPrimaryHealthyFollowerUS = 2000
	}
	if cfg.SlowFollowerThresholdUS == 0 {
		cfg.SlowFollowerThresholdUS = 8000
	}
	if cfg.SlowFollowerDuration <= 0 {
		cfg.SlowFollowerDuration = 3 * time.Second
	}
	if cfg.AntiFlapCooldown <= 0 {
		cfg.AntiFlapCooldown = 30 * time.Second
	}
	if cfg.AntiFlapHealthyLatencyUS == 0 {
		cfg.AntiFlapHealthyLatencyUS = 3000
	}
	if cfg.AntiFlapWindow <= 0 {
		cfg.AntiFlapWindow = 10 * time.Minute
	}
	if cfg.AntiFlapMaxShrinks <= 0 {
		cfg.AntiFlapMaxShrinks = 3
	}
	if cfg.RF1CircuitBreakerRatio <= 0 {
		cfg.RF1CircuitBreakerRatio = 0.10
	}
	if cfg.CorrelatedAZBrownoutThreshold <= 0 {
		cfg.CorrelatedAZBrownoutThreshold = 2
	}
	return cfg
}

type shardNodeKey struct {
	shardID uint32
	nodeID  string
}

type azPair struct {
	a string
	b string
}

func makeAZPair(a, b string) azPair {
	if a > b {
		return azPair{a: b, b: a}
	}
	return azPair{a: a, b: b}
}

// Controller autonomously reconciles shard leadership, ISR membership, slow
// primaries/followers, anti-flap quarantine, and planned RF+1 replica moves.
// It can be driven synchronously via Step(ctx) or asynchronously via Start(ctx).
type Controller struct {
	coord Coordinator
	cfg   ControllerConfig

	mu                    sync.Mutex
	slowPrimarySince      map[uint32]time.Duration
	unhealthyPrimarySince map[uint32]time.Duration
	slowFollowerSince     map[shardNodeKey]time.Duration
	shrinkHistory         map[string][]time.Duration
	lastShrinkAt          map[shardNodeKey]time.Duration
	nodeDeadSince         map[string]time.Duration

	running bool
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewController constructs a Controller backed by coord and cfg.
func NewController(coord Coordinator, cfg ControllerConfig) *Controller {
	return &Controller{
		coord:                 coord,
		cfg:                   cfg.withDefaults(),
		slowPrimarySince:      map[uint32]time.Duration{},
		unhealthyPrimarySince: map[uint32]time.Duration{},
		slowFollowerSince:     map[shardNodeKey]time.Duration{},
		shrinkHistory:         map[string][]time.Duration{},
		lastShrinkAt:          map[shardNodeKey]time.Duration{},
		nodeDeadSince:         map[string]time.Duration{},
	}
}

// Start runs Step periodically on a background goroutine driven by the
// injected sys.Clock until Stop is called or ctx is cancelled.
func (c *Controller) Start(ctx context.Context) {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	c.stopCh = stopCh
	c.doneCh = doneCh
	c.mu.Unlock()

	go c.loop(ctx, stopCh, doneCh)
}

// Stop halts the background reconciliation loop started by Start.
func (c *Controller) Stop() {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	stopCh := c.stopCh
	doneCh := c.doneCh
	c.running = false
	c.stopCh = nil
	c.doneCh = nil
	c.mu.Unlock()

	close(stopCh)
	<-doneCh
}

func (c *Controller) loop(ctx context.Context, stopCh, doneCh chan struct{}) {
	defer func() {
		c.mu.Lock()
		if c.stopCh == stopCh {
			c.running = false
			c.stopCh = nil
			c.doneCh = nil
		}
		c.mu.Unlock()
		close(doneCh)
	}()
	tickCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	stopped := false
	var timer sys.Timer

	scheduleNext := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if stopped {
			return
		}
		timer = c.cfg.Clock.AfterFunc(c.cfg.StepInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	scheduleNext()
	defer func() {
		timerMu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
	}()

	for {
		select {
		case <-stopCh:
			return
		case <-ctx.Done():
			return
		case <-tickCh:
			_ = c.Step(ctx)
			scheduleNext()
		}
	}
}

// Step executes one deterministic reconciliation pass against the current
// routing table and latest node reports.
func (c *Controller) Step(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.coord.IsLeader() {
		return nil
	}

	nowMono := c.cfg.Clock.MonoNow()
	t := c.coord.Table()
	if t == nil || len(t.Shards) == 0 {
		return nil
	}
	reports := c.coord.LatestReports()
	c.updateDeadTracking(t, reports, nowMono)
	c.pruneTracking(t, nowMono)

	// During the leadership grace window following Raft leader turnover, avoid
	// mutating ownership or shrinking replicas so live nodes have time to
	// report and prior-leader leases expire safely.
	if nowMono < c.coord.LeaderGraceUntil() {
		return nil
	}

	// Pass 1: Failover dead/missing primaries and handle authoritative restarts.
	var lb *CoordinatorLeaseBook
	if lbp, ok := c.coord.(leaseBookProvider); ok {
		lb = lbp.LeaseBook()
	}
	electPlans := c.planElectInternal(ctx, t, reports, nowMono)
	for _, plan := range electPlans {
		next, err := c.proposeElectPlan(ctx, lb, plan)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if next != nil {
			c.mu.Lock()
			delete(c.unhealthyPrimarySince, plan.cmd.ShardID)
			delete(c.slowPrimarySince, plan.cmd.ShardID)
			c.mu.Unlock()
			t = next
		}
	}

	// Pass 2: Hard dead-node ShrinkInSync (never gated by latency circuit breaker).
	// Only shrink dead followers when the shard has a live, non-rebooted primary;
	// shrinking followers while the primary is dead or unreported (for example
	// after an AZ failure combined with a Raft leader change) could evict the
	// last surviving follower before its first report arrives.
	graceUntil := c.coord.LeaderGraceUntil()
	var minUnreportedDeadAt time.Duration
	if graceUntil > 0 {
		becameLeaderAt := graceUntil - c.cfg.LeaseTTL - c.cfg.MaxDrift
		minUnreportedDeadAt = becameLeaderAt + c.cfg.NodeDeadAfter
	}
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]
		if len(shard.InSync) <= 1 || shard.Primary == "" {
			continue
		}
		primaryLive := c.isNodeLive(t, reports, shard.Primary, nowMono)
		primaryRebooted := false
		if shard.PrimaryBootID != "" {
			if node, hasNode := t.Nodes[shard.Primary]; hasNode && node.BootID != "" && node.BootID != shard.PrimaryBootID {
				primaryRebooted = true
			}
		}
		if !primaryLive || primaryRebooted || !c.reportBootMatches(t, reports, shard.Primary) || !c.nodeInSyncBootMatches(t, shard, shard.Primary) {
			continue
		}
		var primarySR ShardReport
		hasPrimarySR := false
		if pRep, ok := reports[shard.Primary]; ok {
			primarySR, hasPrimarySR = pRep.Report.Shards[shard.ShardID]
		}
		initialEpoch := shard.Epoch
		for _, nodeID := range slices.Clone(shard.InSync) {
			if nodeID == shard.Primary || len(shard.InSync) <= 1 {
				continue
			}
			followerRebooted := !c.nodeInSyncBootMatches(t, shard, nodeID)
			followerDead := !c.isNodeLive(t, reports, nodeID, nowMono)
			followerDivergedOrDeposed := false
			if !followerDead && c.reportBootMatches(t, reports, nodeID) {
				if sr, hasSR := reports[nodeID].Report.Shards[shard.ShardID]; hasSR && (sr.Epoch == 0 || sr.Epoch >= initialEpoch) && (sr.NeedsCatchup || sr.Role == "deposed") {
					followerDivergedOrDeposed = true
				}
			}
			if followerDead || followerRebooted || followerDivergedOrDeposed {
				if followerDead && !followerRebooted {
					if _, hasRep := reports[nodeID]; !hasRep && minUnreportedDeadAt > 0 && nowMono < minUnreportedDeadAt {
						continue
					}
				}
				// If another live, un-rebooted healthy follower remains in InSync,
				// ensure remaining in-sync state covers CommittedLSN before
				// shrinking this member so committed records are never stranded.
				if len(shard.InSync) > 2 && hasPrimarySR {
					hasOtherLiveFollower := false
					for _, otherID := range shard.InSync {
						if otherID == shard.Primary || otherID == nodeID {
							continue
						}
						if !c.isNodeLive(t, reports, otherID, nowMono) || !c.nodeInSyncBootMatches(t, shard, otherID) {
							continue
						}
						if c.reportBootMatches(t, reports, otherID) {
							if osr, hasOSR := reports[otherID].Report.Shards[shard.ShardID]; hasOSR && (osr.NeedsCatchup || osr.Role == "deposed") {
								continue
							}
						}
						hasOtherLiveFollower = true
						break
					}
					if hasOtherLiveFollower && !c.canControllerLatencyShrink(t, shard, nodeID, primarySR, reports) {
						continue
					}
				}
				next, err := c.coord.Propose(ctx, Command{
					Type:          CmdShrinkInSync,
					ShardID:       shard.ShardID,
					ExpectedEpoch: shard.Epoch,
					ExpectedTerm:  shard.Term,
					NodeID:        nodeID,
				})
				if err == nil {
					t = next
					shard = t.Shards[shardID]
				}
			}
		}
	}

	// Pass 3: Latency-triggered slow follower ShrinkInSync (gated by circuit breaker).
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]
		if shard.Primary == "" || len(shard.InSync) <= 1 || !c.isNodeLive(t, reports, shard.Primary, nowMono) {
			continue
		}
		primaryRep, ok := reports[shard.Primary]
		if !ok {
			continue
		}
		primarySR, ok := primaryRep.Report.Shards[shard.ShardID]
		if !ok {
			continue
		}
		for _, followerID := range slices.Clone(shard.InSync) {
			if followerID == shard.Primary {
				continue
			}
			key := shardNodeKey{shardID: shard.ShardID, nodeID: followerID}
			ackUS := primarySR.FollowerAckP99US[followerID]
			if ackUS > c.cfg.SlowFollowerThresholdUS {
				c.mu.Lock()
				since, exists := c.slowFollowerSince[key]
				if !exists {
					since = nowMono
					c.slowFollowerSince[key] = since
				}
				c.mu.Unlock()

				if nowMono-since >= c.cfg.SlowFollowerDuration {
					if c.canControllerLatencyShrink(t, shard, followerID, primarySR, reports) {
						if err := c.ProposeLatencyShrink(ctx, shard.ShardID, followerID); err == nil {
							c.mu.Lock()
							delete(c.slowFollowerSince, key)
							c.mu.Unlock()
							t = c.coord.Table()
						}
					}
				}
			} else {
				c.mu.Lock()
				delete(c.slowFollowerSince, key)
				c.mu.Unlock()
			}
		}
	}

	// Pass 4: Slow primary detection -> zero-RF-dip TransferPrimary.
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]
		if shard.Primary == "" || !c.isNodeLive(t, reports, shard.Primary, nowMono) {
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			c.mu.Unlock()
			continue
		}
		primarySR, ok := reports[shard.Primary].Report.Shards[shardID]
		if !ok || (primarySR.LocalApplyP99US <= c.cfg.SlowPrimaryThresholdUS && primarySR.DiskReadP99US <= c.cfg.SlowPrimaryThresholdUS) {
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			c.mu.Unlock()
			continue
		}

		c.mu.Lock()
		since, exists := c.slowPrimarySince[shardID]
		if !exists {
			since = nowMono
			c.slowPrimarySince[shardID] = since
		}
		c.mu.Unlock()

		if nowMono-since < c.cfg.SlowPrimaryDuration {
			continue
		}

		target := c.pickHealthyFollowerForTransfer(t, shard, reports, nowMono)
		if target == "" {
			continue
		}
		if c.cfg.TransferPrepareFunc == nil {
			if !c.cfg.AllowUnfencedTransferForTest {
				continue
			}
		} else if err := c.cfg.TransferPrepareFunc(ctx, shard.Primary, shard.ShardID, shard.Term); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		next, err := c.coord.Propose(ctx, Command{
			Type:              CmdTransferPrimary,
			ShardID:           shard.ShardID,
			ExpectedEpoch:     shard.Epoch,
			ExpectedTerm:      shard.Term,
			FromNode:          shard.Primary,
			ToNode:            target,
			CandidateBootID:   t.Nodes[target].BootID,
			CommittedLSNFloor: primarySR.CommittedLSN,
		})
		if err == nil {
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			delete(c.unhealthyPrimarySince, shardID)
			c.mu.Unlock()
			t = next
		}
	}

	// Pass 5: Planned RF+1 replica moves for degraded, draining, removed, or
	// long-dead nodes (past ReplaceAfter).
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]
		unhealthy := c.replicasNeedingReplacement(t, shard, nowMono)
		if len(unhealthy) == 0 {
			continue
		}

		var (
			cmd Command
			ok  bool
		)
		if len(shard.Replicas) > t.RF {
			// A replacement replica is already present; prioritize removing
			// unhealthy non-ISR replicas (which cannot reduce InSync below RF)
			// before checking ISR replicas that require >= RF healthy live peers.
			for _, fromNode := range unhealthy {
				if !slices.Contains(shard.InSync, fromNode) && fromNode != shard.Primary {
					cmd = Command{
						Type:          CmdRemoveReplica,
						ShardID:       shard.ShardID,
						ExpectedEpoch: shard.Epoch,
						NodeID:        fromNode,
					}
					ok = true
					break
				}
			}
			if !ok {
				for _, fromNode := range unhealthy {
					toNode := c.activeReplacementTarget(t, shard, fromNode, reports, nowMono)
					if toNode == "" {
						continue
					}
					cmd, ok = c.PlanMoveShard(t, shard.ShardID, fromNode, toNode)
					if ok {
						break
					}
				}
			}
		} else {
			fromNode := unhealthy[0]
			toNode := c.selectReplacementNode(t, shard, fromNode, reports, nowMono)
			if toNode != "" {
				cmd, ok = c.PlanMoveShard(t, shard.ShardID, fromNode, toNode)
			}
		}
		if !ok {
			continue
		}
		if cmd.Type == CmdTransferPrimary {
			if c.cfg.TransferPrepareFunc == nil {
				if !c.cfg.AllowUnfencedTransferForTest {
					continue
				}
			} else if err := c.cfg.TransferPrepareFunc(ctx, cmd.FromNode, cmd.ShardID, shard.Term); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
		}
		next, err := c.coord.Propose(ctx, cmd)
		if err == nil {
			if cmd.Type == CmdTransferPrimary {
				c.mu.Lock()
				delete(c.unhealthyPrimarySince, cmd.ShardID)
				delete(c.slowPrimarySince, cmd.ShardID)
				c.mu.Unlock()
			}
			t = next
		}
	}

	return nil
}

type electPlan struct {
	cmd            Command
	oldPrimary     string
	fenced         bool
	nextTerm       uint64
	fenceFollowers []string
}

func isDefinitiveProposeRejection(err error) bool {
	return errors.Is(err, ErrEpochMismatch) ||
		errors.Is(err, ErrTermStale) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrNotLeader) ||
		errors.Is(err, ErrInvalidCommand) ||
		errors.Is(err, ErrStaleCandidateTerm) ||
		errors.Is(err, ErrShardNotFound) ||
		errors.Is(err, ErrNodeNotFound) ||
		errors.Is(err, ErrAlreadyExists) ||
		errors.Is(err, ErrClockSkewTooHigh)
}

func (c *Controller) proposeElectPlan(ctx context.Context, lb *CoordinatorLeaseBook, plan electPlan) (*Table, error) {
	if lb != nil && plan.oldPrimary != "" {
		if !lb.BeginPromotion(plan.oldPrimary, c.cfg.Clock.MonoNow(), plan.fenced) {
			return nil, nil
		}
		defer lb.EndPromotion(plan.oldPrimary)
	}
	nextTbl, err := c.coord.Propose(ctx, plan.cmd)
	if err != nil {
		if !isDefinitiveProposeRejection(err) && plan.oldPrimary != "" {
			// When the election proposal's commit outcome is uncertain (e.g.,
			// timeout or cancellation), block immediate lease renewals for one
			// lease window and attempt a best-effort fence so the old primary
			// cannot serve stale reads if Raft committed the new term.
			if lb != nil {
				lb.BlockRenewalUntil(plan.oldPrimary, c.cfg.Clock.MonoNow()+c.cfg.LeaseTTL+c.cfg.MaxDrift)
			}
			if c.cfg.FenceFunc != nil && plan.nextTerm > 0 {
				fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(c.cfg.LeaseTTL, 500*time.Millisecond))
				_ = c.cfg.FenceFunc(fenceCtx, plan.oldPrimary, plan.cmd.ShardID, plan.nextTerm)
				cancel()
			}
		}
		return nextTbl, err
	}
	if c.cfg.FenceFunc != nil && plan.nextTerm > 0 {
		for _, followerID := range plan.fenceFollowers {
			// Best-effort advance other live followers' terms strictly AFTER
			// CmdElectPrimary commits so a failed election proposal can never
			// strand a follower at an uncommitted higher term.
			_ = c.cfg.FenceFunc(ctx, followerID, plan.cmd.ShardID, plan.nextTerm)
		}
	}
	return nextTbl, nil
}

// PlanElect computes CmdElectPrimary commands for shards whose primary is
// missing, dead, unhealthy, or requires authoritative restart recovery. It
// enforces both the leadership grace window and per-primary monotonic lease
// expiration (unless active fencing via FenceFunc succeeds).
func (c *Controller) PlanElect(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) []Command {
	plans := c.planElectInternal(ctx, t, reports, nowMono)
	if len(plans) == 0 {
		return nil
	}
	cmds := make([]Command, len(plans))
	for i, p := range plans {
		cmds[i] = p.cmd
	}
	return cmds
}

func (c *Controller) planElectInternal(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) []electPlan {
	graceUntil := c.coord.LeaderGraceUntil()
	if t == nil || nowMono < graceUntil {
		return nil
	}
	var minUnreportedDeadAt time.Duration
	if graceUntil > 0 {
		becameLeaderAt := graceUntil - c.cfg.LeaseTTL - c.cfg.MaxDrift
		minUnreportedDeadAt = becameLeaderAt + c.cfg.NodeDeadAfter
	}

	var plans []electPlan
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]

		primaryLive := shard.Primary != "" && c.isNodeLive(t, reports, shard.Primary, nowMono)
		primaryRebooted := false
		if shard.Primary != "" && shard.PrimaryBootID != "" {
			if node, hasNode := t.Nodes[shard.Primary]; hasNode && node.BootID != "" && node.BootID != shard.PrimaryBootID {
				primaryRebooted = true
			}
		}
		primaryUnhealthy := false
		if primaryLive {
			pRep := reports[shard.Primary]
			nodeRow := t.Nodes[shard.Primary]
			bootMatches := pRep.Report.BootID == "" || nodeRow.BootID == "" || pRep.Report.BootID == nodeRow.BootID
			if sr, hasSR := pRep.Report.Shards[shardID]; hasSR && bootMatches && sr.Term == shard.Term && sr.Role != "" && (!sr.Open || sr.Role == "deposed") {
				c.mu.Lock()
				since, exists := c.unhealthyPrimarySince[shardID]
				if !exists {
					since = nowMono
					c.unhealthyPrimarySince[shardID] = since
				}
				c.mu.Unlock()
				if nowMono-since >= 2*c.cfg.LeaseTTL {
					primaryUnhealthy = true
				}
			} else {
				c.mu.Lock()
				delete(c.unhealthyPrimarySince, shardID)
				c.mu.Unlock()
			}
		} else {
			c.mu.Lock()
			delete(c.unhealthyPrimarySince, shardID)
			c.mu.Unlock()
		}

		if primaryLive && !primaryUnhealthy && !primaryRebooted && len(shard.InSync) > 0 {
			continue
		}

		// After Raft leader turnover, give an un-rebooted primary that has not
		// yet sent its first report until NodeDeadAfter before deposing it.
		if shard.Primary != "" && !primaryLive && !primaryRebooted {
			if _, hasRep := reports[shard.Primary]; !hasRep && minUnreportedDeadAt > 0 && nowMono < minUnreportedDeadAt {
				continue
			}
		}

		cand, ok := c.selectElectCandidate(t, shard, reports, nowMono)
		if !ok {
			continue
		}

		// Ensure the old primary's lease has expired or active fencing succeeds
		// only after confirming an electable replacement candidate exists.
		fenced := false
		if shard.Primary != "" {
			var canPromote bool
			canPromote, fenced = c.canPromoteOverOldPrimary(ctx, shard, reports, nowMono, primaryRebooted)
			if !canPromote {
				continue
			}
		}

		// ShrinkInSyncToPrimary atomically removes dead, rebooted, or unhealthy
		// peers on failover while preserving other healthy un-rebooted ISR
		// members on RF=3.
		shrinkToPrimary := false
		var fenceFollowers []string
		for _, n := range shard.InSync {
			if n == shard.Primary || n == cand.NodeID {
				continue
			}
			if !c.isNodeLive(t, reports, n, nowMono) || !c.nodeInSyncBootMatches(t, shard, n) {
				continue
			}
			if c.reportBootMatches(t, reports, n) {
				if sr, hasSR := reports[n].Report.Shards[shard.ShardID]; hasSR && (sr.NeedsCatchup || sr.Role == "deposed" || sr.Role == "catchup") {
					continue
				}
			}
			fenceFollowers = append(fenceFollowers, n)
		}
		if len(fenceFollowers) == 0 && ((shard.Primary != "" && (!primaryLive || primaryRebooted || primaryUnhealthy) && cand.NodeID != shard.Primary) || (cand.NodeID == shard.Primary && primaryRebooted)) {
			shrinkToPrimary = true
		}

		candBootID := t.Nodes[cand.NodeID].BootID
		if rep, ok := reports[cand.NodeID]; ok && rep.Report.BootID != "" {
			candBootID = rep.Report.BootID
		}
		var commitFloor uint64
		if pRep, ok := reports[shard.Primary]; ok {
			if psr, has := pRep.Report.Shards[shard.ShardID]; has {
				commitFloor = psr.CommittedLSN
			}
		}
		allReported := c.allInSyncReported(t, shard, reports, nowMono)
		plans = append(plans, electPlan{
			cmd: Command{
				Type:                  CmdElectPrimary,
				ShardID:               shard.ShardID,
				ExpectedEpoch:         shard.Epoch,
				ExpectedTerm:          shard.Term,
				NodeID:                cand.NodeID,
				CandidateBootID:       candBootID,
				CandidateTerm:         cand.LastTerm,
				CandidateLSN:          max(cand.AppliedLSN, cand.DurableLSN),
				CandidateDurableLSN:   cand.DurableLSN,
				CommittedLSNFloor:     commitFloor,
				AllInSyncReported:     allReported,
				AuthoritativeRestart:  cand.AuthoritativeRestart,
				ShrinkInSyncToPrimary: shrinkToPrimary,
			},
			oldPrimary:     shard.Primary,
			fenced:         fenced,
			nextTerm:       shard.Term + 1,
			fenceFollowers: fenceFollowers,
		})
	}
	return plans
}

// ElectCandidate captures the fields used to deterministically rank failover
// candidates. Exported so model checkers and tests share the exact production
// ranking function without duplicating logic.
type ElectCandidate struct {
	NodeID               string
	BootMatches          bool
	LastTerm             uint64
	AppliedLSN           uint64
	DurableLSN           uint64
	InSync               bool
	AuthoritativeRestart bool
}

func (c *Controller) nodeInSyncBootMatches(t *Table, shard ShardRow, nodeID string) bool {
	return t.IsInSyncBootCurrent(shard.ShardID, nodeID)
}

// allInSyncReported reports whether every member currently in shard.InSync
// (plus shard.PreBarrierInSync when the current term barrier is still pending)
// is live and has sent a fresh shard report matching its current BootID.
func (c *Controller) allInSyncReported(t *Table, shard ShardRow, reports map[string]NodeReportState, nowMono time.Duration) bool {
	check := func(nodeID string) bool {
		if !c.isNodeLive(t, reports, nodeID, nowMono) || !c.reportBootMatches(t, reports, nodeID) {
			return false
		}
		if _, hasSR := reports[nodeID].Report.Shards[shard.ShardID]; !hasSR {
			return false
		}
		return true
	}
	for _, n := range shard.InSync {
		if !check(n) {
			return false
		}
	}
	if shard.MinCommittedTerm < shard.Term {
		for _, n := range shard.PreBarrierInSync {
			if !check(n) {
				return false
			}
		}
	}
	return true
}

// SelectElectCandidate runs the exact production failover candidate selection
// and ranking logic for shard against the provided node reports. Exported so
// protocol model checkers exercise the real controller selection rules.
func (c *Controller) SelectElectCandidate(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) (ElectCandidate, bool) {
	return c.selectElectCandidate(t, shard, reports, nowMono)
}

// AllInSyncReported exports the dual-crash full-report check for model checkers.
func (c *Controller) AllInSyncReported(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) bool {
	return c.allInSyncReported(t, shard, reports, nowMono)
}

func (c *Controller) reportBootMatches(t *Table, reports map[string]NodeReportState, nodeID string) bool {
	nodeRow, ok := t.Nodes[nodeID]
	if !ok {
		return false
	}
	rep, hasRep := reports[nodeID]
	if !hasRep {
		return false
	}
	// Once a node has restarted with a new BootID (PrevBootID != ""), reject any
	// stale report carrying an older BootID so pre-crash progress cannot rank a
	// rebooted node before its new process reports durable state.
	if nodeRow.PrevBootID != "" && rep.Report.BootID != "" && nodeRow.BootID != "" && rep.Report.BootID != nodeRow.BootID {
		return false
	}
	return true
}

func (c *Controller) selectElectCandidate(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) (ElectCandidate, bool) {
	var best ElectCandidate
	found := false

	// When InSync is non-empty, never fall through to arbitrary non-ISR
	// replicas: a replica shrunk out during Term T still has LastTerm == T ==
	// MinCommittedTerm and would lose committed RF=1 writes if elected.
	if len(shard.InSync) > 0 {
		// First attempt normal failover among live, un-rebooted InSync replicas
		// other than the current primary. Restricting this pass to un-rebooted
		// peers ensures that on a dual crash (where all replicas rebooted), the
		// primary and followers are compared equally by (LastTerm, DurableLSN)
		// in the second pass below rather than blindly picking a stale follower.
		for _, n := range shard.InSync {
			if n == shard.Primary || !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) || !c.nodeInSyncBootMatches(t, shard, n) {
				continue
			}
			sr, hasSR := reports[n].Report.Shards[shard.ShardID]
			if !hasSR && shard.MinCommittedTerm > 0 {
				continue
			}
			if sr.NeedsCatchup || sr.Role == "catchup" {
				continue
			}
			if sr.LastTerm < shard.MinCommittedTerm {
				continue
			}
			cand := ElectCandidate{
				NodeID:      n,
				BootMatches: true,
				LastTerm:    sr.LastTerm,
				AppliedLSN:  sr.AppliedLSN,
				DurableLSN:  sr.DurableLSN,
				InSync:      true,
			}
			if !found || BetterElectCandidate(cand, best) {
				best = cand
				found = true
			}
		}
		if found {
			return best, true
		}

		// Second, evaluate all live InSync replicas (including the previous
		// primary after a dual crash or sole-replica restart). If the current
		// term's barrier was never confirmed (MinCommittedTerm < Term), no
		// writes were committed in Term, so members of PreBarrierInSync from
		// the last confirmed term remain safe authoritative-restart candidates.
		eligible := shard.InSync
		if shard.MinCommittedTerm < shard.Term && len(shard.PreBarrierInSync) > 0 {
			eligible = make([]string, 0, len(shard.InSync)+len(shard.PreBarrierInSync))
			eligible = append(eligible, shard.InSync...)
			for _, n := range shard.PreBarrierInSync {
				if !slices.Contains(eligible, n) {
					eligible = append(eligible, n)
				}
			}
		}
		allRebooted := true
		for _, m := range shard.InSync {
			if c.nodeInSyncBootMatches(t, shard, m) {
				allRebooted = false
				break
			}
		}
		dualCrashSafe := !t.WALDelayEnabled || c.allInSyncReported(t, shard, reports, nowMono)
		for _, n := range eligible {
			if !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
				continue
			}
			sr, hasSR := reports[n].Report.Shards[shard.ShardID]
			if !hasSR || sr.NeedsCatchup || sr.Role == "catchup" {
				continue
			}
			if sr.LastTerm < shard.MinCommittedTerm {
				continue
			}
			inSync := slices.Contains(shard.InSync, n)
			bootMatches := inSync && c.nodeInSyncBootMatches(t, shard, n)
			if inSync {
				if !bootMatches && (!allRebooted || !dualCrashSafe) {
					continue
				}
			} else if t.WALDelayEnabled && (!allRebooted || !dualCrashSafe) {
				continue
			}
			cand := ElectCandidate{
				NodeID:               n,
				BootMatches:          bootMatches,
				LastTerm:             sr.LastTerm,
				AppliedLSN:           sr.AppliedLSN,
				DurableLSN:           sr.DurableLSN,
				InSync:               inSync,
				AuthoritativeRestart: !inSync,
			}
			if !found || BetterElectCandidate(cand, best) {
				best = cand
				found = true
			}
		}
		return best, found
	}

	// Full empty-ISR recovery: only when len(shard.InSync) == 0, evaluate
	// every live replica that reported durable WAL state satisfying
	// MinCommittedTerm.
	for _, n := range shard.Replicas {
		if !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
			continue
		}
		sr, hasSR := reports[n].Report.Shards[shard.ShardID]
		if !hasSR || sr.NeedsCatchup || sr.Role == "catchup" {
			continue
		}
		if sr.LastTerm < shard.MinCommittedTerm {
			continue
		}
		cand := ElectCandidate{
			NodeID:               n,
			LastTerm:             sr.LastTerm,
			AppliedLSN:           sr.AppliedLSN,
			DurableLSN:           sr.DurableLSN,
			InSync:               false,
			AuthoritativeRestart: true,
		}
		if !found || BetterElectCandidate(cand, best) {
			best = cand
			found = true
		}
	}
	return best, found
}

// BetterElectCandidate orders failover candidates lexicographically by
// (un-rebooted ISR status, LastTerm, max(AppliedLSN, DurableLSN), DurableLSN,
// InSync membership, ascending NodeID).
func BetterElectCandidate(a, b ElectCandidate) bool {
	if a.BootMatches != b.BootMatches {
		return a.BootMatches
	}
	if a.LastTerm != b.LastTerm {
		return a.LastTerm > b.LastTerm
	}
	aEff := max(a.AppliedLSN, a.DurableLSN)
	bEff := max(b.AppliedLSN, b.DurableLSN)
	if aEff != bEff {
		return aEff > bEff
	}
	if a.DurableLSN != b.DurableLSN {
		return a.DurableLSN > b.DurableLSN
	}
	if a.InSync != b.InSync {
		return a.InSync
	}
	return a.NodeID < b.NodeID
}

func (c *Controller) canPromoteOverOldPrimary(
	ctx context.Context,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	primaryRebooted bool,
) (bool, bool) {
	if nowMono < c.coord.LeaderGraceUntil() {
		return false, false
	}
	rep, hasRep := reports[shard.Primary]
	if !hasRep || nowMono >= rep.GrantedUntilMono {
		return true, false
	}
	if c.cfg.FenceFunc != nil {
		if err := c.cfg.FenceFunc(ctx, shard.Primary, shard.ShardID, shard.Term); err == nil {
			return true, true
		}
		return false, false
	}
	// If the old primary rebooted and we already observed a heartbeat from its
	// new BootID, the old process and its in-memory lease are gone.
	if primaryRebooted && rep.Report.BootID != "" && rep.Report.BootID != shard.PrimaryBootID {
		return true, true
	}
	// Fail closed without active fencing: wait until the old primary's lease
	// expires before promoting a replacement.
	return false, false
}

// AllowLatencyShrink reports whether a latency-triggered ShrinkInSync of
// followerID on shardID is permitted under the RF=1 circuit breaker and
// correlated cross-AZ brownout guard.
func (c *Controller) AllowLatencyShrink(t *Table, shardID uint32, followerID string, nowMono time.Duration) bool {
	if t == nil {
		return false
	}
	shard, ok := t.Shards[shardID]
	if !ok || len(shard.InSync) <= 1 || followerID == shard.Primary || !slices.Contains(shard.InSync, followerID) {
		return false
	}

	// Only gate latency shrinks that would drop this shard to RF=1.
	if t.RF > 1 && len(shard.InSync)-1 == 1 {
		rf1Count := 0
		total := 0
		if shard.Kind == ShardKindRun && len(t.RunShardIDs) > 0 {
			total = len(t.RunShardIDs)
			for _, id := range t.RunShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		} else if shard.Kind == ShardKindIdem && len(t.IdemShardIDs) > 0 {
			total = len(t.IdemShardIDs)
			for _, id := range t.IdemShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		} else {
			total = len(t.Shards)
			for _, s := range t.Shards {
				if len(s.InSync) == 1 {
					rf1Count++
				}
			}
		}
		if total > 0 && float64(rf1Count)/float64(total) >= c.cfg.RF1CircuitBreakerRatio {
			return false
		}

		// Correlated cross-AZ brownout guard: if multiple shards spanning the
		// same (primaryAZ, followerAZ) pair are spiking simultaneously, do not
		// drop shards to RF=1 over a transient inter-AZ link issue.
		if c.isCorrelatedAZBrownout(t, shard, followerID, nowMono) {
			return false
		}
	}
	return true
}

func (c *Controller) isCorrelatedAZBrownout(t *Table, targetShard ShardRow, followerID string, nowMono time.Duration) bool {
	primaryNode, okP := t.Nodes[targetShard.Primary]
	followerNode, okF := t.Nodes[followerID]
	if !okP || !okF || primaryNode.AZ == "" || followerNode.AZ == "" || primaryNode.AZ == followerNode.AZ {
		return false
	}
	targetPair := makeAZPair(primaryNode.AZ, followerNode.AZ)
	reports := c.coord.LatestReports()

	liveInFollowerAZ := 0
	for id, n := range t.Nodes {
		if n.AZ == followerNode.AZ && c.isNodeLive(t, reports, id, nowMono) {
			liveInFollowerAZ++
		}
	}

	spikingShards := map[uint32]bool{}
	spikingFollowers := map[string]bool{}
	for _, s := range t.Shards {
		if s.Primary == "" {
			continue
		}
		pNode, ok := t.Nodes[s.Primary]
		if !ok || pNode.AZ == "" {
			continue
		}
		rep, ok := reports[s.Primary]
		if !ok || nowMono-rep.ReceivedMono > c.cfg.NodeDeadAfter {
			continue
		}
		sr, ok := rep.Report.Shards[s.ShardID]
		if !ok {
			continue
		}
		for fID, ackUS := range sr.FollowerAckP99US {
			if ackUS <= c.cfg.SlowFollowerThresholdUS {
				continue
			}
			if !slices.Contains(s.InSync, fID) {
				continue
			}
			fNode, ok := t.Nodes[fID]
			if !ok || fNode.AZ == "" || fNode.AZ == pNode.AZ {
				continue
			}
			if makeAZPair(pNode.AZ, fNode.AZ) == targetPair {
				spikingShards[s.ShardID] = true
				spikingFollowers[fID] = true
			}
		}
	}
	if len(spikingShards) < c.cfg.CorrelatedAZBrownoutThreshold {
		return false
	}
	if len(spikingFollowers) < 2 {
		if liveInFollowerAZ >= 2 || followerNode.Degraded {
			return false
		}
		// In a 1-node-per-AZ topology, do not mistake a single node suffering
		// local disk or apply slowdown for an inter-AZ network brownout.
		if fRep, ok := reports[followerID]; ok && c.isNodeLive(t, reports, followerID, nowMono) {
			for sid := range spikingShards {
				if fSR, hasSR := fRep.Report.Shards[sid]; hasSR && (fSR.LocalApplyP99US > c.cfg.SlowFollowerThresholdUS || fSR.DiskReadP99US > c.cfg.SlowFollowerThresholdUS) {
					return false
				}
			}
		}
	}
	return true
}

func (c *Controller) canControllerLatencyShrink(
	t *Table,
	shard ShardRow,
	followerID string,
	primarySR ShardReport,
	reports map[string]NodeReportState,
) bool {
	if primarySR.CommittedLSN == 0 {
		return true
	}
	otherInSync := 0
	otherCovers := false
	for _, id := range shard.InSync {
		if id == shard.Primary || id == followerID {
			continue
		}
		otherInSync++
		if !c.nodeInSyncBootMatches(t, shard, id) || !c.reportBootMatches(t, reports, id) {
			continue
		}
		if rep, ok := reports[id]; ok {
			if sr, hasSR := rep.Report.Shards[shard.ShardID]; hasSR && !sr.NeedsCatchup && sr.Role != "deposed" && max(sr.AppliedLSN, sr.DurableLSN) >= primarySR.CommittedLSN {
				otherCovers = true
			}
		}
	}
	if otherInSync > 0 && otherCovers {
		return true
	}
	return primarySR.DurableLSN >= primarySR.CommittedLSN
}

// ProposeLatencyShrink validates followerID against the RF=1 circuit breaker,
// proposes CmdShrinkInSync, updates anti-flap quarantine history, and marks
// followerID Degraded when its slow-shrink count reaches AntiFlapMaxShrinks.
func (c *Controller) ProposeLatencyShrink(ctx context.Context, shardID uint32, followerID string) error {
	nowMono := c.cfg.Clock.MonoNow()
	t := c.coord.Table()
	if !c.AllowLatencyShrink(t, shardID, followerID, nowMono) {
		return ErrCircuitBreakerOpen
	}
	shard, ok := t.Shards[shardID]
	if !ok {
		return ErrShardNotFound
	}
	if _, err := c.coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  shard.Epoch,
		ExpectedTerm:   shard.Term,
		ProposerNodeID: shard.Primary,
		ProposerBootID: shard.PrimaryBootID,
		NodeID:         followerID,
	}); err != nil {
		return err
	}

	if c.RecordSlowShrink(followerID, shardID, nowMono) {
		if node, exists := c.coord.Table().Nodes[followerID]; exists && !node.Degraded {
			_, _ = c.coord.Propose(ctx, Command{
				Type:     CmdSetNodeDegraded,
				NodeID:   followerID,
				Degraded: new(true),
			})
		}
	}
	return nil
}

// ProposeTimeoutShrink handles primary-initiated hard AckTimeout shrinks. It
// refuses when the requesting primary is itself dead, lease-expired, or quiet
// relative to a follower that is still reporting fine (indicating the primary
// is the partitioned side). For a live follower reported by a healthy primary,
// the shrink is gated by the RF=1 circuit breaker without placing the peer into
// slow-disk anti-flap quarantine; genuinely dead followers bypass the breaker.
func (c *Controller) ProposeTimeoutShrink(ctx context.Context, shardID uint32, followerID string) error {
	nowMono := c.cfg.Clock.MonoNow()
	t := c.coord.Table()
	if t == nil {
		return ErrShardNotFound
	}
	shard, ok := t.Shards[shardID]
	if !ok || len(shard.InSync) <= 1 || followerID == shard.Primary || !slices.Contains(shard.InSync, followerID) {
		return nil
	}
	reports := c.coord.LatestReports()
	pRep, hasPrimaryRep := reports[shard.Primary]
	primaryLive := c.isNodeLive(t, reports, shard.Primary, nowMono) && c.nodeInSyncBootMatches(t, shard, shard.Primary)
	if !hasPrimaryRep || !primaryLive || nowMono >= pRep.GrantedUntilMono {
		return ErrNotPrimary
	}
	if c.isNodeLive(t, reports, followerID, nowMono) {
		fRep := reports[followerID]
		quietThreshold := c.cfg.LeaseTTL / 3
		pAge := nowMono - pRep.ReceivedMono
		fAge := nowMono - fRep.ReceivedMono
		// If the follower is reporting freshly while the primary has gone quiet
		// across multiple report intervals, the primary is likely cut off from
		// the cluster; refuse to shrink the live follower out of InSync.
		if pAge > quietThreshold && fAge <= quietThreshold {
			return ErrNotPrimary
		}
		if !c.AllowLatencyShrink(t, shardID, followerID, nowMono) {
			return ErrCircuitBreakerOpen
		}
	}
	_, err := c.coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  shard.Epoch,
		ExpectedTerm:   shard.Term,
		ProposerNodeID: shard.Primary,
		ProposerBootID: shard.PrimaryBootID,
		NodeID:         followerID,
	})
	return err
}

// RecordSlowShrink records a latency-triggered shrink for (nodeID, shardID) at
// nowMono and reports whether nodeID has reached the quarantine threshold
// within AntiFlapWindow.
func (c *Controller) RecordSlowShrink(nodeID string, shardID uint32, nowMono time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastShrinkAt[shardNodeKey{shardID: shardID, nodeID: nodeID}] = nowMono

	cutoff := nowMono - c.cfg.AntiFlapWindow
	hist := c.shrinkHistory[nodeID]
	pruned := hist[:0]
	for _, ts := range hist {
		if ts >= cutoff {
			pruned = append(pruned, ts)
		}
	}
	pruned = append(pruned, nowMono)
	c.shrinkHistory[nodeID] = pruned
	return len(pruned) >= c.cfg.AntiFlapMaxShrinks
}

// CanExpandInSync reports whether nodeID has cleared its anti-flap cooldown
// for shardID, is live and not quarantined as degraded/removed, and currently
// exhibits healthy local apply latency.
func (c *Controller) CanExpandInSync(nodeID string, shardID uint32, nowMono time.Duration) bool {
	t := c.coord.Table()
	if t == nil {
		return false
	}
	if node, ok := t.Nodes[nodeID]; !ok || node.Removed || node.Degraded {
		return false
	}

	c.mu.Lock()
	last, hasShrink := c.lastShrinkAt[shardNodeKey{shardID: shardID, nodeID: nodeID}]
	c.mu.Unlock()
	if hasShrink && nowMono-last < c.cfg.AntiFlapCooldown {
		return false
	}

	reports := c.coord.LatestReports()
	if !c.isNodeLive(t, reports, nodeID, nowMono) {
		return false
	}
	if hasShrink {
		if rep, ok := reports[nodeID]; ok {
			if sr, hasSR := rep.Report.Shards[shardID]; hasSR {
				if sr.LocalApplyP99US >= c.cfg.AntiFlapHealthyLatencyUS {
					return false
				}
			}
		}
	}
	return true
}

// PlanMoveShard returns the next command in a zero-RF-dip planned replica move
// from fromNode to toNode on shardID:
//  1. Add toNode as an RF+1 replica.
//  2. Wait until toNode catches up and joins InSync (returning ok=false).
//  3. If fromNode is Primary, transfer primary to a healthy InSync peer.
//  4. Shrink fromNode out of InSync.
//  5. Remove fromNode from Replicas.
func (c *Controller) PlanMoveShard(t *Table, shardID uint32, fromNode, toNode string) (Command, bool) {
	if t == nil || fromNode == "" || toNode == "" || fromNode == toNode {
		return Command{}, false
	}
	shard, ok := t.Shards[shardID]
	if !ok || !slices.Contains(shard.Replicas, fromNode) {
		return Command{}, false
	}

	// Step 1: Add the replacement replica temporarily creating RF+1 replicas.
	if !slices.Contains(shard.Replicas, toNode) {
		return Command{
			Type:          CmdAddReplica,
			ShardID:       shardID,
			ExpectedEpoch: shard.Epoch,
			NodeID:        toNode,
		}, true
	}

	// Step 2: Wait for toNode to finish catch-up and join InSync.
	if !slices.Contains(shard.InSync, toNode) {
		return Command{}, false
	}

	// Guard against ever dipping below RF when fromNode is still in sync.
	if slices.Contains(shard.InSync, fromNode) && len(shard.InSync)-1 < t.RF {
		return Command{}, false
	}

	// Step 3: Transfer leadership off fromNode while preserving full ISR.
	if shard.Primary == fromNode {
		return Command{
			Type:            CmdTransferPrimary,
			ShardID:         shardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    shard.Term,
			FromNode:        fromNode,
			ToNode:          toNode,
			CandidateBootID: t.Nodes[toNode].BootID,
		}, true
	}

	// Step 4: Remove fromNode from InSync once >= RF peers remain in sync.
	if slices.Contains(shard.InSync, fromNode) {
		return Command{
			Type:          CmdShrinkInSync,
			ShardID:       shardID,
			ExpectedEpoch: shard.Epoch,
			ExpectedTerm:  shard.Term,
			NodeID:        fromNode,
		}, true
	}

	// Step 5: Remove fromNode from Replicas, returning to RF replicas.
	return Command{
		Type:          CmdRemoveReplica,
		ShardID:       shardID,
		ExpectedEpoch: shard.Epoch,
		NodeID:        fromNode,
	}, true
}

func (c *Controller) pickHealthyFollowerForTransfer(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) string {
	bestNode := ""
	var bestLatency uint64
	for _, n := range shard.InSync {
		if n == shard.Primary || !c.isNodeLive(t, reports, n, nowMono) {
			continue
		}
		node, ok := t.Nodes[n]
		if !ok || node.Degraded || node.Drain || node.Removed {
			continue
		}
		sr, hasSR := reports[n].Report.Shards[shard.ShardID]
		if !hasSR {
			continue
		}
		if sr.LocalApplyP99US >= c.cfg.SlowPrimaryHealthyFollowerUS || sr.DiskReadP99US >= c.cfg.SlowPrimaryHealthyFollowerUS {
			continue
		}
		if bestNode == "" || sr.LocalApplyP99US < bestLatency || (sr.LocalApplyP99US == bestLatency && n < bestNode) {
			bestNode = n
			bestLatency = sr.LocalApplyP99US
		}
	}
	return bestNode
}

func (c *Controller) updateDeadTracking(t *Table, reports map[string]NodeReportState, nowMono time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, node := range t.Nodes {
		if node.Removed {
			delete(c.nodeDeadSince, id)
			continue
		}
		if c.isNodeLive(t, reports, id, nowMono) {
			delete(c.nodeDeadSince, id)
		} else if _, exists := c.nodeDeadSince[id]; !exists {
			c.nodeDeadSince[id] = nowMono
		}
	}
}

func (c *Controller) pruneTracking(t *Table, nowMono time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for sid := range c.slowPrimarySince {
		if _, ok := t.Shards[sid]; !ok {
			delete(c.slowPrimarySince, sid)
		}
	}
	for sid := range c.unhealthyPrimarySince {
		if _, ok := t.Shards[sid]; !ok {
			delete(c.unhealthyPrimarySince, sid)
		}
	}
	for k := range c.slowFollowerSince {
		if _, hasShard := t.Shards[k.shardID]; !hasShard {
			delete(c.slowFollowerSince, k)
			continue
		}
		if n, hasNode := t.Nodes[k.nodeID]; !hasNode || n.Removed {
			delete(c.slowFollowerSince, k)
		}
	}
	for k := range c.lastShrinkAt {
		if _, hasShard := t.Shards[k.shardID]; !hasShard {
			delete(c.lastShrinkAt, k)
			continue
		}
		if n, hasNode := t.Nodes[k.nodeID]; !hasNode || n.Removed {
			delete(c.lastShrinkAt, k)
		}
	}
	cutoff := nowMono - c.cfg.AntiFlapWindow
	for nodeID, hist := range c.shrinkHistory {
		if n, hasNode := t.Nodes[nodeID]; !hasNode || n.Removed {
			delete(c.shrinkHistory, nodeID)
			continue
		}
		pruned := hist[:0]
		for _, ts := range hist {
			if ts >= cutoff {
				pruned = append(pruned, ts)
			}
		}
		if len(pruned) == 0 {
			delete(c.shrinkHistory, nodeID)
		} else {
			c.shrinkHistory[nodeID] = pruned
		}
	}
	for nodeID := range c.nodeDeadSince {
		if n, hasNode := t.Nodes[nodeID]; !hasNode || n.Removed {
			delete(c.nodeDeadSince, nodeID)
		}
	}
}

func (c *Controller) isNodeLive(t *Table, reports map[string]NodeReportState, nodeID string, nowMono time.Duration) bool {
	node, ok := t.Nodes[nodeID]
	if !ok || node.Removed {
		return false
	}
	rep, ok := reports[nodeID]
	if !ok {
		return false
	}
	return nowMono-rep.ReceivedMono <= c.cfg.NodeDeadAfter
}

func (c *Controller) replicasNeedingReplacement(t *Table, shard ShardRow, nowMono time.Duration) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, id := range shard.Replicas {
		node, ok := t.Nodes[id]
		if !ok || node.Removed || node.Degraded || node.Drain {
			out = append(out, id)
			continue
		}
		if since, dead := c.nodeDeadSince[id]; dead && nowMono-since >= c.cfg.ReplaceAfter {
			out = append(out, id)
		}
	}
	return out
}

func (c *Controller) activeReplacementTarget(
	t *Table,
	shard ShardRow,
	fromNode string,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) string {
	healthyInSync := make([]string, 0, len(shard.InSync))
	for _, id := range shard.InSync {
		if id == fromNode {
			continue
		}
		node, ok := t.Nodes[id]
		if !ok || node.Removed || node.Degraded || node.Drain {
			continue
		}
		if !c.isNodeLive(t, reports, id, nowMono) {
			continue
		}
		healthyInSync = append(healthyInSync, id)
	}
	if len(healthyInSync) < t.RF {
		return ""
	}
	slices.Sort(healthyInSync)
	return healthyInSync[0]
}

func (c *Controller) selectReplacementNode(
	t *Table,
	shard ShardRow,
	fromNode string,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) string {
	usedAZs := map[string]bool{}
	for _, id := range shard.Replicas {
		if id == fromNode {
			continue
		}
		if n, ok := t.Nodes[id]; ok && n.AZ != "" {
			usedAZs[n.AZ] = true
		}
	}

	replicaCounts := map[string]int{}
	for _, s := range t.Shards {
		for _, r := range s.Replicas {
			replicaCounts[r]++
		}
	}

	var candidates []NodeRow
	for _, n := range t.Nodes {
		if n.Removed || n.Degraded || n.Drain {
			continue
		}
		if slices.Contains(shard.Replicas, n.ID) {
			continue
		}
		if !c.isNodeLive(t, reports, n.ID, nowMono) {
			continue
		}
		candidates = append(candidates, n)
	}
	if len(candidates) == 0 {
		return ""
	}

	hasDistinctAZ := false
	for _, n := range candidates {
		if n.AZ != "" && !usedAZs[n.AZ] {
			hasDistinctAZ = true
			break
		}
	}

	best := NodeRow{}
	picked := false
	for _, n := range candidates {
		if hasDistinctAZ && (n.AZ == "" || usedAZs[n.AZ]) {
			continue
		}
		if !picked || replicaCounts[n.ID] < replicaCounts[best.ID] || (replicaCounts[n.ID] == replicaCounts[best.ID] && n.ID < best.ID) {
			best = n
			picked = true
		}
	}
	return best.ID
}

func sortedShardIDs(t *Table) []uint32 {
	ids := make([]uint32, 0, len(t.Shards))
	for id := range t.Shards {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
