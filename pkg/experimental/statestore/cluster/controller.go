package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const (
	wipedPrimaryLogInterval = 30 * time.Second

	// -------------------------------------------------------------------------
	// Replication & controller latency-SLA defaults (Run/Idem and PebbleKV)
	//
	// All slow-follower, slow-primary, transfer-target, and anti-flap latency
	// thresholds are colocated here and derived from each shard class's base
	// slow-follower threshold so tuning the base SLA never leaves companion
	// controller thresholds out of sync (e.g. locking primaries on hot nodes
	// under legitimate load).
	// -------------------------------------------------------------------------

	// DefaultSlowFollowerThresholdUS is the sustained P99 replication-ack
	// latency threshold (50 ms) for Run/Idem shards (after payload wire-time
	// normalization). Sized above shared-WAL NVMe group-commit tails and
	// concurrent multi-MiB step writes so bursty load does not falsely shrink
	// ISR, while genuinely stalled disks or degraded links (hundreds of ms+)
	// are still evicted.
	DefaultSlowFollowerThresholdUS uint64 = 50_000
	// DefaultSlowFollowerDuration is the sustained duration (5 s) a Run/Idem
	// follower must exceed DefaultSlowFollowerThresholdUS before ISR shrink,
	// riding out brief GC pauses, Pebble compactions, and write bursts.
	DefaultSlowFollowerDuration = 5 * time.Second
	// DefaultSlowPrimaryThresholdUS is the sustained LocalApplyP99US /
	// DiskReadP99US ceiling (50 ms) above which a Run/Idem primary is treated
	// as slow and transferred to a healthier follower. Derived from
	// DefaultSlowFollowerThresholdUS because primaries share the same node WAL
	// and NVMe fsync envelope as followers.
	DefaultSlowPrimaryThresholdUS uint64 = DefaultSlowFollowerThresholdUS
	// DefaultSlowPrimaryDuration is the sustained duration (5 s) before a slow
	// Run/Idem primary triggers failover, matching DefaultSlowFollowerDuration.
	DefaultSlowPrimaryDuration = DefaultSlowFollowerDuration
	// DefaultSlowPrimaryHealthyFollowerUS is the maximum LocalApplyP99US /
	// DiskReadP99US (25 ms) required for a Run/Idem follower to accept primary
	// ownership during failover or voluntary primary rebalancing. Set to 50% of
	// DefaultSlowFollowerThresholdUS for hysteresis (mirroring KV) so transfer
	// targets have clear headroom below the slow threshold without rejecting
	// healthy loaded followers under saturation.
	DefaultSlowPrimaryHealthyFollowerUS uint64 = DefaultSlowFollowerThresholdUS / 2
	// DefaultAntiFlapHealthyLatencyUS is the maximum LocalApplyP99US (25 ms)
	// required by CanExpandInSync after an anti-flap cooldown before re-adding
	// a previously shrunk Run/Idem follower to ISR. Set to 50% of
	// DefaultSlowFollowerThresholdUS for recovery hysteresis without blocking
	// rejoin under normal high-throughput NVMe latency.
	DefaultAntiFlapHealthyLatencyUS uint64 = DefaultSlowFollowerThresholdUS / 2

	// DefaultKVSlowFollowerThresholdUS is the P99 ack latency limit for KV
	// and queue followers.  large KV writes and queue spills delay acks.
	DefaultKVSlowFollowerThresholdUS uint64 = 500_000
	// DefaultKVSlowFollowerDuration keeps KV and queue followers in the ISR
	// during short latency spikes from compaction.
	DefaultKVSlowFollowerDuration = 10 * time.Second
	// DefaultKVSlowPrimaryThresholdUS is the slow-primary failover threshold
	// (500 ms) for KV shards, matching DefaultKVSlowFollowerThresholdUS.
	DefaultKVSlowPrimaryThresholdUS uint64 = DefaultKVSlowFollowerThresholdUS
	// DefaultKVSlowPrimaryHealthyFollowerUS is the healthy transfer-target
	// latency ceiling (250 ms, 50% hysteresis) for KV primary failover and
	// voluntary rebalancing.
	DefaultKVSlowPrimaryHealthyFollowerUS uint64 = DefaultKVSlowFollowerThresholdUS / 2
	// DefaultKVAntiFlapHealthyLatencyUS is the healthy recovery ceiling
	// (250 ms, 50% hysteresis) before re-expanding a shrunk KV follower into ISR.
	DefaultKVAntiFlapHealthyLatencyUS uint64 = DefaultKVSlowFollowerThresholdUS / 2

	// -------------------------------------------------------------------------
	// Voluntary replica rebalancing defaults
	// -------------------------------------------------------------------------

	// DefaultReplicaRebalanceSettle is how long all eligible nodes in a
	// shard-kind pool must remain continuously live and healthy (with every
	// shard of that kind fully healthy) before voluntary RF+1 replica moves
	// start, preventing churn during transient restarts or rolling deploys.
	DefaultReplicaRebalanceSettle = 15 * time.Second
	// DefaultReplicaRebalanceInterval is the minimum pacing interval between
	// starting voluntary RF+1 replica moves within a shard kind.
	DefaultReplicaRebalanceInterval = 3 * time.Second
	// DefaultMaxConcurrentReplicaMoves caps in-flight voluntary RF+1 moves per
	// shard kind so snapshot catch-up never swamps cluster disk or network I/O.
	DefaultMaxConcurrentReplicaMoves = 1
	// DefaultReplicaMoveTimeout is the time a voluntary RF+1 move can wait for
	// toNode to join InSync, or for a healthy target of the primary.  after it
	// the controller aborts the move back to RF, so one stuck move does not
	// stop every voluntary move of the shard kind.
	DefaultReplicaMoveTimeout = 5 * time.Minute
	// DefaultReplicaMoveAbortCooldown is the cooldown duration before
	// re-attempting a voluntary replica move to the same (shardID, toNode) pair
	// after a timeout abort.
	DefaultReplicaMoveAbortCooldown = 2 * time.Minute
)

type leaseBookProvider interface {
	LeaseBook() *CoordinatorLeaseBook
}

type termFencedCoordinator interface {
	LeaderSnapshot() (term uint64, tbl *Table, snap LeaseBookSnapshot, ok bool)
	ProposeForTerm(ctx context.Context, term uint64, cmd Command) (*Table, error)
}

// TransferPrimaryFunc asks the current primary on fromNodeID to execute a
// primary-owned planned leadership transfer to toNodeID at expectedTerm.
type TransferPrimaryFunc func(ctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error

// PrimaryShrinkFunc asks the live shard primary on primaryNodeID to propose
// CmdShrinkInSync for targetNodeID at (expectedTerm, expectedEpoch).
type PrimaryShrinkFunc func(ctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error

// ControllerConfig configures thresholds and timings for Controller.
// Any zero-valued field defaults to the package production baseline.
type ControllerConfig struct {
	Clock                          sys.Clock
	LeaseTTL                       time.Duration
	MaxDrift                       time.Duration
	StepInterval                   time.Duration
	NodeDeadAfter                  time.Duration
	ReplaceAfter                   time.Duration
	SlowPrimaryThresholdUS         uint64
	SlowPrimaryDuration            time.Duration
	SlowPrimaryHealthyFollowerUS   uint64
	SlowFollowerThresholdUS        uint64
	SlowFollowerDuration           time.Duration
	KVSlowPrimaryThresholdUS       uint64
	KVSlowPrimaryHealthyFollowerUS uint64
	KVSlowFollowerThresholdUS      uint64
	KVSlowFollowerDuration         time.Duration
	AntiFlapCooldown               time.Duration
	// AntiFlapCoalesceWindow is the fixed-origin window used by
	// RecordSlowShrink to coalesce correlated multi-shard shrinks on the same
	// node into one slowness episode. AntiFlapMaxShrinks counts distinct
	// episodes within AntiFlapWindow rather than raw per-shard shrinks.
	// Defaults to AntiFlapCooldown when non-positive.
	AntiFlapCoalesceWindow        time.Duration
	AntiFlapHealthyLatencyUS      uint64
	KVAntiFlapHealthyLatencyUS    uint64
	AntiFlapWindow                time.Duration
	AntiFlapMaxShrinks            int
	RF1CircuitBreakerRatio        float64
	CorrelatedAZBrownoutThreshold int
	PrimaryRebalanceSettle        time.Duration
	PrimaryRebalanceInterval      time.Duration
	DisablePrimaryRebalance       bool
	ReplicaRebalanceSettle        time.Duration
	ReplicaRebalanceInterval      time.Duration
	MaxConcurrentReplicaMoves     int
	ReplicaMoveTimeout            time.Duration
	ReplicaMoveAbortCooldown      time.Duration
	DisableReplicaRebalance       bool
	TransferPrimaryFunc           TransferPrimaryFunc
	PrimaryShrinkFunc             PrimaryShrinkFunc
	Transport                     RPCTransport
	PartitionMoveConfig           PartitionMoveConfig
	AllowUnfencedTransferForTest  bool
	Logger                        *slog.Logger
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
		cfg.SlowPrimaryThresholdUS = DefaultSlowPrimaryThresholdUS
	}
	if cfg.SlowPrimaryDuration <= 0 {
		cfg.SlowPrimaryDuration = DefaultSlowPrimaryDuration
	}
	if cfg.SlowPrimaryHealthyFollowerUS == 0 {
		cfg.SlowPrimaryHealthyFollowerUS = DefaultSlowPrimaryHealthyFollowerUS
	}
	if cfg.SlowFollowerThresholdUS == 0 {
		cfg.SlowFollowerThresholdUS = DefaultSlowFollowerThresholdUS
	}
	if cfg.SlowFollowerDuration <= 0 {
		cfg.SlowFollowerDuration = DefaultSlowFollowerDuration
	}
	if cfg.KVSlowPrimaryThresholdUS == 0 {
		cfg.KVSlowPrimaryThresholdUS = DefaultKVSlowPrimaryThresholdUS
	}
	if cfg.KVSlowPrimaryHealthyFollowerUS == 0 {
		cfg.KVSlowPrimaryHealthyFollowerUS = DefaultKVSlowPrimaryHealthyFollowerUS
	}
	if cfg.KVSlowFollowerThresholdUS == 0 {
		cfg.KVSlowFollowerThresholdUS = DefaultKVSlowFollowerThresholdUS
	}
	if cfg.KVSlowFollowerDuration <= 0 {
		cfg.KVSlowFollowerDuration = DefaultKVSlowFollowerDuration
	}
	if cfg.AntiFlapCooldown <= 0 {
		cfg.AntiFlapCooldown = 30 * time.Second
	}
	if cfg.AntiFlapHealthyLatencyUS == 0 {
		cfg.AntiFlapHealthyLatencyUS = DefaultAntiFlapHealthyLatencyUS
	}
	if cfg.KVAntiFlapHealthyLatencyUS == 0 {
		cfg.KVAntiFlapHealthyLatencyUS = DefaultKVAntiFlapHealthyLatencyUS
	}
	if cfg.AntiFlapWindow <= 0 {
		cfg.AntiFlapWindow = 10 * time.Minute
	}
	if cfg.AntiFlapMaxShrinks <= 0 {
		cfg.AntiFlapMaxShrinks = 3
	}
	if cfg.AntiFlapCoalesceWindow <= 0 {
		cfg.AntiFlapCoalesceWindow = cfg.AntiFlapCooldown
	}
	// leave room for all required episodes before the first expires.
	limit := max(cfg.AntiFlapWindow/time.Duration(cfg.AntiFlapMaxShrinks), time.Nanosecond)
	cfg.AntiFlapCoalesceWindow = min(cfg.AntiFlapCoalesceWindow, limit)
	if cfg.RF1CircuitBreakerRatio <= 0 {
		cfg.RF1CircuitBreakerRatio = 0.10
	}
	if cfg.CorrelatedAZBrownoutThreshold <= 0 {
		cfg.CorrelatedAZBrownoutThreshold = 2
	}
	if cfg.PrimaryRebalanceSettle <= 0 {
		cfg.PrimaryRebalanceSettle = 10 * time.Second
	}
	if cfg.PrimaryRebalanceInterval <= 0 {
		cfg.PrimaryRebalanceInterval = 3 * time.Second
	}
	if cfg.ReplicaRebalanceSettle <= 0 {
		cfg.ReplicaRebalanceSettle = DefaultReplicaRebalanceSettle
	}
	if cfg.ReplicaRebalanceInterval <= 0 {
		cfg.ReplicaRebalanceInterval = DefaultReplicaRebalanceInterval
	}
	if cfg.MaxConcurrentReplicaMoves <= 0 {
		cfg.MaxConcurrentReplicaMoves = DefaultMaxConcurrentReplicaMoves
	}
	if cfg.ReplicaMoveTimeout <= 0 {
		cfg.ReplicaMoveTimeout = DefaultReplicaMoveTimeout
	}
	if cfg.ReplicaMoveAbortCooldown <= 0 {
		cfg.ReplicaMoveAbortCooldown = DefaultReplicaMoveAbortCooldown
	}
	return cfg
}

type shardNodeKey struct {
	shardID uint32
	nodeID  string
}

type termTimer struct {
	term  uint64
	since time.Duration
}

type nodeDeathTimer struct {
	bootID string
	since  time.Duration
}

type deathTrackingLeader struct {
	term       uint64
	generation uint64
	graceUntil time.Duration
}

type replicaMovePlan struct {
	voluntary    bool
	fromNode     string
	toNode       string
	startedAt    time.Duration
	hasStartedAt bool
	// admin marks externally initiated (admin MoveShard) plans registered via
	// RegisterReplicaMove so leader grace resets preserve them for the same
	// leader term without resetting startedAt.
	admin          bool
	registeredTerm uint64
	// blockedSince is the time when the move first found no healthy InSync
	// peer to take the primary from fromNode.  the controller aborts a move
	// that stays blocked for ReplicaMoveTimeout.
	blockedSince    time.Duration
	hasBlockedSince bool
}

// ControllerDebug is a read-only operational snapshot of the cluster
// Controller's recent reconciliation steps, errors, and tracked state.
type ControllerDebug struct {
	StepsTotal              uint64 `json:"steps_total"`
	SyncBudgetExceededTotal uint64 `json:"sync_budget_exceeded_total,omitempty"`
	LastStepErr             string `json:"last_step_err,omitempty"`
	LastActionErr           string `json:"last_action_err,omitempty"`
	LastActionErrAt         int64  `json:"last_action_err_at,omitempty"`
	RebalanceInFlight       bool   `json:"rebalance_in_flight,omitempty"`
	ActiveReplicaMoves      int    `json:"active_replica_moves,omitempty"`
	SlowFollowersTracked    int    `json:"slow_followers_tracked,omitempty"`
	SlowPrimariesTracked    int    `json:"slow_primaries_tracked,omitempty"`
	WipedPrimariesBlocked   int    `json:"wiped_primaries_blocked,omitempty"`

	ReplicaBalance map[string]ReplicaBalanceDebug `json:"replica_balance,omitempty"`
}

type slowFollowerTimer struct {
	term     uint64
	since    time.Duration
	startLSN uint64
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
	coord     Coordinator
	cfg       ControllerConfig
	logger    *slog.Logger
	partMover *PartitionMoveOrchestrator

	mu                         sync.Mutex
	quarantineSem              chan struct{}
	slowPrimarySince           map[uint32]termTimer
	initPrimarySince           map[uint32]termTimer
	unhealthyPrimarySince      map[uint32]termTimer
	wipedPrimaryLogAt          map[uint32]time.Duration
	slowFollowerSince          map[shardNodeKey]slowFollowerTimer
	shrinkHistory              map[string][]time.Duration
	lastShrinkAt               map[shardNodeKey]time.Duration
	deathTrackingLeader        deathTrackingLeader
	nodeDeadSince              map[string]nodeDeathTimer
	shardHealthySince          map[uint32]termTimer
	replicaRebalanceLeader     deathTrackingLeader
	replicaBalance             replicaBalanceState
	activeReplicaMoves         map[uint32]replicaMovePlan
	abortedReplicaMoveCooldown map[shardNodeKey]time.Duration
	replicaPoolHealthySince    map[ShardKind]termTimer
	replicaPoolEligibleKey     map[ShardKind]string
	lastReplicaMoveStartedAt   map[ShardKind]time.Duration
	hasStartedReplicaMove      map[ShardKind]bool
	lastRebalanceAt            time.Duration
	hasRebalanced              bool
	lastRebalanceShardID       uint32
	lastRebalanceTargetTerm    uint64
	rebalanceInFlight          bool
	rebalanceInFlightShardID   uint32
	rebalanceInFlightFromTerm  uint64
	rebalanceWG                sync.WaitGroup
	partMoveInFlight           bool
	partMoveWG                 sync.WaitGroup

	stepsTotal              uint64
	syncBudgetExceededTotal uint64
	lastStepErr             string
	lastActionErr           string
	lastActionErrAt         int64

	warnStep      storemetrics.WarnLimiter
	warnBudget    storemetrics.WarnLimiter
	warnElect     storemetrics.WarnLimiter
	warnShrink    storemetrics.WarnLimiter
	warnDegrade   storemetrics.WarnLimiter
	warnTransfer  storemetrics.WarnLimiter
	warnReplace   storemetrics.WarnLimiter
	warnRebalance storemetrics.WarnLimiter
	warnBreaker   storemetrics.WarnLimiter
	warnFailover  storemetrics.WarnLimiter
	warnPartMove  storemetrics.WarnLimiter

	running bool
	cancel  context.CancelFunc
	stopCh  chan struct{}
	doneCh  chan struct{}
}

// NewController constructs a Controller backed by coord and cfg.
func NewController(coord Coordinator, cfg ControllerConfig) *Controller {
	cfg = cfg.withDefaults()
	c := &Controller{
		coord:                      coord,
		cfg:                        cfg,
		logger:                     cfg.Logger,
		quarantineSem:              make(chan struct{}, 1),
		slowPrimarySince:           map[uint32]termTimer{},
		initPrimarySince:           map[uint32]termTimer{},
		unhealthyPrimarySince:      map[uint32]termTimer{},
		wipedPrimaryLogAt:          map[uint32]time.Duration{},
		slowFollowerSince:          map[shardNodeKey]slowFollowerTimer{},
		shrinkHistory:              map[string][]time.Duration{},
		lastShrinkAt:               map[shardNodeKey]time.Duration{},
		nodeDeadSince:              map[string]nodeDeathTimer{},
		shardHealthySince:          map[uint32]termTimer{},
		activeReplicaMoves:         map[uint32]replicaMovePlan{},
		abortedReplicaMoveCooldown: map[shardNodeKey]time.Duration{},
		replicaPoolHealthySince:    map[ShardKind]termTimer{},
		replicaPoolEligibleKey:     map[ShardKind]string{},
		lastReplicaMoveStartedAt:   map[ShardKind]time.Duration{},
		hasStartedReplicaMove:      map[ShardKind]bool{},
	}
	if cfg.Transport != nil && coord != nil {
		pmCfg := cfg.PartitionMoveConfig
		if pmCfg.Logger == nil {
			pmCfg.Logger = cfg.Logger
		}
		if pmCfg.SnapResumeCache == nil {
			pmCfg.SnapResumeCache = NewPartSnapResumeCache()
		}
		c.partMover = NewPartitionMoveOrchestrator(
			coord,
			NewTransportPartitionMoveClient(coord.Table, cfg.Transport),
			NewControllerPartitionHealth(c),
			pmCfg,
		)
	}
	return c
}

// StartPartitionMove proposes Step 1a (CmdPartitionStartMigration) at the
// controller's current leader term and the partition's current OwnershipEpoch.
// Rejects requests during the post-election leadership grace window or onto an
// unhealthy target group.
func (c *Controller) StartPartitionMove(
	ctx context.Context,
	partID partition.PartitionID,
	targetGroupID uint32,
) error {
	if c == nil || c.coord == nil {
		return ErrNotLeader
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	leaderTerm, fenced, tbl, snap := c.leaderSnapshot()
	nowMono := c.cfg.Clock.MonoNow()
	if !snap.IsLeader {
		return ErrNotLeader
	}
	if nowMono < snap.GraceUntil {
		return fmt.Errorf("%w: controller in leadership grace window", ErrPeerUnavailable)
	}
	if tbl == nil {
		return fmt.Errorf("%w: routing table unavailable", ErrInvalidCommand)
	}
	if c.partMover != nil {
		health := newControllerPartitionHealthSnapshot(c, snap.Reports, nowMono)
		if !health.IsGroupHealthyTarget(tbl, targetGroupID) {
			return fmt.Errorf("%w: target group %d is not healthy", ErrPartTargetDead, targetGroupID)
		}
		orch := NewPartitionMoveOrchestrator(c.coord, c.partMover.transport, health, c.partMover.cfg)
		_, err := orch.StartMoveWithTable(ctx, leaderTerm, tbl, partID, targetGroupID)
		return err
	}
	row, ok := tbl.Partition(partID)
	if !ok {
		return fmt.Errorf("%w: partition %d", ErrPartitionNotFound, partID)
	}
	if row.Migration != nil {
		return fmt.Errorf("%w: partition %d already has an active migration", ErrInvalidCommand, partID)
	}
	cmd := Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		TargetGroupID:          targetGroupID,
	}
	if fenced {
		_, err := c.coord.(termFencedCoordinator).ProposeForTerm(ctx, leaderTerm, cmd)
		return err
	}
	if !c.coord.IsLeader() {
		return ErrNotLeader
	}
	_, err := c.coord.Propose(ctx, cmd)
	return err
}

// StepPartitionMovesNow synchronously executes one bounded partition-migration
// step against the current leader snapshot. Intended for deterministic tests
// and explicit operator triggers without waiting on the background loop.
func (c *Controller) StepPartitionMovesNow(ctx context.Context) error {
	if c == nil || c.coord == nil {
		return ErrNotLeader
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	leaderTerm, _, tbl, snap := c.leaderSnapshot()
	nowMono := c.cfg.Clock.MonoNow()
	if !snap.IsLeader {
		return ErrNotLeader
	}
	if nowMono < snap.GraceUntil || c.partMover == nil || !tableHasActivePartitionMigration(tbl) {
		return nil
	}
	return c.runPartitionMoveStep(ctx, leaderTerm, tbl, snap.Reports, nowMono)
}

func (c *Controller) runPartitionMoveStep(
	ctx context.Context,
	leaderTerm uint64,
	tbl *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) error {
	if c.partMover == nil || !tableHasActivePartitionMigration(tbl) {
		return nil
	}
	health := newControllerPartitionHealthSnapshot(c, reports, nowMono)
	orch := NewPartitionMoveOrchestrator(c.coord, c.partMover.transport, health, c.partMover.cfg)
	moveCtx, cancelMove := c.partitionMoveStepContext(ctx)
	moveErr := orch.StepAllPartitions(moveCtx, leaderTerm, tbl)
	cancelMove()
	if moveErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(moveErr, ErrNotLeader) {
			return moveErr
		}
		c.recordActionErr(ctx, "partition_move", c.cfg.Clock.MonoNow(), moveErr)
		return nil
	}
	c.recordActionOK(ctx, "partition_move")
	return nil
}

func (c *Controller) log() *slog.Logger {
	return defaultLogger(c.logger)
}

// DebugSnapshot returns a read-only operational snapshot of the Controller's
// step counters, recent errors, in-flight rebalances, and tracked timers.
func (c *Controller) DebugSnapshot() ControllerDebug {
	if c == nil {
		return ControllerDebug{}
	}
	balance := c.replicaBalanceSnapshot()
	c.mu.Lock()
	defer c.mu.Unlock()
	activeMoves := len(c.activeReplicaMoves)
	return ControllerDebug{
		ReplicaBalance:          balance,
		StepsTotal:              c.stepsTotal,
		SyncBudgetExceededTotal: c.syncBudgetExceededTotal,
		LastStepErr:             c.lastStepErr,
		LastActionErr:           c.lastActionErr,
		LastActionErrAt:         c.lastActionErrAt,
		RebalanceInFlight:       c.rebalanceInFlight || activeMoves > 0,
		ActiveReplicaMoves:      activeMoves,
		SlowFollowersTracked:    len(c.slowFollowerSince),
		SlowPrimariesTracked:    len(c.slowPrimarySince),
		WipedPrimariesBlocked:   len(c.wipedPrimaryLogAt),
	}
}

func recordControllerStepMetric(ctx context.Context, result string) {
	if ctx == nil {
		ctx = context.Background()
	}
	metrics.IncrStatestoreControllerStepsCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags:    map[string]any{"result": result},
	})
}

func recordControllerActionMetric(ctx context.Context, action, result string) {
	if ctx == nil {
		ctx = context.Background()
	}
	metrics.IncrStatestoreControllerActionsCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"action": action,
			"result": result,
		},
	})
}

func recordControllerFailoverBlockedMetric(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	metrics.IncrStatestoreControllerFailoverBlockedCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags:    map[string]any{"reason": reason},
	})
}

func (c *Controller) warnLimiterForAction(action string) *storemetrics.WarnLimiter {
	switch action {
	case "elect_primary":
		return &c.warnElect
	case "slow_follower_shrink", "stuck_follower_shrink":
		return &c.warnShrink
	case "mark_degraded":
		return &c.warnDegrade
	case "slow_primary_transfer":
		return &c.warnTransfer
	case "replace_replica":
		return &c.warnReplace
	case "partition_move":
		return &c.warnPartMove
	default:
		return &c.warnRebalance
	}
}

func (c *Controller) recordStepOutcome(ctx context.Context, result string, err error) {
	c.mu.Lock()
	c.stepsTotal++
	if result == "sync_budget_exceeded" {
		c.syncBudgetExceededTotal++
	}
	if err != nil {
		c.lastStepErr = err.Error()
	}
	c.mu.Unlock()
	recordControllerStepMetric(ctx, result)
	if result == "ok" {
		if recovered, prevConsec, suppressed := c.warnStep.Succeed(); recovered {
			c.log().Info("controller: reconciliation step recovered",
				"prev_consecutive_errs", prevConsec,
				"suppressed_warns", suppressed,
			)
		}
	}
}

func (c *Controller) recordSyncBudgetCutoff(ctx context.Context, stage string, nowMono time.Duration) {
	c.recordStepOutcome(ctx, "sync_budget_exceeded", nil)
	if shouldLog, consec, suppressed := c.warnBudget.Fail(nowMono, c.cfg.Clock.Now(), errors.New(stage)); shouldLog {
		c.log().Warn("controller: sync RPC budget exceeded; deferring remaining actions",
			"stage", stage,
			"consecutive", consec,
			"suppressed_warns", suppressed,
		)
	}
}

func (c *Controller) recordActionOK(ctx context.Context, action string) {
	recordControllerActionMetric(ctx, action, "ok")
	if recovered, prevConsec, suppressed := c.warnLimiterForAction(action).Succeed(); recovered {
		c.log().Info("controller: action recovered",
			"action", action,
			"prev_consecutive_errs", prevConsec,
			"suppressed_warns", suppressed,
		)
	}
}

func (c *Controller) recordActionErr(ctx context.Context, action string, nowMono time.Duration, err error, attrs ...any) {
	recordControllerActionMetric(ctx, action, "err")
	nowWall := c.cfg.Clock.Now()
	c.mu.Lock()
	if err != nil {
		c.lastActionErr = err.Error()
	}
	if !nowWall.IsZero() {
		c.lastActionErrAt = nowWall.UnixMilli()
	}
	c.mu.Unlock()
	if shouldLog, consec, suppressed := c.warnLimiterForAction(action).Fail(nowMono, nowWall, err); shouldLog {
		logAttrs := make([]any, 0, len(attrs)+8)
		logAttrs = append(logAttrs, "action", action, "err", err, "consecutive_errs", consec, "suppressed_warns", suppressed)
		logAttrs = append(logAttrs, attrs...)
		c.log().Warn("controller: action failed", logAttrs...)
	}
}

func (c *Controller) recordActionSkippedBudget(ctx context.Context, action string, nowMono time.Duration, attrs ...any) {
	recordControllerActionMetric(ctx, action, "skipped_budget")
	if shouldLog, consec, suppressed := c.warnBudget.Fail(nowMono, c.cfg.Clock.Now(), errors.New(action)); shouldLog {
		logAttrs := make([]any, 0, len(attrs)+6)
		logAttrs = append(logAttrs, "action", action, "consecutive", consec, "suppressed_warns", suppressed)
		logAttrs = append(logAttrs, attrs...)
		c.log().Warn("controller: action skipped due to sync budget or failed node", logAttrs...)
	}
}

func (c *Controller) recordActionCircuitBreaker(ctx context.Context, action string, nowMono time.Duration, attrs ...any) {
	recordControllerActionMetric(ctx, action, "blocked_circuit_breaker")
	if shouldLog, consec, suppressed := c.warnBreaker.Fail(nowMono, c.cfg.Clock.Now(), ErrCircuitBreakerOpen); shouldLog {
		logAttrs := make([]any, 0, len(attrs)+6)
		logAttrs = append(logAttrs, "action", action, "consecutive", consec, "suppressed_warns", suppressed)
		logAttrs = append(logAttrs, attrs...)
		c.log().Warn("controller: action blocked by circuit breaker", logAttrs...)
	}
}

func (c *Controller) recordFailoverBlocked(ctx context.Context, reason string, nowMono time.Duration, logWarn bool, attrs ...any) {
	recordControllerFailoverBlockedMetric(ctx, reason)
	if !logWarn {
		return
	}
	if shouldLog, consec, suppressed := c.warnFailover.Fail(nowMono, c.cfg.Clock.Now(), errors.New(reason)); shouldLog {
		logAttrs := make([]any, 0, len(attrs)+6)
		logAttrs = append(logAttrs, "reason", reason, "consecutive", consec, "suppressed_warns", suppressed)
		logAttrs = append(logAttrs, attrs...)
		c.log().Warn("controller: shard failover blocked", logAttrs...)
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
	runCtx, cancel := context.WithCancel(ctx)
	c.running = true
	c.cancel = cancel
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	c.stopCh = stopCh
	c.doneCh = doneCh
	c.mu.Unlock()

	go c.loop(runCtx, cancel, stopCh, doneCh)
}

// Stop halts the background reconciliation loop started by Start and cancels
// any in-flight reconciliation step so Stop does not hang on slow RPCs.
func (c *Controller) Stop() {
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return
	}
	cancel := c.cancel
	stopCh := c.stopCh
	doneCh := c.doneCh
	c.running = false
	c.cancel = nil
	c.stopCh = nil
	c.doneCh = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	close(stopCh)
	<-doneCh
}

func (c *Controller) loop(ctx context.Context, cancel context.CancelFunc, stopCh, doneCh chan struct{}) {
	defer func() {
		cancel()
		c.rebalanceWG.Wait()
		c.partMoveWG.Wait()
		c.mu.Lock()
		if c.stopCh == stopCh {
			c.running = false
			c.cancel = nil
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
			if err := c.step(ctx, true); err != nil && ctx.Err() == nil {
				if shouldLog, consec, suppressed := c.warnStep.Fail(c.cfg.Clock.MonoNow(), c.cfg.Clock.Now(), err); shouldLog {
					c.log().Warn("controller: reconciliation step failed",
						"err", err,
						"consecutive_errs", consec,
						"suppressed_warns", suppressed,
					)
				}
			}
			scheduleNext()
		}
	}
}

func (c *Controller) coordGraceState() (time.Duration, bool) {
	if lbp, ok := c.coord.(leaseBookProvider); ok {
		if lb := lbp.LeaseBook(); lb != nil {
			return lb.GraceState()
		}
	}
	return c.coord.LeaderGraceUntil(), true
}

func (c *Controller) leaderSnapshot() (term uint64, fenced bool, t *Table, snap LeaseBookSnapshot) {
	if tfc, ok := c.coord.(termFencedCoordinator); ok {
		term, tbl, snap, leader := tfc.LeaderSnapshot()
		snap.IsLeader = leader && snap.IsLeader
		return term, true, tbl, snap
	}
	if !c.coord.IsLeader() {
		return 0, false, nil, LeaseBookSnapshot{}
	}
	if lbp, ok := c.coord.(leaseBookProvider); ok {
		if lb := lbp.LeaseBook(); lb != nil {
			snap = lb.Snapshot()
			if !snap.IsLeader {
				return 0, false, nil, snap
			}
			t = c.coord.Table()
			snap.IsLeader = c.coord.IsLeader()
			return 0, false, t, snap
		}
	}
	t = c.coord.Table()
	snap = LeaseBookSnapshot{
		Reports:    c.coord.LatestReports(),
		GraceUntil: c.coord.LeaderGraceUntil(),
	}
	snap.IsLeader = c.coord.IsLeader()
	return 0, false, t, snap
}

// Step executes one deterministic reconciliation pass against the current
// routing table and latest node reports.
func (c *Controller) Step(ctx context.Context) error {
	return c.step(ctx, false)
}

func (c *Controller) step(ctx context.Context, asyncRebalance bool) error {
	if err := ctx.Err(); err != nil {
		c.recordStepOutcome(ctx, "err", err)
		return err
	}

	stepStart := c.cfg.Clock.MonoNow()
	leaderTerm, fenced, t, snap := c.leaderSnapshot()
	// Capture nowMono after leaderSnapshot so a slow snapshot wait does not
	// backdate settle, death, or grace observations relative to the snapshot.
	nowMono := c.cfg.Clock.MonoNow()
	if !snap.IsLeader {
		c.clearRebalanceHealth()
		c.recordStepOutcome(ctx, "not_leader", nil)
		return nil
	}
	if t == nil || len(t.Shards) == 0 {
		c.mu.Lock()
		c.replicaBalance = replicaBalanceState{}
		c.mu.Unlock()
		c.recordStepOutcome(ctx, "ok", nil)
		return nil
	}
	reports, graceUntil := snap.Reports, snap.GraceUntil
	leader := deathTrackingLeader{term: leaderTerm, generation: snap.LeaderGen}
	if !fenced && snap.LeaderGen == 0 {
		// coordinators without a lease book expose only the grace deadline.
		leader.graceUntil = graceUntil
	}
	expired := c.updateDeadTracking(t, reports, nowMono, leader)
	c.pruneTracking(t, nowMono)

	// During the leadership grace window following Raft leader turnover, avoid
	// mutating ownership or shrinking replicas so live nodes have time to
	// report and prior-leader leases expire safely.
	if nowMono < graceUntil {
		c.clearRebalanceHealthDuringGrace(leaderTerm)
		for _, shardID := range sortedShardIDs(t) {
			shard := t.Shards[shardID]
			if shard.Primary == "" || !c.isNodeLive(t, reports, shard.Primary, nowMono) || !t.IsPrimaryBootCurrent(shardID) {
				c.recordFailoverBlocked(ctx, "grace_window", nowMono, true,
					"shard_id", shardID,
					"shard_kind", shard.Kind.String(),
					"primary", shard.Primary,
					"grace_remaining", graceUntil-nowMono,
				)
				break
			}
		}
		c.recordStepOutcome(ctx, "grace_window", nil)
		return nil
	}

	// a step can exhaust its RPC budget before it reaches the rebalancer.
	// keep measuring skew on those steps so the alert stays active.
	var balance [shardKindCount]replicaBalanceStep
	for k := range balance {
		balance[k].blocked = replicaSyncBudget
		if c.cfg.DisableReplicaRebalance {
			balance[k].blocked = replicaDisabled
		}
	}
	defer func() {
		c.observeReplicaBalance(t, reports, nowMono, graceUntil, leaderTerm, balance)
	}()

	proposeCmd := func(cmd Command) (*Table, error) {
		if fenced {
			return c.coord.(termFencedCoordinator).ProposeForTerm(ctx, leaderTerm, cmd)
		}
		if !c.coord.IsLeader() {
			return nil, ErrNotLeader
		}
		return c.coord.Propose(ctx, cmd)
	}

	// Failover dead/missing primaries and handle authoritative restarts. Dead
	// or diverged peers are atomically pruned in CmdElectPrimary.NewInSync,
	// while live primaries own all ongoing follower shrinks.
	electCmds := c.planElectWithGrace(ctx, t, reports, nowMono, graceUntil)
	for _, cmd := range electCmds {
		next, err := proposeCmd(cmd)
		if err != nil {
			if ctx.Err() != nil {
				c.recordStepOutcome(ctx, "err", ctx.Err())
				return ctx.Err()
			}
			if errors.Is(err, ErrNotLeader) {
				c.clearRebalanceHealth()
				c.recordStepOutcome(ctx, "not_leader", nil)
				return nil
			}
			c.recordActionErr(ctx, "elect_primary", c.cfg.Clock.MonoNow(), err,
				"shard_id", cmd.ShardID,
				"candidate", cmd.NodeID,
				"expected_term", cmd.ExpectedTerm,
				"expected_epoch", cmd.ExpectedEpoch,
			)
			continue
		}
		c.recordActionOK(ctx, "elect_primary")
		if next != nil {
			c.mu.Lock()
			delete(c.initPrimarySince, cmd.ShardID)
			delete(c.unhealthyPrimarySince, cmd.ShardID)
			delete(c.slowPrimarySince, cmd.ShardID)
			c.mu.Unlock()
			t = next
		}
	}

	const stepSyncRPCBudget = 2 * time.Second
	syncBudgetExceeded := func() bool {
		return c.cfg.Clock.MonoNow()-stepStart >= stepSyncRPCBudget
	}
	var failedSyncNodes map[string]struct{}
	markFailedSyncNode := func(nodeID string, err error) {
		if nodeID == "" || err == nil {
			return
		}
		if errors.Is(err, ErrTermStale) ||
			errors.Is(err, ErrEpochMismatch) ||
			errors.Is(err, ErrTransferInProgress) ||
			errors.Is(err, ErrInvalidCommand) ||
			errors.Is(err, ErrNotPrimary) {
			return
		}
		if failedSyncNodes == nil {
			failedSyncNodes = make(map[string]struct{}, 2)
		}
		failedSyncNodes[nodeID] = struct{}{}
	}
	nodeSyncFailed := func(nodeID string) bool {
		if failedSyncNodes == nil {
			return false
		}
		_, failed := failedSyncNodes[nodeID]
		return failed
	}

	// remove a stuck fenced follower from InSync when another member remains
	// and the primary is serving and covers the commit point.  once out of
	// InSync, the follower can release its WAL records and recover by snapshot.
	for _, shardID := range sortedShardIDs(t) {
		if syncBudgetExceeded() {
			break
		}
		shard := t.Shards[shardID]
		if shard.Primary == "" || shard.MinCommittedTerm != shard.Term || len(shard.InSync) <= 1 ||
			!c.isNodeLive(t, reports, shard.Primary, nowMono) ||
			!t.IsPrimaryBootCurrent(shardID) ||
			!c.reportBootMatches(t, reports, shard.Primary) {
			continue
		}
		c.mu.Lock()
		transferInFlight := c.rebalanceInFlight && c.rebalanceInFlightShardID == shardID
		c.mu.Unlock()
		if transferInFlight {
			continue
		}
		primaryRep, ok := reports[shard.Primary]
		if !ok || nowMono >= primaryRep.GrantedUntilMono {
			continue
		}
		primarySR, ok := primaryRep.Report.Shards[shard.ShardID]
		if !ok || !primarySR.Open || primarySR.Role != "primary" || (primarySR.Term != 0 && primarySR.Term != shard.Term) {
			continue
		}
		primaryBootID := shard.PrimaryBootID
		if primaryRep.Report.BootID != "" {
			primaryBootID = primaryRep.Report.BootID
		}
		for _, followerID := range slices.Clone(shard.InSync) {
			if followerID == shard.Primary {
				continue
			}
			if !c.isNodeLive(t, reports, followerID, nowMono) || !c.reportBootMatches(t, reports, followerID) {
				continue
			}
			fRep := reports[followerID]
			fSR, hasFSR := fRep.Report.Shards[shard.ShardID]
			if !hasFSR || !fSR.Stuck || fSR.Role == "primary" || (fSR.Term != 0 && fSR.Term != shard.Term) {
				continue
			}
			if !c.canControllerLatencyShrink(t, shard, followerID, primarySR, reports) {
				continue
			}
			var (
				shrinkErr error
				nextTbl   *Table
			)
			if c.cfg.PrimaryShrinkFunc != nil {
				if syncBudgetExceeded() || nodeSyncFailed(shard.Primary) {
					c.recordActionSkippedBudget(ctx, "stuck_follower_shrink", c.cfg.Clock.MonoNow(),
						"shard_id", shard.ShardID,
						"primary", shard.Primary,
						"follower", followerID,
					)
					break
				}
				shrinkErr = c.cfg.PrimaryShrinkFunc(ctx, shard.Primary, shard.ShardID, followerID, shard.Term, shard.Epoch)
				if shrinkErr != nil {
					markFailedSyncNode(shard.Primary, shrinkErr)
				}
			} else {
				nextTbl, shrinkErr = proposeCmd(Command{
					Type:           CmdShrinkInSync,
					ShardID:        shard.ShardID,
					ExpectedEpoch:  shard.Epoch,
					ExpectedTerm:   shard.Term,
					ProposerNodeID: shard.Primary,
					ProposerBootID: primaryBootID,
					NodeID:         followerID,
				})
				if errors.Is(shrinkErr, ErrNotLeader) {
					c.clearRebalanceHealth()
					c.recordStepOutcome(ctx, "not_leader", nil)
					return nil
				}
			}
			if shrinkErr == nil {
				c.recordActionOK(ctx, "stuck_follower_shrink")
				if nextTbl != nil {
					t = nextTbl
				} else {
					t = c.coord.Table()
				}
				if t == nil {
					c.recordStepOutcome(ctx, "ok", nil)
					return nil
				}
				updatedShard, stillExists := t.Shards[shardID]
				if !stillExists ||
					len(updatedShard.InSync) <= 1 ||
					updatedShard.Primary != shard.Primary ||
					updatedShard.Term != shard.Term ||
					updatedShard.MinCommittedTerm != updatedShard.Term {
					break
				}
				shard = updatedShard
			} else if ctx.Err() != nil {
				c.recordStepOutcome(ctx, "err", ctx.Err())
				return ctx.Err()
			} else {
				c.recordActionErr(ctx, "stuck_follower_shrink", c.cfg.Clock.MonoNow(), shrinkErr,
					"shard_id", shard.ShardID,
					"shard_kind", shard.Kind.String(),
					"primary", shard.Primary,
					"follower", followerID,
				)
			}
			if syncBudgetExceeded() {
				break
			}
		}
	}

	if syncBudgetExceeded() {
		c.recordSyncBudgetCutoff(ctx, "stuck_follower_shrink", c.cfg.Clock.MonoNow())
		return nil
	}

	// Latency-triggered slow follower ShrinkInSync (gated by circuit breaker).
	for _, shardID := range sortedShardIDs(t) {
		if syncBudgetExceeded() {
			break
		}
		shard := t.Shards[shardID]
		// Latency SLA soft-shrinks never reduce a shard to single-copy RF=1.
		if shard.Primary == "" || shard.MinCommittedTerm != shard.Term || len(shard.InSync) <= 2 || !c.isNodeLive(t, reports, shard.Primary, nowMono) || !t.IsPrimaryBootCurrent(shardID) || !c.reportBootMatches(t, reports, shard.Primary) {
			continue
		}
		primaryRep, ok := reports[shard.Primary]
		if !ok || nowMono >= primaryRep.GrantedUntilMono {
			continue
		}
		primarySR, ok := primaryRep.Report.Shards[shard.ShardID]
		if !ok || !primarySR.Open || primarySR.Role != "primary" || (primarySR.Term != 0 && primarySR.Term != shard.Term) {
			continue
		}
		primaryBootID := shard.PrimaryBootID
		if primaryRep.Report.BootID != "" {
			primaryBootID = primaryRep.Report.BootID
		}
		curLSN := max(primarySR.AppliedLSN, primarySR.DurableLSN, primarySR.CommittedLSN)
		slowThresholdUS := c.slowFollowerThresholdUS(shard.Kind)
		slowDuration := c.slowFollowerDuration(shard.Kind)
		for _, followerID := range slices.Clone(shard.InSync) {
			if followerID == shard.Primary {
				continue
			}
			key := shardNodeKey{shardID: shard.ShardID, nodeID: followerID}
			ackUS := primarySR.FollowerAckP99US[followerID]
			if ackUS > slowThresholdUS {
				c.mu.Lock()
				entry, exists := c.slowFollowerSince[key]
				if !exists || entry.term != shard.Term {
					entry = slowFollowerTimer{
						term:     shard.Term,
						since:    nowMono,
						startLSN: curLSN,
					}
					c.slowFollowerSince[key] = entry
				}
				c.mu.Unlock()

				if nowMono-entry.since >= slowDuration {
					// If the shard's WAL did not advance at all during
					// SlowFollowerDuration, the shard is idle and the reported
					// latency is stale rather than sustained slowness.
					if entry.startLSN > 0 && curLSN <= entry.startLSN {
						c.mu.Lock()
						entry.since = nowMono
						c.slowFollowerSince[key] = entry
						c.mu.Unlock()
						continue
					}
					if c.canControllerLatencyShrink(t, shard, followerID, primarySR, reports) {
						if !c.AllowLatencyShrink(t, shard.ShardID, followerID, nowMono) {
							c.recordActionCircuitBreaker(ctx, "slow_follower_shrink", c.cfg.Clock.MonoNow(),
								"shard_id", shard.ShardID,
								"shard_kind", shard.Kind.String(),
								"primary", shard.Primary,
								"follower", followerID,
								"ack_p99_us", ackUS,
							)
							continue
						}
						var shrinkErr error
						if c.cfg.PrimaryShrinkFunc != nil {
							if syncBudgetExceeded() || nodeSyncFailed(shard.Primary) {
								c.recordActionSkippedBudget(ctx, "slow_follower_shrink", c.cfg.Clock.MonoNow(),
									"shard_id", shard.ShardID,
									"primary", shard.Primary,
									"follower", followerID,
								)
								break
							}
							shrinkErr = c.cfg.PrimaryShrinkFunc(ctx, shard.Primary, shard.ShardID, followerID, shard.Term, shard.Epoch)
							if shrinkErr != nil {
								markFailedSyncNode(shard.Primary, shrinkErr)
							}
							if shrinkErr == nil && c.RecordSlowShrink(followerID, shard.ShardID, nowMono) {
								if err := c.maybeAutoDegrade(ctx, followerID, shard.ShardID, proposeCmd); err != nil {
									c.recordStepOutcome(ctx, "err", err)
									return err
								}
							}
						} else {
							shrinkErr = c.ProposeLatencyShrink(ctx, shard.ShardID, followerID, shard.Primary, primaryBootID, shard.Term, shard.Epoch)
						}
						if shrinkErr == nil {
							c.recordActionOK(ctx, "slow_follower_shrink")
							c.mu.Lock()
							delete(c.slowFollowerSince, key)
							c.mu.Unlock()
							t = c.coord.Table()
							if t == nil {
								c.recordStepOutcome(ctx, "ok", nil)
								return nil
							}
							updatedShard, stillExists := t.Shards[shardID]
							if !stillExists || len(updatedShard.InSync) <= 2 || updatedShard.Primary != shard.Primary {
								break
							}
							shard = updatedShard
						} else if ctx.Err() != nil {
							c.recordStepOutcome(ctx, "err", ctx.Err())
							return ctx.Err()
						} else if !errors.Is(shrinkErr, ErrCircuitBreakerOpen) {
							c.recordActionErr(ctx, "slow_follower_shrink", c.cfg.Clock.MonoNow(), shrinkErr,
								"shard_id", shard.ShardID,
								"shard_kind", shard.Kind.String(),
								"primary", shard.Primary,
								"follower", followerID,
							)
						}
						if syncBudgetExceeded() {
							break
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

	if syncBudgetExceeded() {
		c.recordSyncBudgetCutoff(ctx, "slow_follower_shrink", c.cfg.Clock.MonoNow())
		return nil
	}

	// Slow primary detection -> zero-RF-dip TransferPrimary.
	for _, shardID := range sortedShardIDs(t) {
		if syncBudgetExceeded() {
			break
		}
		shard := t.Shards[shardID]
		if shard.Primary == "" || shard.MinCommittedTerm < shard.Term || !c.isNodeLive(t, reports, shard.Primary, nowMono) {
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			c.mu.Unlock()
			continue
		}
		primarySR, ok := reports[shard.Primary].Report.Shards[shardID]
		slowPrimaryThresholdUS := c.slowPrimaryThresholdUS(shard.Kind)
		if !ok || (primarySR.LocalApplyP99US <= slowPrimaryThresholdUS && primarySR.DiskReadP99US <= slowPrimaryThresholdUS) {
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			c.mu.Unlock()
			continue
		}

		c.mu.Lock()
		entry, exists := c.slowPrimarySince[shardID]
		if !exists || entry.term != shard.Term {
			entry = termTimer{term: shard.Term, since: nowMono}
			c.slowPrimarySince[shardID] = entry
		}
		c.mu.Unlock()

		if nowMono-entry.since < c.cfg.SlowPrimaryDuration {
			continue
		}

		target := c.pickHealthyFollowerForTransfer(t, shard, reports, nowMono)
		if target == "" {
			continue
		}
		if c.cfg.TransferPrimaryFunc != nil {
			if nodeSyncFailed(shard.Primary) {
				c.recordActionSkippedBudget(ctx, "slow_primary_transfer", c.cfg.Clock.MonoNow(),
					"shard_id", shard.ShardID,
					"from_node", shard.Primary,
					"to_node", target,
				)
				continue
			}
			if err := c.cfg.TransferPrimaryFunc(ctx, shard.Primary, shard.ShardID, target, shard.Term); err == nil {
				c.recordActionOK(ctx, "slow_primary_transfer")
				c.mu.Lock()
				delete(c.slowPrimarySince, shardID)
				delete(c.initPrimarySince, shardID)
				delete(c.unhealthyPrimarySince, shardID)
				c.mu.Unlock()
				if cur := c.coord.Table(); cur != nil {
					t = cur
				}
			} else if ctx.Err() != nil {
				c.recordStepOutcome(ctx, "err", ctx.Err())
				return ctx.Err()
			} else {
				markFailedSyncNode(shard.Primary, err)
				c.recordActionErr(ctx, "slow_primary_transfer", c.cfg.Clock.MonoNow(), err,
					"shard_id", shard.ShardID,
					"shard_kind", shard.Kind.String(),
					"from_node", shard.Primary,
					"to_node", target,
				)
			}
			if syncBudgetExceeded() {
				break
			}
			continue
		}
		if !c.cfg.AllowUnfencedTransferForTest {
			continue
		}
		next, err := proposeCmd(Command{
			Type:            CmdTransferPrimary,
			ShardID:         shard.ShardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    shard.Term,
			ProposerNodeID:  shard.Primary,
			ProposerBootID:  shard.PrimaryBootID,
			FromNode:        shard.Primary,
			ToNode:          target,
			CandidateBootID: t.Nodes[target].BootID,
		})
		if err == nil {
			c.recordActionOK(ctx, "slow_primary_transfer")
			c.mu.Lock()
			delete(c.slowPrimarySince, shardID)
			delete(c.initPrimarySince, shardID)
			delete(c.unhealthyPrimarySince, shardID)
			c.mu.Unlock()
			t = next
		} else if ctx.Err() != nil {
			c.recordStepOutcome(ctx, "err", ctx.Err())
			return ctx.Err()
		} else if errors.Is(err, ErrNotLeader) {
			c.clearRebalanceHealth()
			c.recordStepOutcome(ctx, "not_leader", nil)
			return nil
		} else {
			c.recordActionErr(ctx, "slow_primary_transfer", c.cfg.Clock.MonoNow(), err,
				"shard_id", shard.ShardID,
				"shard_kind", shard.Kind.String(),
				"from_node", shard.Primary,
				"to_node", target,
			)
		}
	}

	if syncBudgetExceeded() {
		c.recordSyncBudgetCutoff(ctx, "slow_primary_transfer", c.cfg.Clock.MonoNow())
		return nil
	}

	// Planned RF+1 replica moves for degraded, operator-draining, removed, or
	// long-dead nodes (past ReplaceAfter). Boot-scoped shutdown drains do not
	// trigger immediate replacement here.
	for _, shardID := range sortedShardIDs(t) {
		if syncBudgetExceeded() {
			break
		}
		shard := t.Shards[shardID]
		unhealthy := expired.replicasNeedingReplacement(t, shard)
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
		if cmd.Type == CmdShrinkInSync {
			if c.cfg.PrimaryShrinkFunc == nil {
				continue
			}
			if nodeSyncFailed(shard.Primary) {
				c.recordActionSkippedBudget(ctx, "replace_replica", c.cfg.Clock.MonoNow(),
					"shard_id", cmd.ShardID,
					"cmd", cmd.Type,
					"primary", shard.Primary,
					"node_id", cmd.NodeID,
				)
				continue
			}
			if err := c.cfg.PrimaryShrinkFunc(ctx, shard.Primary, cmd.ShardID, cmd.NodeID, shard.Term, shard.Epoch); err != nil {
				if ctx.Err() != nil {
					c.recordStepOutcome(ctx, "err", ctx.Err())
					return ctx.Err()
				}
				markFailedSyncNode(shard.Primary, err)
				c.recordActionErr(ctx, "replace_replica", c.cfg.Clock.MonoNow(), err,
					"shard_id", cmd.ShardID,
					"cmd", cmd.Type,
					"primary", shard.Primary,
					"node_id", cmd.NodeID,
				)
				if syncBudgetExceeded() {
					break
				}
				continue
			}
			c.recordActionOK(ctx, "replace_replica")
			t = c.coord.Table()
			if syncBudgetExceeded() {
				break
			}
			continue
		}
		if cmd.Type == CmdTransferPrimary {
			if _, ineligible := transferTargetReportIneligible(t, shard, cmd.ToNode, reports, nowMono, c.cfg.NodeDeadAfter, true); ineligible {
				continue
			}
			if c.cfg.TransferPrimaryFunc != nil {
				if nodeSyncFailed(cmd.FromNode) {
					c.recordActionSkippedBudget(ctx, "replace_replica", c.cfg.Clock.MonoNow(),
						"shard_id", cmd.ShardID,
						"cmd", cmd.Type,
						"from_node", cmd.FromNode,
						"to_node", cmd.ToNode,
					)
					continue
				}
				if err := c.cfg.TransferPrimaryFunc(ctx, cmd.FromNode, cmd.ShardID, cmd.ToNode, shard.Term); err == nil {
					c.recordActionOK(ctx, "replace_replica")
					c.mu.Lock()
					delete(c.initPrimarySince, cmd.ShardID)
					delete(c.unhealthyPrimarySince, cmd.ShardID)
					delete(c.slowPrimarySince, cmd.ShardID)
					c.mu.Unlock()
					if cur := c.coord.Table(); cur != nil {
						t = cur
					}
				} else if ctx.Err() != nil {
					c.recordStepOutcome(ctx, "err", ctx.Err())
					return ctx.Err()
				} else {
					markFailedSyncNode(cmd.FromNode, err)
					c.recordActionErr(ctx, "replace_replica", c.cfg.Clock.MonoNow(), err,
						"shard_id", cmd.ShardID,
						"cmd", cmd.Type,
						"from_node", cmd.FromNode,
						"to_node", cmd.ToNode,
					)
				}
				if syncBudgetExceeded() {
					break
				}
				continue
			}
			if !c.cfg.AllowUnfencedTransferForTest {
				continue
			}
			cmd.ProposerNodeID = cmd.FromNode
			cmd.ProposerBootID = shard.PrimaryBootID
		}
		next, err := proposeCmd(cmd)
		if err == nil {
			c.recordActionOK(ctx, "replace_replica")
			if cmd.Type == CmdTransferPrimary {
				c.mu.Lock()
				delete(c.initPrimarySince, cmd.ShardID)
				delete(c.unhealthyPrimarySince, cmd.ShardID)
				delete(c.slowPrimarySince, cmd.ShardID)
				c.mu.Unlock()
			}
			t = next
		} else if ctx.Err() != nil {
			c.recordStepOutcome(ctx, "err", ctx.Err())
			return ctx.Err()
		} else if errors.Is(err, ErrNotLeader) {
			c.clearRebalanceHealth()
			c.recordStepOutcome(ctx, "not_leader", nil)
			return nil
		} else {
			c.recordActionErr(ctx, "replace_replica", c.cfg.Clock.MonoNow(), err,
				"shard_id", cmd.ShardID,
				"cmd", cmd.Type,
				"node_id", cmd.NodeID,
			)
		}
	}

	if syncBudgetExceeded() {
		c.recordSyncBudgetCutoff(ctx, "replace_replica", c.cfg.Clock.MonoNow())
		return nil
	}

	// Automatic paced, AZ-aware voluntary replica rebalancing: drives any
	// in-flight voluntary RF+1 moves to completion and starts new moves when a
	// shard-kind pool is fully healthy, settled, and skewed by >= 2 replicas.
	var err error
	t, err = c.rebalanceReplicas(
		ctx,
		t,
		reports,
		nowMono,
		leader,
		expired,
		proposeCmd,
		syncBudgetExceeded,
		nodeSyncFailed,
		markFailedSyncNode,
		&balance,
	)
	if err != nil {
		c.recordStepOutcome(ctx, "err", err)
		return err
	}
	if t == nil {
		c.recordStepOutcome(ctx, "not_leader", nil)
		return nil
	}
	if syncBudgetExceeded() {
		c.recordSyncBudgetCutoff(ctx, "rebalance_replicas", c.cfg.Clock.MonoNow())
		return nil
	}

	// Periodic primary rebalancing: once a shard-kind pool is fully healthy
	// and settled, pace fenced primary transfers (at most one per interval) to
	// eliminate post-failover consolidation whenever primary count skew >= 2.
	if err := c.rebalancePrimaries(ctx, t, reports, nowMono, asyncRebalance, proposeCmd); err != nil {
		c.recordStepOutcome(ctx, "err", err)
		return err
	}

	// Drive any active logical partition migrations (Steps 1..7) strictly from
	// durable control-plane Table state. When invoked from Controller.loop
	// (asyncRebalance == true), launch a single-flight bounded goroutine so
	// snapshot transfers never stall failover reconciliation ticks.
	if c.partMover != nil {
		if cur := c.coord.Table(); cur != nil {
			t = cur
		}
		if tableHasActivePartitionMigration(t) {
			if asyncRebalance {
				c.mu.Lock()
				alreadyRunning := c.partMoveInFlight
				if !alreadyRunning {
					c.partMoveInFlight = true
				}
				c.mu.Unlock()
				if !alreadyRunning {
					stepTbl := t
					stepReports := reports
					stepMono := nowMono
					stepTerm := leaderTerm
					c.partMoveWG.Add(1)
					go func() {
						defer c.partMoveWG.Done()
						defer func() {
							c.mu.Lock()
							c.partMoveInFlight = false
							c.mu.Unlock()
						}()
						_ = c.runPartitionMoveStep(ctx, stepTerm, stepTbl, stepReports, stepMono)
					}()
				}
			} else {
				moveErr := c.runPartitionMoveStep(ctx, leaderTerm, t, reports, nowMono)
				if moveErr != nil {
					if ctx.Err() != nil {
						c.recordStepOutcome(ctx, "err", ctx.Err())
						return ctx.Err()
					}
					if errors.Is(moveErr, ErrNotLeader) {
						c.clearRebalanceHealth()
						c.recordStepOutcome(ctx, "not_leader", nil)
						return nil
					}
				}
			}
		}
	}

	c.recordStepOutcome(ctx, "ok", nil)
	return nil
}

// PlanElect computes CmdElectPrimary commands for shards whose primary is
// missing, dead, unhealthy, or requires authoritative restart recovery. It
// enforces the coordinator leadership grace window after Raft leader turnover;
// per-shard lease expiry is enforced locally by the newly elected primary via
// ShardRow.WaitLeaseBeforeOpen and table-gated coordinator lease renewals.
func (c *Controller) PlanElect(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) []Command {
	graceUntil, isLeader := c.coordGraceState()
	if !isLeader {
		return nil
	}
	return c.planElectWithGrace(ctx, t, reports, nowMono, graceUntil)
}

func (c *Controller) planElectWithGrace(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	graceUntil time.Duration,
) []Command {
	if t == nil || nowMono < graceUntil {
		return nil
	}
	leaseTTL := c.cfg.LeaseTTL
	maxDrift := c.cfg.MaxDrift
	if t.LeaseTTLMS > 0 {
		leaseTTL = t.LeaseTTL()
	}
	if t.MaxDriftMS > 0 {
		maxDrift = t.MaxDrift()
	}
	var minUnreportedDeadAt time.Duration
	if graceUntil > 0 && graceUntil < math.MaxInt64 {
		becameLeaderAt := graceUntil - leaseTTL - maxDrift
		minUnreportedDeadAt = becameLeaderAt + c.cfg.NodeDeadAfter
	}

	var cmds []Command
	for _, shardID := range sortedShardIDs(t) {
		shard := t.Shards[shardID]

		primaryLive := shard.Primary != "" && c.isNodeLive(t, reports, shard.Primary, nowMono)
		primaryRebooted := shard.Primary != "" && !t.IsPrimaryBootCurrent(shardID)
		primaryUnhealthy := false
		if primaryLive {
			pRep := reports[shard.Primary]
			bootMatches := c.reportBootMatches(t, reports, shard.Primary)
			sr, hasSR := pRep.Report.Shards[shardID]
			unhealthyReport := bootMatches && (!hasSR || sr.NeedsCatchup || sr.Term < shard.Term || (sr.Term == shard.Term && sr.Role != "" && (!sr.Open || sr.Role == "recovering")))
			if unhealthyReport {
				// Track legitimate ModeInit lease-drain promotion separately from
				// post-open, missing-shard, or refused-promotion unhealthy tracking
				// so WaitLeaseBeforeOpen wait time never bleeds into the 2*leaseTTL
				// unhealthy timer.
				if hasSR && sr.Term == shard.Term && sr.Role == "init" && !sr.NeedsCatchup && shard.MinCommittedTerm < shard.Term {
					c.mu.Lock()
					delete(c.unhealthyPrimarySince, shardID)
					entry, exists := c.initPrimarySince[shardID]
					if !exists || entry.term != shard.Term {
						entry = termTimer{term: shard.Term, since: nowMono}
						c.initPrimarySince[shardID] = entry
					}
					c.mu.Unlock()
					if nowMono-entry.since >= leaseTTL+maxDrift+2*time.Second {
						primaryUnhealthy = true
					}
				} else {
					c.mu.Lock()
					delete(c.initPrimarySince, shardID)
					entry, exists := c.unhealthyPrimarySince[shardID]
					if !exists || entry.term != shard.Term {
						entry = termTimer{term: shard.Term, since: nowMono}
						c.unhealthyPrimarySince[shardID] = entry
					}
					c.mu.Unlock()
					if nowMono-entry.since >= 2*leaseTTL {
						primaryUnhealthy = true
					}
				}
			} else {
				c.mu.Lock()
				delete(c.initPrimarySince, shardID)
				delete(c.unhealthyPrimarySince, shardID)
				c.mu.Unlock()
			}
		} else {
			c.mu.Lock()
			delete(c.initPrimarySince, shardID)
			delete(c.unhealthyPrimarySince, shardID)
			c.mu.Unlock()
		}

		if primaryLive && !primaryUnhealthy && !primaryRebooted && len(shard.InSync) > 0 {
			c.mu.Lock()
			delete(c.wipedPrimaryLogAt, shardID)
			c.mu.Unlock()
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
			if c.maybeLogWipedPrimaryNoCandidate(t, shard, reports, nowMono, primaryLive, primaryRebooted, primaryUnhealthy) {
				c.recordFailoverBlocked(ctx, "wiped_primary", nowMono, false)
			} else {
				c.recordFailoverBlocked(ctx, "no_candidate", nowMono, true,
					"shard_id", shard.ShardID,
					"shard_kind", shard.Kind.String(),
					"primary", shard.Primary,
					"in_sync", shard.InSync,
					"min_committed_term", shard.MinCommittedTerm,
				)
			}
			continue
		}
		c.mu.Lock()
		delete(c.wipedPrimaryLogAt, shardID)
		c.mu.Unlock()

		// Build the explicit post-election InSync set, pruning the dead/failed
		// prior primary and any dead, rebooted, or diverged peers while
		// preserving healthy surviving followers on RF=3.
		newInSync := []string{cand.NodeID}
		if !cand.AuthoritativeRestart {
			for _, n := range shard.InSync {
				if n == shard.Primary || n == cand.NodeID {
					continue
				}
				if !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
					continue
				}
				if sr, hasSR := reports[n].Report.Shards[shard.ShardID]; hasSR && (sr.NeedsCatchup || sr.Role == "catchup" || sr.Role == "recovering") {
					continue
				}
				newInSync = append(newInSync, n)
			}
		}

		candBootID := t.Nodes[cand.NodeID].BootID
		if rep, ok := reports[cand.NodeID]; ok && rep.Report.BootID != "" {
			candBootID = rep.Report.BootID
		}
		cmds = append(cmds, Command{
			Type:                 CmdElectPrimary,
			ShardID:              shard.ShardID,
			ExpectedEpoch:        shard.Epoch,
			ExpectedTerm:         shard.Term,
			NodeID:               cand.NodeID,
			CandidateBootID:      candBootID,
			CandidateTerm:        cand.LastTerm,
			AuthoritativeRestart: cand.AuthoritativeRestart,
			NewInSync:            newInSync,
		})
	}
	return cmds
}

// maybeLogWipedPrimaryNoCandidate emits a rate-limited error when a live
// rebooted or unhealthy primary is stuck in mode="init" with LastTerm below
// MinCommittedTerm and selectElectCandidate finds no eligible ISR candidate
// (wiped sole-ISR primary disaster condition). It returns true when the wiped
// primary condition matched.
func (c *Controller) maybeLogWipedPrimaryNoCandidate(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	primaryLive bool,
	primaryRebooted bool,
	primaryUnhealthy bool,
) bool {
	if shard.Primary == "" || !primaryLive || (!primaryRebooted && !primaryUnhealthy) {
		return false
	}
	if !c.reportBootMatches(t, reports, shard.Primary) {
		return false
	}
	sr, hasSR := reports[shard.Primary].Report.Shards[shard.ShardID]
	if !hasSR || sr.Role != "init" || sr.LastTerm >= shard.MinCommittedTerm {
		return false
	}

	c.mu.Lock()
	if c.wipedPrimaryLogAt == nil {
		c.wipedPrimaryLogAt = map[uint32]time.Duration{}
	}
	if lastLogAt, logged := c.wipedPrimaryLogAt[shard.ShardID]; logged && nowMono-lastLogAt < wipedPrimaryLogInterval {
		c.mu.Unlock()
		return true
	}
	c.wipedPrimaryLogAt[shard.ShardID] = nowMono
	c.mu.Unlock()

	c.log().Error(
		"cluster: shard cannot auto-failover; primary has wiped or stale WAL below MinCommittedTerm and no eligible ISR candidate",
		"shard_id", shard.ShardID,
		"shard_kind", shard.Kind.String(),
		"primary", shard.Primary,
		"last_term", sr.LastTerm,
		"min_committed_term", shard.MinCommittedTerm,
		"in_sync", shard.InSync,
	)
	return true
}

// ElectCandidate captures the fields used to deterministically rank failover
// candidates. Exported so model checkers and tests share the exact production
// ranking function without duplicating logic.
type ElectCandidate struct {
	NodeID               string
	LastTerm             uint64
	AppliedLSN           uint64
	DurableLSN           uint64
	InSync               bool
	AuthoritativeRestart bool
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

func reportBootMatchesTable(t *Table, reports map[string]NodeReportState, nodeID string) bool {
	if t == nil || reports == nil {
		return false
	}
	nodeRow, ok := t.Nodes[nodeID]
	if !ok {
		return false
	}
	rep, hasRep := reports[nodeID]
	if !hasRep {
		return false
	}
	// Reject any report whose BootID does not match the node's current
	// registered BootID (including an empty BootID when the node has one) so
	// stale or unauthenticated reports cannot influence ranking.
	if nodeRow.BootID != "" && rep.Report.BootID != nodeRow.BootID {
		return false
	}
	return true
}

// transferTargetReportIneligible reads the latest report of a planned primary
// transfer target.  it refuses a target with a boot that is not in the table,
// a target that needs catchup, recovers, starts or is stuck, a LastTerm below
// MinCommittedTerm, or a DurableLSN below the CommittedLSN of a live primary.
// without it the primary is fenced for a transfer that fails.  a missing
// report does not refuse the target, and the primary checks it again.
//
// with strictReportFreshness, which the controller loops use, a report from
// an older epoch also refuses the target until its next report.  without it,
// which the admin RPC uses, only a current report or a definite fault refuses
// the target.
func transferTargetReportIneligible(
	t *Table,
	shard ShardRow,
	toNode string,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	deadAfter time.Duration,
	strictReportFreshness bool,
) (string, bool) {
	if t == nil || reports == nil {
		return "", false
	}
	rep, hasRep := reports[toNode]
	if !hasRep {
		return "", false
	}
	if !reportBootMatchesTable(t, reports, toNode) {
		return fmt.Sprintf("boot mismatch (report=%q table=%q)", rep.Report.BootID, t.Nodes[toNode].BootID), true
	}
	sr, hasSR := rep.Report.Shards[shard.ShardID]
	if !hasSR {
		return "", false
	}
	if sr.NeedsCatchup || sr.Role == "catchup" || sr.Role == "recovering" || sr.Role == "init" {
		return fmt.Sprintf("role=%q needs_catchup=%v", sr.Role, sr.NeedsCatchup), true
	}
	// a stuck follower is fenced and pins the shared WAL.  as primary it
	// cannot serve writes.
	if sr.Stuck {
		return "stuck", true
	}
	reportAtCurrentEpoch := sr.Epoch == 0 || sr.Epoch >= shard.Epoch
	if (strictReportFreshness || reportAtCurrentEpoch) && sr.LastTerm < shard.MinCommittedTerm {
		return fmt.Sprintf("last_term=%d < min_committed_term=%d", sr.LastTerm, shard.MinCommittedTerm), true
	}
	if shard.Primary != "" && reportBootMatchesTable(t, reports, shard.Primary) {
		pRep := reports[shard.Primary]
		primaryLive := deadAfter <= 0 || nowMono-pRep.ReceivedMono <= deadAfter
		if primaryLive {
			if primarySR, hasPrimarySR := pRep.Report.Shards[shard.ShardID]; hasPrimarySR && sr.DurableLSN < primarySR.CommittedLSN {
				// under steady writes a follower report that arrived before the
				// primary report is always below its commit point.  the transfer
				// flush waits for the durable ack of the target, so only a newer
				// report or an empty WAL refuses the target here.
				compareDurable := rep.ReceivedMono >= pRep.ReceivedMono || sr.DurableLSN == 0
				if compareDurable && (strictReportFreshness || reportAtCurrentEpoch) {
					return fmt.Sprintf("durable_lsn=%d < primary_committed_lsn=%d", sr.DurableLSN, primarySR.CommittedLSN), true
				}
			}
		}
	}
	return "", false
}

func (c *Controller) reportBootMatches(t *Table, reports map[string]NodeReportState, nodeID string) bool {
	return reportBootMatchesTable(t, reports, nodeID)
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
		// Pass 1: prefer live InSync peers other than the current primary when
		// failing over away from a dead, unhealthy, or rebooted primary.
		// Prefer non-draining peers so draining nodes (both operator and
		// boot-scoped shutdown drains) are not elected as primary while a
		// healthy peer is available; fall back to draining peers only if no
		// non-draining candidate is eligible.
		var (
			bestDraining  ElectCandidate
			foundDraining bool
		)
		for _, n := range shard.InSync {
			if n == shard.Primary || !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
				continue
			}
			sr, hasSR := reports[n].Report.Shards[shard.ShardID]
			if !hasSR || sr.NeedsCatchup || sr.Role == "catchup" || sr.Role == "recovering" {
				continue
			}
			if sr.LastTerm < shard.MinCommittedTerm {
				continue
			}
			cand := ElectCandidate{
				NodeID:     n,
				LastTerm:   sr.LastTerm,
				AppliedLSN: sr.AppliedLSN,
				DurableLSN: sr.DurableLSN,
				InSync:     true,
			}
			if node, ok := t.Nodes[n]; ok && node.Drain {
				if !foundDraining || BetterElectCandidate(cand, bestDraining) {
					bestDraining = cand
					foundDraining = true
				}
				continue
			}
			if !found || BetterElectCandidate(cand, best) {
				best = cand
				found = true
			}
		}
		if found {
			return best, true
		}
		if foundDraining {
			return bestDraining, true
		}

		// Pass 2: evaluate all live InSync replicas (including a rebooted
		// primary or sole survivor after power loss). If the current term's
		// barrier was never confirmed (MinCommittedTerm < Term), members of
		// PreBarrierInSync from the last confirmed term remain eligible
		// authoritative-restart candidates.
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
		bestDraining = ElectCandidate{}
		foundDraining = false
		for _, n := range eligible {
			if !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
				continue
			}
			sr, hasSR := reports[n].Report.Shards[shard.ShardID]
			if !hasSR || sr.NeedsCatchup || sr.Role == "catchup" || sr.Role == "recovering" {
				continue
			}
			if sr.LastTerm < shard.MinCommittedTerm {
				continue
			}
			inSync := slices.Contains(shard.InSync, n)
			cand := ElectCandidate{
				NodeID:               n,
				LastTerm:             sr.LastTerm,
				AppliedLSN:           sr.AppliedLSN,
				DurableLSN:           sr.DurableLSN,
				InSync:               inSync,
				AuthoritativeRestart: !inSync,
			}
			if node, ok := t.Nodes[n]; ok && node.Drain {
				if !foundDraining || BetterElectCandidate(cand, bestDraining) {
					bestDraining = cand
					foundDraining = true
				}
				continue
			}
			if !found || BetterElectCandidate(cand, best) {
				best = cand
				found = true
			}
		}
		if found {
			return best, true
		}
		return bestDraining, foundDraining
	}

	// Full empty-ISR recovery: only when len(shard.InSync) == 0, evaluate
	// every live replica that reported durable WAL state satisfying
	// MinCommittedTerm.
	for _, n := range shard.Replicas {
		if !c.isNodeLive(t, reports, n, nowMono) || !c.reportBootMatches(t, reports, n) {
			continue
		}
		sr, hasSR := reports[n].Report.Shards[shard.ShardID]
		if !hasSR || sr.NeedsCatchup || sr.Role == "catchup" || sr.Role == "recovering" {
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
// (LastTerm, DurableLSN, AppliedLSN, InSync membership, ascending NodeID).
func BetterElectCandidate(a, b ElectCandidate) bool {
	if a.LastTerm != b.LastTerm {
		return a.LastTerm > b.LastTerm
	}
	if a.DurableLSN != b.DurableLSN {
		return a.DurableLSN > b.DurableLSN
	}
	if a.AppliedLSN != b.AppliedLSN {
		return a.AppliedLSN > b.AppliedLSN
	}
	if a.InSync != b.InSync {
		return a.InSync
	}
	return a.NodeID < b.NodeID
}

func (c *Controller) slowFollowerThresholdUS(kind ShardKind) uint64 {
	if kind == ShardKindKV || kind == ShardKindQueue {
		return c.cfg.KVSlowFollowerThresholdUS
	}
	return c.cfg.SlowFollowerThresholdUS
}

func (c *Controller) slowFollowerDuration(kind ShardKind) time.Duration {
	if kind == ShardKindKV || kind == ShardKindQueue {
		return c.cfg.KVSlowFollowerDuration
	}
	return c.cfg.SlowFollowerDuration
}

func (c *Controller) slowPrimaryThresholdUS(kind ShardKind) uint64 {
	if kind == ShardKindKV {
		return c.cfg.KVSlowPrimaryThresholdUS
	}
	return c.cfg.SlowPrimaryThresholdUS
}

func (c *Controller) slowPrimaryHealthyFollowerUS(kind ShardKind) uint64 {
	if kind == ShardKindKV {
		return c.cfg.KVSlowPrimaryHealthyFollowerUS
	}
	return c.cfg.SlowPrimaryHealthyFollowerUS
}

func (c *Controller) antiFlapHealthyLatencyUS(kind ShardKind) uint64 {
	if kind == ShardKindKV {
		return c.cfg.KVAntiFlapHealthyLatencyUS
	}
	return c.cfg.AntiFlapHealthyLatencyUS
}

// CanMarkNodeDegraded reports whether marking nodeID degraded leaves a strict
// majority of active (non-removed, non-draining) nodes healthy globally AND
// leaves at least max(poolActive/2+1, RF) healthy nodes in every shard-kind
// pool served by nodeID. When live coordinator reports are available, dead,
// silent, or stale-boot nodes are not counted as healthy.
func (c *Controller) CanMarkNodeDegraded(t *Table, nodeID string) bool {
	if c.coord != nil {
		if reports := c.coord.LatestReports(); len(reports) > 0 {
			return c.canMarkNodeDegradedLive(t, reports, c.cfg.Clock.MonoNow(), nodeID)
		}
	}
	return c.canMarkNodeDegradedLive(t, nil, 0, nodeID)
}

// CanMarkNodeDegradedWithReports reports whether marking nodeID degraded leaves
// a strict majority of active (non-removed, non-draining) nodes live,
// boot-current, and non-degraded globally AND at least max(poolActive/2+1, RF)
// such nodes in every shard-kind pool served by nodeID, evaluating liveness
// against reports at nowMono.
func (c *Controller) CanMarkNodeDegradedWithReports(t *Table, reports map[string]NodeReportState, nowMono time.Duration, nodeID string) bool {
	return c.canMarkNodeDegradedLive(t, reports, nowMono, nodeID)
}

// isNodePlacementEligible reports whether nodeID is live and reporting for its
// current registered boot incarnation, aligning auto-quarantine spare capacity
// checks with replacement replica placement eligibility.
func (c *Controller) isNodePlacementEligible(t *Table, reports map[string]NodeReportState, nodeID string, nowMono time.Duration) bool {
	return c.isNodeLive(t, reports, nodeID, nowMono) && c.reportBootMatches(t, reports, nodeID)
}

// canMarkNodeDegradedLive reports whether marking nodeID degraded preserves
// global strict majority and at least max(poolActive/2+1, RF) healthy,
// placement-eligible (when reports != nil) peers in every active shard-kind
// pool served by nodeID so quarantined shards can actually be evacuated without
// losing RF.
func (c *Controller) canMarkNodeDegradedLive(t *Table, reports map[string]NodeReportState, nowMono time.Duration, nodeID string) bool {
	if t == nil {
		return false
	}
	var isLiveHealthy func(NodeRow) bool
	if reports != nil {
		isLiveHealthy = func(n NodeRow) bool {
			return c.isNodePlacementEligible(t, reports, n.ID, nowMono)
		}
	}
	return t.CanAutoQuarantineNode(nodeID, isLiveHealthy)
}

// isClusterWideLatencySpike reports whether multiple distinct live follower
// nodes are simultaneously reporting ack latency above the shard kind's
// threshold. When multiple peers spike together, the cluster is experiencing
// shared workload pressure rather than a single failing node, so latency-based
// shrinks would trigger a cluster-wide cascade without helping.
func (c *Controller) isClusterWideLatencySpike(t *Table, kind ShardKind, nowMono time.Duration) bool {
	if t == nil {
		return false
	}
	reports := c.coord.LatestReports()
	spikingNodes := make(map[string]struct{})
	for _, s := range t.Shards {
		if s.Kind != kind || s.Primary == "" {
			continue
		}
		rep, ok := reports[s.Primary]
		if !ok || nowMono-rep.ReceivedMono > c.cfg.NodeDeadAfter {
			continue
		}
		sr, ok := rep.Report.Shards[s.ShardID]
		if !ok || sr.Role != "primary" || (sr.Term != 0 && sr.Term != s.Term) {
			continue
		}
		threshold := c.slowFollowerThresholdUS(s.Kind)
		for fID, ackUS := range sr.FollowerAckP99US {
			if ackUS <= threshold || fID == s.Primary || !slices.Contains(s.InSync, fID) {
				continue
			}
			if !c.isNodeLive(t, reports, fID, nowMono) {
				continue
			}
			spikingNodes[fID] = struct{}{}
			if len(spikingNodes) >= 2 {
				return true
			}
		}
	}
	return false
}

// AllowLatencyShrink reports whether a latency-triggered ShrinkInSync of
// followerID on shardID is permitted. Latency SLA soft-shrinks never reduce a
// shard's InSync set down to single-copy RF=1 (len(InSync) <= 2); only hard
// AckTimeout shrinks (ProposeTimeoutShrink) may shrink InSync to 1.
func (c *Controller) AllowLatencyShrink(t *Table, shardID uint32, followerID string, nowMono time.Duration) bool {
	if t == nil {
		return false
	}
	shard, ok := t.Shards[shardID]
	if !ok || len(shard.InSync) <= 2 || followerID == shard.Primary || !slices.Contains(shard.InSync, followerID) {
		return false
	}
	return c.allowShrinkCircuitBreaker(t, shardID, followerID, nowMono)
}

// allowShrinkCircuitBreaker enforces the cluster-wide latency spike guard, RF=1
// circuit breaker, and correlated cross-AZ brownout guard. Unlike
// AllowLatencyShrink, it permits shrinking len(InSync) == 2 down to 1 when the
// guards pass (used by ProposeTimeoutShrink for live peers).
func (c *Controller) allowShrinkCircuitBreaker(t *Table, shardID uint32, followerID string, nowMono time.Duration) bool {
	if t == nil {
		return false
	}
	shard, ok := t.Shards[shardID]
	if !ok || len(shard.InSync) <= 1 || followerID == shard.Primary || !slices.Contains(shard.InSync, followerID) {
		return false
	}

	if c.isClusterWideLatencySpike(t, shard.Kind, nowMono) {
		return false
	}

	// Only gate shrinks that would drop this shard to RF=1.
	if t.RF > 1 && len(shard.InSync)-1 == 1 {
		rf1Count := 0
		total := 0
		switch {
		case shard.Kind == ShardKindRun && len(t.RunShardIDs) > 0:
			total = len(t.RunShardIDs)
			for _, id := range t.RunShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		case shard.Kind == ShardKindIdem && len(t.IdemShardIDs) > 0:
			total = len(t.IdemShardIDs)
			for _, id := range t.IdemShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		case shard.Kind == ShardKindKV && len(t.KVShardIDs) > 0:
			total = len(t.KVShardIDs)
			for _, id := range t.KVShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		case shard.Kind == ShardKindQueue && len(t.QueueShardIDs) > 0:
			total = len(t.QueueShardIDs)
			for _, id := range t.QueueShardIDs {
				if len(t.Shards[id].InSync) == 1 {
					rf1Count++
				}
			}
		default:
			total = len(t.Shards)
			for _, s := range t.Shards {
				if len(s.InSync) == 1 {
					rf1Count++
				}
			}
		}
		// count this shard too, or the shrink itself can pass the limit.
		if total > 0 && float64(rf1Count+1)/float64(total) > c.cfg.RF1CircuitBreakerRatio {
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
		if !ok || sr.Role != "primary" || (sr.Term != 0 && sr.Term != s.Term) {
			continue
		}
		threshold := c.slowFollowerThresholdUS(s.Kind)
		for fID, ackUS := range sr.FollowerAckP99US {
			if ackUS <= threshold {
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
				spThreshold := c.slowFollowerThresholdUS(t.Shards[sid].Kind)
				if fSR, hasSR := fRep.Report.Shards[sid]; hasSR && fSR.LocalApplyP99US > spThreshold {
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
		if !c.reportBootMatches(t, reports, id) {
			continue
		}
		if rep, ok := reports[id]; ok {
			if sr, hasSR := rep.Report.Shards[shard.ShardID]; hasSR && !sr.NeedsCatchup && sr.Role != "recovering" && max(sr.AppliedLSN, sr.DurableLSN) >= primarySR.CommittedLSN {
				otherCovers = true
			}
		}
	}
	if otherInSync > 0 && otherCovers {
		return true
	}
	return primarySR.DurableLSN >= primarySR.CommittedLSN
}

// ProposeLatencyShrink validates caller-supplied primary ownership and term/epoch
// against the current table, verifies primary liveness and commit coverage,
// checks the RF=1 circuit breaker, proposes CmdShrinkInSync using the caller's
// exact proposer identity, updates anti-flap quarantine history, and marks
// followerID Degraded when its slow-shrink count reaches AntiFlapMaxShrinks.
func (c *Controller) ProposeLatencyShrink(
	ctx context.Context,
	shardID uint32,
	followerID string,
	proposerNodeID string,
	proposerBootID string,
	expectedTerm uint64,
	expectedEpoch uint64,
) error {
	nowMono := c.cfg.Clock.MonoNow()
	t := c.coord.Table()
	if t == nil {
		return ErrShardNotFound
	}
	shard, ok := t.Shards[shardID]
	if !ok {
		return ErrShardNotFound
	}
	if proposerNodeID == "" || proposerNodeID != shard.Primary {
		return ErrNotPrimary
	}
	if proposerBootID == "" || shard.PrimaryBootID == "" || proposerBootID != shard.PrimaryBootID || !t.IsPrimaryBootCurrent(shardID) {
		return ErrNotPrimary
	}
	if expectedTerm != shard.Term {
		return ErrTermStale
	}
	if expectedEpoch != shard.Epoch {
		return ErrEpochMismatch
	}
	if shard.MinCommittedTerm != shard.Term {
		return ErrInvalidCommand
	}
	reports := c.coord.LatestReports()
	pRep, hasRep := reports[proposerNodeID]
	if !hasRep || !c.isNodeLive(t, reports, proposerNodeID, nowMono) || nowMono >= pRep.GrantedUntilMono || !t.IsPrimaryBootCurrent(shardID) || !c.reportBootMatches(t, reports, proposerNodeID) {
		return ErrNotPrimary
	}
	primarySR, hasPrimarySR := pRep.Report.Shards[shardID]
	if !hasPrimarySR || !primarySR.Open || primarySR.Role != "primary" || (primarySR.Term != 0 && primarySR.Term != shard.Term) {
		return ErrNotPrimary
	}
	if !c.canControllerLatencyShrink(t, shard, followerID, primarySR, reports) {
		return ErrInvalidCommand
	}
	if !c.AllowLatencyShrink(t, shardID, followerID, nowMono) {
		c.recordActionCircuitBreaker(ctx, "slow_follower_shrink", nowMono,
			"shard_id", shardID,
			"shard_kind", shard.Kind.String(),
			"primary", proposerNodeID,
			"follower", followerID,
		)
		return ErrCircuitBreakerOpen
	}
	if _, err := c.coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  expectedEpoch,
		ExpectedTerm:   expectedTerm,
		ProposerNodeID: proposerNodeID,
		ProposerBootID: proposerBootID,
		NodeID:         followerID,
	}); err != nil {
		return err
	}

	if c.RecordSlowShrink(followerID, shardID, nowMono) {
		_ = c.maybeAutoDegrade(ctx, followerID, shardID, nil)
	}
	return nil
}

// maybeAutoDegrade serializes check-and-propose auto-quarantine transitions so
// concurrent Step and ProposeLatencyShrink calls cannot both pass the pool
// capacity check against the same snapshot and over-quarantine a pool.
func (c *Controller) maybeAutoDegrade(
	ctx context.Context,
	followerID string,
	shardID uint32,
	proposeFn func(Command) (*Table, error),
) error {
	select {
	case c.quarantineSem <- struct{}{}:
		defer func() { <-c.quarantineSem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	var (
		curTbl     *Table
		curReports map[string]NodeReportState
	)
	if proposeFn == nil {
		leaderTerm, fenced, tbl, snap := c.leaderSnapshot()
		if !snap.IsLeader || tbl == nil {
			return nil
		}
		curTbl = tbl
		curReports = snap.Reports
		proposeFn = func(cmd Command) (*Table, error) {
			if fenced {
				return c.coord.(termFencedCoordinator).ProposeForTerm(ctx, leaderTerm, cmd)
			}
			if !c.coord.IsLeader() {
				return nil, ErrNotLeader
			}
			return c.coord.Propose(ctx, cmd)
		}
	} else {
		curTbl = c.coord.Table()
		if curTbl == nil {
			return nil
		}
		curReports = c.coord.LatestReports()
	}

	node, exists := curTbl.Nodes[followerID]
	if !exists || node.Degraded || !c.canMarkNodeDegradedLive(curTbl, curReports, c.cfg.Clock.MonoNow(), followerID) {
		return nil
	}
	if _, degErr := proposeFn(Command{
		Type:                       CmdSetNodeDegraded,
		NodeID:                     followerID,
		Degraded:                   new(true),
		RequireReplacementCapacity: true,
	}); degErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// ErrNotLeader and deterministic ErrInvalidCommand capacity rejections
		// (e.g. a concurrent drain/removal reduced spare capacity) are benign
		// skips rather than operational failures.
		if !errors.Is(degErr, ErrNotLeader) && !errors.Is(degErr, ErrInvalidCommand) {
			c.recordActionErr(ctx, "mark_degraded", c.cfg.Clock.MonoNow(), degErr,
				"node_id", followerID,
				"shard_id", shardID,
			)
		}
		return nil
	}
	c.recordActionOK(ctx, "mark_degraded")
	return nil
}

// ProposeTimeoutShrink handles primary-initiated hard AckTimeout shrinks. It
// validates the caller's exact (proposerNodeID, proposerBootID, expectedTerm,
// expectedEpoch) so a deposed primary can never shrink across a term boundary,
// refuses when the requesting primary is dead, lease-expired, or quiet relative
// to a live follower, gates live followers behind the RF=1 circuit breaker, and
// lets genuinely dead followers bypass the breaker.
func (c *Controller) ProposeTimeoutShrink(
	ctx context.Context,
	shardID uint32,
	followerID string,
	proposerNodeID string,
	proposerBootID string,
	expectedTerm uint64,
	expectedEpoch uint64,
) error {
	nowMono := c.cfg.Clock.MonoNow()
	t := c.coord.Table()
	if t == nil {
		return ErrShardNotFound
	}
	shard, ok := t.Shards[shardID]
	if !ok {
		return ErrShardNotFound
	}
	if proposerNodeID == "" || proposerNodeID != shard.Primary {
		return ErrNotPrimary
	}
	if proposerBootID == "" || shard.PrimaryBootID == "" || proposerBootID != shard.PrimaryBootID || !t.IsPrimaryBootCurrent(shardID) {
		return ErrNotPrimary
	}
	if expectedTerm != shard.Term {
		return ErrTermStale
	}
	if expectedEpoch != shard.Epoch {
		return ErrEpochMismatch
	}
	if len(shard.InSync) <= 1 || followerID == shard.Primary || !slices.Contains(shard.InSync, followerID) {
		return nil
	}
	reports := c.coord.LatestReports()
	pRep, hasPrimaryRep := reports[proposerNodeID]
	primaryLive := c.isNodeLive(t, reports, proposerNodeID, nowMono) && t.IsPrimaryBootCurrent(shard.ShardID)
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
		if !c.allowShrinkCircuitBreaker(t, shardID, followerID, nowMono) {
			// writes wait for this follower until it acks or is dead.  a separate
			// action lets an alert ignore blocked latency shrinks, which do not
			// stop writes.
			c.recordActionCircuitBreaker(ctx, "timeout_shrink", nowMono,
				"shard_id", shardID,
				"shard_kind", shard.Kind.String(),
				"primary", proposerNodeID,
				"follower", followerID,
				"hard_timeout", true,
			)
			return ErrCircuitBreakerOpen
		}
	}
	_, err := c.coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  expectedEpoch,
		ExpectedTerm:   expectedTerm,
		ProposerNodeID: proposerNodeID,
		ProposerBootID: proposerBootID,
		NodeID:         followerID,
	})
	return err
}

// RecordSlowShrink records a latency-triggered shrink for (nodeID, shardID) at
// nowMono and reports whether nodeID has reached the quarantine threshold
// (AntiFlapMaxShrinks distinct slowness episodes) within AntiFlapWindow.
//
// Correlated multi-shard shrinks on the same node within
// AntiFlapCoalesceWindow of the current episode's fixed origin timestamp are
// coalesced into that episode without sliding the window forward, while
// per-shard lastShrinkAt cooldown timestamps are updated on every shrink.
func (c *Controller) RecordSlowShrink(nodeID string, shardID uint32, nowMono time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := shardNodeKey{shardID: shardID, nodeID: nodeID}
	if prev, ok := c.lastShrinkAt[key]; !ok || nowMono > prev {
		c.lastShrinkAt[key] = nowMono
	}

	cutoff := nowMono - c.cfg.AntiFlapWindow
	hist := c.shrinkHistory[nodeID]
	pruned := hist[:0]
	for _, ts := range hist {
		if ts >= cutoff {
			pruned = append(pruned, ts)
		}
	}
	if len(pruned) == 0 || nowMono-pruned[len(pruned)-1] >= c.cfg.AntiFlapCoalesceWindow {
		pruned = append(pruned, nowMono)
	}
	c.shrinkHistory[nodeID] = pruned
	return len(pruned) >= c.cfg.AntiFlapMaxShrinks
}

// ClearShrinkHistory resets the anti-flap slow-shrink episode history for
// nodeID while preserving per-shard lastShrinkAt cooldown timestamps.
func (c *Controller) ClearShrinkHistory(nodeID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.shrinkHistory, nodeID)
	c.mu.Unlock()
}

// CheckExpandAntiFlapGate enforces the leader controller's in-memory anti-flap
// cooldown and latency hysteresis for a peer previously shrunk on shardID.
// Unlike CanExpandInSync, it allows proposals through during the post-election
// leadership grace window and does not reject solely on missing/stale liveness
// reports, so a newly elected or partitioned Raft leader never spuriously
// aborts a healthy Expanding peer or masks NotLeaderError. Table-level
// eligibility (Removed/Degraded/Drain) is enforced deterministically by
// Table.Apply after Raft quorum verification.
func (c *Controller) CheckExpandAntiFlapGate(nodeID string, shardID uint32, nowMono time.Duration) bool {
	graceUntil, isLeader := c.coordGraceState()
	if !isLeader || nowMono < graceUntil {
		return true
	}
	c.mu.Lock()
	last, hasShrink := c.lastShrinkAt[shardNodeKey{shardID: shardID, nodeID: nodeID}]
	c.mu.Unlock()
	if !hasShrink {
		return true
	}
	if nowMono-last < c.cfg.AntiFlapCooldown {
		return false
	}
	t := c.coord.Table()
	if t == nil {
		return true
	}
	reports := c.coord.LatestReports()
	if rep, ok := reports[nodeID]; ok && c.isNodeLive(t, reports, nodeID, nowMono) && c.reportBootMatches(t, reports, nodeID) {
		if sr, hasSR := rep.Report.Shards[shardID]; hasSR {
			healthyLimit := c.cfg.AntiFlapHealthyLatencyUS
			if shard, hasShard := t.Shards[shardID]; hasShard {
				healthyLimit = c.antiFlapHealthyLatencyUS(shard.Kind)
			}
			if sr.LocalApplyP99US >= healthyLimit {
				return false
			}
		}
	}
	return true
}

// CanExpandInSync reports whether nodeID has cleared its anti-flap cooldown
// for shardID, is live and not quarantined as degraded/removed, and currently
// exhibits healthy local apply latency.
func (c *Controller) CanExpandInSync(nodeID string, shardID uint32, nowMono time.Duration) bool {
	t := c.coord.Table()
	if t == nil {
		return false
	}
	if node, ok := t.Nodes[nodeID]; !ok || node.Removed || node.Degraded || node.Drain {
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
				healthyLimit := c.cfg.AntiFlapHealthyLatencyUS
				if shard, hasShard := t.Shards[shardID]; hasShard {
					healthyLimit = c.antiFlapHealthyLatencyUS(shard.Kind)
				}
				if sr.LocalApplyP99US >= healthyLimit {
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
//  3. If fromNode is Primary, transfer primary to toNode, or to another
//     healthy InSync peer when toNode is slow and the move is voluntary.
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
		// the table refuses CmdAddReplica for this node, and Step sends the
		// same refused command on each pass if it gets one here.
		if n, exists := t.Nodes[toNode]; exists && !n.ShardKinds.Accepts(shard.Kind) {
			return Command{}, false
		}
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
		if shard.MinCommittedTerm < shard.Term {
			return Command{}, false
		}
		if c.coord != nil {
			reports := c.coord.LatestReports()
			nowMono := c.cfg.Clock.MonoNow()
			if _, ineligible := transferTargetReportIneligible(t, shard, toNode, reports, nowMono, c.cfg.NodeDeadAfter, true); ineligible {
				return Command{}, false
			}
			healthyLimit := c.slowPrimaryHealthyFollowerUS(shard.Kind)
			primaryAckP99 := c.primaryFollowerAckP99US(t, shard, reports, nowMono)
			if peerLatencyUS(shard, toNode, reports, primaryAckP99) >= healthyLimit {
				fromRow, hasFromRow := t.Nodes[fromNode]
				urgentMove := !hasFromRow || fromRow.Drain || fromRow.Degraded || fromRow.Removed
				if !urgentMove {
					// a voluntary move to a slow toNode moves the primary to a
					// healthy peer.  without it the shard stays at RF+1, and
					// every other voluntary move of the shard kind waits.
					peer := c.pickHealthyFollowerForTransfer(t, shard, reports, nowMono)
					if peer == "" {
						return Command{}, false
					}
					toNode = peer
				} else {
					// an urgent move off a draining, degraded or removed primary
					// waits for a healthy eligible InSync peer when one exists.
					// when every eligible peer is slow, it goes to toNode.
					for _, peerID := range shard.InSync {
						if peerID == fromNode || peerID == toNode {
							continue
						}
						peerNode, ok := t.Nodes[peerID]
						if !ok || peerNode.Removed || peerNode.Degraded || peerNode.Drain || !peerNode.ShardKinds.Accepts(shard.Kind) {
							continue
						}
						if !c.isNodeLive(t, reports, peerID, nowMono) || !c.reportBootMatches(t, reports, peerID) {
							continue
						}
						if _, ineligible := transferTargetReportIneligible(t, shard, peerID, reports, nowMono, c.cfg.NodeDeadAfter, true); ineligible {
							continue
						}
						if peerLatencyUS(shard, peerID, reports, primaryAckP99) < healthyLimit {
							return Command{}, false
						}
					}
				}
			}
		}
		return Command{
			Type:            CmdTransferPrimary,
			ShardID:         shardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    shard.Term,
			ProposerNodeID:  fromNode,
			ProposerBootID:  shard.PrimaryBootID,
			FromNode:        fromNode,
			ToNode:          toNode,
			CandidateBootID: t.Nodes[toNode].BootID,
		}, true
	}

	// Step 4: Remove fromNode from InSync once >= RF peers remain in sync.
	if slices.Contains(shard.InSync, fromNode) {
		if shard.Primary == "" {
			return Command{}, false
		}
		return Command{
			Type:           CmdShrinkInSync,
			ShardID:        shardID,
			ExpectedEpoch:  shard.Epoch,
			ExpectedTerm:   shard.Term,
			ProposerNodeID: shard.Primary,
			ProposerBootID: shard.PrimaryBootID,
			NodeID:         fromNode,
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

func (c *Controller) primaryFollowerAckP99US(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) map[string]uint64 {
	if shard.Primary == "" || !c.isNodeLive(t, reports, shard.Primary, nowMono) || !c.reportBootMatches(t, reports, shard.Primary) {
		return nil
	}
	primarySR, ok := reports[shard.Primary].Report.Shards[shard.ShardID]
	if !ok || primarySR.Role != "primary" || (primarySR.Term != 0 && primarySR.Term != shard.Term) {
		return nil
	}
	return primarySR.FollowerAckP99US
}

// peerLatencyUS returns the apply latency of nodeID on shard.  it is the
// larger of the LocalApplyP99US that nodeID reports and the FollowerAckP99US
// that the primary reports for nodeID.  a peer at or above the healthy limit
// cannot take the primary.
func peerLatencyUS(shard ShardRow, nodeID string, reports map[string]NodeReportState, primaryAckP99 map[string]uint64) uint64 {
	var lat uint64
	if sr, ok := reports[nodeID].Report.Shards[shard.ShardID]; ok {
		lat = sr.LocalApplyP99US
	}
	return max(lat, primaryAckP99[nodeID])
}

func (c *Controller) isHealthyFollowerForTransfer(
	t *Table,
	shard ShardRow,
	nodeID string,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) (ShardReport, bool) {
	if nodeID == shard.Primary || !c.isNodeLive(t, reports, nodeID, nowMono) {
		return ShardReport{}, false
	}
	node, ok := t.Nodes[nodeID]
	if !ok || node.Degraded || node.Drain || node.Removed || !node.ShardKinds.Accepts(shard.Kind) {
		return ShardReport{}, false
	}
	sr, hasSR := reports[nodeID].Report.Shards[shard.ShardID]
	if !hasSR {
		return ShardReport{}, false
	}
	// the target must report the records that the primary committed, from
	// its current process.  a replica that restarted on an empty disk can
	// stay in InSync, and as primary it loses the committed records.
	if _, hasPrimarySR := reports[shard.Primary].Report.Shards[shard.ShardID]; !hasPrimarySR || !c.reportBootMatches(t, reports, shard.Primary) {
		return ShardReport{}, false
	}
	if _, ineligible := transferTargetReportIneligible(t, shard, nodeID, reports, nowMono, c.cfg.NodeDeadAfter, true); ineligible {
		return ShardReport{}, false
	}
	primaryAckP99 := c.primaryFollowerAckP99US(t, shard, reports, nowMono)
	if peerLatencyUS(shard, nodeID, reports, primaryAckP99) >= c.slowPrimaryHealthyFollowerUS(shard.Kind) {
		return ShardReport{}, false
	}
	return sr, true
}

// pickHealthyFollowerForTransfer returns the healthy InSync follower with the
// lowest apply latency, or "" when no follower is below the healthy limit.
func (c *Controller) pickHealthyFollowerForTransfer(
	t *Table,
	shard ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) string {
	primaryAckP99 := c.primaryFollowerAckP99US(t, shard, reports, nowMono)
	bestNode := ""
	var bestLatency uint64
	for _, n := range shard.InSync {
		if _, ok := c.isHealthyFollowerForTransfer(t, shard, n, reports, nowMono); !ok {
			continue
		}
		lat := peerLatencyUS(shard, n, reports, primaryAckP99)
		if bestNode == "" || lat < bestLatency || (lat == bestLatency && n < bestNode) {
			bestNode = n
			bestLatency = lat
		}
	}
	return bestNode
}

func (c *Controller) clearRebalanceHealth() {
	c.clearRebalanceHealthMode(false, 0)
}

func (c *Controller) clearRebalanceHealthDuringGrace(leaderTerm uint64) {
	c.clearRebalanceHealthMode(true, leaderTerm)
}

func (c *Controller) clearRebalanceHealthMode(preserveAdminMoves bool, leaderTerm uint64) {
	c.mu.Lock()
	clear(c.shardHealthySince)
	c.replicaBalance = replicaBalanceState{}
	if !preserveAdminMoves {
		clear(c.nodeDeadSince)
		clear(c.activeReplicaMoves)
		c.replicaRebalanceLeader = deathTrackingLeader{}
	} else {
		for sid, plan := range c.activeReplicaMoves {
			if !plan.admin || (leaderTerm != 0 && plan.registeredTerm != leaderTerm) {
				delete(c.activeReplicaMoves, sid)
			}
		}
	}
	clear(c.abortedReplicaMoveCooldown)
	clear(c.replicaPoolHealthySince)
	clear(c.replicaPoolEligibleKey)
	clear(c.lastReplicaMoveStartedAt)
	clear(c.hasStartedReplicaMove)
	c.lastRebalanceShardID = 0
	c.lastRebalanceTargetTerm = 0
	c.mu.Unlock()
}

type replicaMoveCandidate struct {
	found      bool
	shardID    uint32
	fromNode   string
	toNode     string
	azDelta    int
	afterAZs   int
	diff       int
	fromCount  int
	toCount    int
	nonPrimary bool
}

func (a replicaMoveCandidate) betterThan(b replicaMoveCandidate) bool {
	if !a.found {
		return false
	}
	if !b.found {
		return true
	}
	if a.azDelta != b.azDelta {
		return a.azDelta > b.azDelta
	}
	if a.afterAZs != b.afterAZs {
		return a.afterAZs > b.afterAZs
	}
	if a.diff != b.diff {
		return a.diff > b.diff
	}
	if a.fromCount != b.fromCount {
		return a.fromCount > b.fromCount
	}
	if a.toCount != b.toCount {
		return a.toCount < b.toCount
	}
	if a.nonPrimary != b.nonPrimary {
		return a.nonPrimary
	}
	if a.shardID != b.shardID {
		return a.shardID < b.shardID
	}
	if a.fromNode != b.fromNode {
		return a.fromNode < b.fromNode
	}
	return a.toNode < b.toNode
}

func distinctAZCount(t *Table, replicas []string) int {
	seen := make([]string, 0, len(replicas))
	for _, id := range replicas {
		node, ok := t.Nodes[id]
		if !ok || node.AZ == "" {
			continue
		}
		if !slices.Contains(seen, node.AZ) {
			seen = append(seen, node.AZ)
		}
	}
	return len(seen)
}

func distinctAZCountAfterMove(t *Table, replicas []string, fromNode, toNode string) int {
	seen := make([]string, 0, len(replicas))
	for _, id := range replicas {
		if id == fromNode {
			id = toNode
		}
		node, ok := t.Nodes[id]
		if !ok || node.AZ == "" {
			continue
		}
		if !slices.Contains(seen, node.AZ) {
			seen = append(seen, node.AZ)
		}
	}
	return len(seen)
}

func distinctAZCountWithout(t *Table, replicas []string, removeNode string) int {
	seen := make([]string, 0, len(replicas))
	for _, id := range replicas {
		if id == removeNode {
			continue
		}
		node, ok := t.Nodes[id]
		if !ok || node.AZ == "" {
			continue
		}
		if !slices.Contains(seen, node.AZ) {
			seen = append(seen, node.AZ)
		}
	}
	return len(seen)
}

func eligibleNodePoolKey(t *Table, eligible []string) string {
	var b strings.Builder
	for i, id := range eligible {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(id)
		b.WriteByte('=')
		if n, ok := t.Nodes[id]; ok {
			b.WriteString(n.BootID)
		}
	}
	return b.String()
}

// pickFallbackReplicaMove deterministically chooses (fromNode, toNode) for an
// in-flight RF+1 voluntary move whose in-memory plan was lost (for example
// after coordinator leader failover). If an overloaded replica has already been
// shrunk out of InSync while >= RF peers remain in sync, it is prioritized for
// removal so the move completes cleanly without deadlocking.
func (c *Controller) pickFallbackReplicaMove(
	t *Table,
	sh ShardRow,
	replicaCounts map[string]int,
) (string, string) {
	if len(sh.Replicas) < 2 {
		return "", ""
	}
	minShardCount := math.MaxInt
	for _, rid := range sh.Replicas {
		if cnt := replicaCounts[rid]; cnt < minShardCount {
			minShardCount = cnt
		}
	}

	isAlreadyShrunk := func(rid string) bool {
		return !slices.Contains(sh.InSync, rid) &&
			!slices.Contains(sh.Expanding, rid) &&
			rid != sh.Primary &&
			len(sh.InSync) >= t.RF &&
			replicaCounts[rid] > minShardCount
	}

	fromNode := ""
	fromShrunk := false
	fromCount := -1
	fromRemAZs := -1
	fromNonPrimary := false
	for _, rid := range sh.Replicas {
		shrunk := isAlreadyShrunk(rid)
		cnt := replicaCounts[rid]
		remAZs := distinctAZCountWithout(t, sh.Replicas, rid)
		nonPrimary := rid != sh.Primary
		better := fromNode == "" ||
			(shrunk != fromShrunk && shrunk) ||
			(shrunk == fromShrunk && cnt > fromCount) ||
			(shrunk == fromShrunk && cnt == fromCount && remAZs > fromRemAZs) ||
			(shrunk == fromShrunk && cnt == fromCount && remAZs == fromRemAZs && nonPrimary != fromNonPrimary && nonPrimary) ||
			(shrunk == fromShrunk && cnt == fromCount && remAZs == fromRemAZs && nonPrimary == fromNonPrimary && rid < fromNode)
		if better {
			fromNode = rid
			fromShrunk = shrunk
			fromCount = cnt
			fromRemAZs = remAZs
			fromNonPrimary = nonPrimary
		}
	}
	if fromNode == "" {
		return "", ""
	}

	toNode := ""
	toInSync := false
	toCount := math.MaxInt
	for _, rid := range sh.Replicas {
		if rid == fromNode {
			continue
		}
		inSync := slices.Contains(sh.InSync, rid)
		cnt := replicaCounts[rid]
		better := false
		if toNode == "" {
			better = true
		} else if fromShrunk && inSync != toInSync {
			better = inSync
		} else if !fromShrunk && len(sh.InSync) <= t.RF && inSync != toInSync {
			// When InSync has not yet expanded past RF, a non-InSync replica is
			// the catching-up voluntary move target; prefer it over InSync peers
			// regardless of replicaCounts or lexical ID so failover controllers
			// identify and time out stalled targets cleanly.
			better = !inSync
		} else if cnt != toCount {
			better = cnt < toCount
		} else {
			better = rid < toNode
		}
		if better {
			toNode = rid
			toInSync = inSync
			toCount = cnt
		}
	}
	return fromNode, toNode
}

// RegisterReplicaMove records an externally initiated (admin) RF+1 replica
// move so rebalanceReplicas respects its (fromNode -> toNode) direction
// instead of using pickFallbackReplicaMove heuristics that can evict toNode
// while it is still catching up. Re-registering an already-present move with
// the same direction is idempotent and preserves its original startedAt.
func (c *Controller) RegisterReplicaMove(shardID uint32, fromNode, toNode string) {
	if fromNode == "" || toNode == "" || fromNode == toNode {
		return
	}
	var leaderTerm uint64
	if tfc, isFenced := c.coord.(termFencedCoordinator); isFenced {
		if term, _, _, ok := tfc.LeaderSnapshot(); ok {
			leaderTerm = term
		}
	}
	nowMono := c.cfg.Clock.MonoNow()
	c.mu.Lock()
	if c.activeReplicaMoves == nil {
		c.activeReplicaMoves = map[uint32]replicaMovePlan{}
	}
	if existing, ok := c.activeReplicaMoves[shardID]; ok &&
		existing.fromNode == fromNode &&
		existing.toNode == toNode &&
		existing.hasStartedAt {
		if !existing.admin || existing.registeredTerm != leaderTerm {
			existing.admin = true
			existing.registeredTerm = leaderTerm
			c.activeReplicaMoves[shardID] = existing
		}
		c.mu.Unlock()
		return
	}
	c.activeReplicaMoves[shardID] = replicaMovePlan{
		fromNode:       fromNode,
		toNode:         toNode,
		startedAt:      nowMono,
		hasStartedAt:   true,
		admin:          true,
		registeredTerm: leaderTerm,
	}
	c.mu.Unlock()
}

// rebalanceReplicas performs paced, AZ-aware, zero-RF-dip voluntary replica
// rebalancing independently per ShardKind using PlanMoveShard.
func (c *Controller) rebalanceReplicas(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	leader deathTrackingLeader,
	expired expiredNodeBoots,
	proposeCmd func(Command) (*Table, error),
	syncBudgetExceeded func() bool,
	nodeSyncFailed func(string) bool,
	markFailedSyncNode func(string, error),
	balance *[shardKindCount]replicaBalanceStep,
) (*Table, error) {
	if c.cfg.DisableReplicaRebalance || t == nil || len(t.Shards) == 0 || t.RF <= 0 {
		return t, nil
	}
	leaderTerm := leader.term
	if graceUntil, isLeader := c.coordGraceState(); !isLeader {
		c.clearRebalanceHealth()
		return t, nil
	} else if nowMono < graceUntil {
		c.clearRebalanceHealthDuringGrace(leaderTerm)
		return t, nil
	}

	c.mu.Lock()
	if c.replicaRebalanceLeader != leader {
		prevLeader := c.replicaRebalanceLeader
		c.replicaRebalanceLeader = leader
		if prevLeader != (deathTrackingLeader{}) {
			for sid, plan := range c.activeReplicaMoves {
				if !plan.admin || (leaderTerm != 0 && plan.registeredTerm != leaderTerm) {
					delete(c.activeReplicaMoves, sid)
				}
			}
		}
		clear(c.abortedReplicaMoveCooldown)
		clear(c.replicaPoolHealthySince)
		clear(c.replicaPoolEligibleKey)
		clear(c.lastReplicaMoveStartedAt)
		clear(c.hasStartedReplicaMove)
	}
	c.mu.Unlock()

	if syncBudgetExceeded() {
		return t, nil
	}

	byKind := make(map[ShardKind][]uint32, 4)
	for _, sid := range sortedShardIDs(t) {
		sh := t.Shards[sid]
		byKind[sh.Kind] = append(byKind[sh.Kind], sid)
	}

	for _, kind := range [4]ShardKind{ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue} {
		kindShardIDs := byKind[kind]
		if len(kindShardIDs) == 0 {
			c.mu.Lock()
			delete(c.replicaPoolHealthySince, kind)
			delete(c.replicaPoolEligibleKey, kind)
			c.mu.Unlock()
			continue
		}

		step := &balance[shardKindIndex(kind)]
		rawCounts := make(map[string]int, len(t.Nodes))
		for _, sid := range kindShardIDs {
			for _, rid := range t.Shards[sid].Replicas {
				rawCounts[rid]++
			}
		}

		// Step A: Complete in-flight voluntary RF+1 moves for this shard kind.
		for _, sid := range kindShardIDs {
			if syncBudgetExceeded() {
				return t, nil
			}
			sh, exists := t.Shards[sid]
			if !exists {
				c.mu.Lock()
				delete(c.activeReplicaMoves, sid)
				c.mu.Unlock()
				continue
			}
			if len(expired.replicasNeedingReplacement(t, sh)) > 0 {
				c.mu.Lock()
				delete(c.activeReplicaMoves, sid)
				c.mu.Unlock()
				continue
			}
			if len(sh.Replicas) <= t.RF {
				c.mu.Lock()
				delete(c.activeReplicaMoves, sid)
				c.mu.Unlock()
				continue
			}

			allReplicasHealthy := true
			for _, rid := range sh.Replicas {
				n, ok := t.Nodes[rid]
				if !ok || n.Removed || n.Degraded || n.Drain || !n.ShardKinds.Accepts(kind) || !c.isNodeLive(t, reports, rid, nowMono) {
					allReplicasHealthy = false
					break
				}
			}
			if !allReplicasHealthy {
				continue
			}

			c.mu.Lock()
			plan, hasPlan := c.activeReplicaMoves[sid]
			c.mu.Unlock()

			fromNode, toNode := plan.fromNode, plan.toNode
			validPlan := hasPlan &&
				fromNode != "" &&
				toNode != "" &&
				fromNode != toNode &&
				slices.Contains(sh.Replicas, fromNode) &&
				slices.Contains(sh.Replicas, toNode)
			if !validPlan {
				fromNode, toNode = c.pickFallbackReplicaMove(t, sh, rawCounts)
				if fromNode == "" || toNode == "" {
					continue
				}
				plan = replicaMovePlan{
					fromNode:     fromNode,
					toNode:       toNode,
					startedAt:    nowMono,
					hasStartedAt: true,
				}
				c.mu.Lock()
				c.activeReplicaMoves[sid] = plan
				c.mu.Unlock()
			} else if !plan.hasStartedAt {
				plan.startedAt = nowMono
				plan.hasStartedAt = true
				c.mu.Lock()
				c.activeReplicaMoves[sid] = plan
				c.mu.Unlock()
			}

			cmd, ok := c.PlanMoveShard(t, sh.ShardID, fromNode, toNode)
			// a move off the primary waits at RF+1 while no InSync peer is a
			// healthy target for the primary.
			transferBlocked := !ok &&
				sh.Primary == fromNode &&
				sh.MinCommittedTerm == sh.Term &&
				slices.Contains(sh.InSync, toNode)
			if transferBlocked != plan.hasBlockedSince {
				plan.blockedSince = nowMono
				plan.hasBlockedSince = transferBlocked
				c.mu.Lock()
				c.activeReplicaMoves[sid] = plan
				c.mu.Unlock()
			}
			stalled := !slices.Contains(sh.InSync, toNode) && toNode != sh.Primary && plan.hasStartedAt && nowMono-plan.startedAt >= c.cfg.ReplicaMoveTimeout
			blocked := transferBlocked && nowMono-plan.blockedSince >= c.cfg.ReplicaMoveTimeout

			// abort a voluntary RF+1 move when toNode is not in InSync, or the
			// primary has no healthy target, for ReplicaMoveTimeout.  without it
			// one stuck move stops every voluntary move of the shard kind.
			if stalled || blocked {
				reason, elapsed := "target not in sync", nowMono-plan.startedAt
				if blocked {
					reason, elapsed = "no healthy primary transfer target", nowMono-plan.blockedSince
					// the table does not remove an InSync replica.  the primary
					// first removes toNode from InSync.
					if c.cfg.PrimaryShrinkFunc == nil || nodeSyncFailed(sh.Primary) {
						continue
					}
					if err := c.cfg.PrimaryShrinkFunc(ctx, sh.Primary, sh.ShardID, toNode, sh.Term, sh.Epoch); err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						markFailedSyncNode(sh.Primary, err)
						c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
							"shard_id", sh.ShardID,
							"shard_kind", sh.Kind.String(),
							"from_node", fromNode,
							"to_node", toNode,
							"op", "abort_blocked_move",
						)
						continue
					}
					if cur := c.coord.Table(); cur != nil {
						t = cur
					}
					if sh, exists = t.Shards[sid]; !exists {
						continue
					}
				}
				abortCmd := Command{
					Type:          CmdRemoveReplica,
					ShardID:       sh.ShardID,
					ExpectedEpoch: sh.Epoch,
					NodeID:        toNode,
				}
				next, err := proposeCmd(abortCmd)
				if err == nil {
					if next != nil {
						t = next
					}
					rawCounts[toNode]--
					c.mu.Lock()
					delete(c.activeReplicaMoves, sid)
					if c.abortedReplicaMoveCooldown == nil {
						c.abortedReplicaMoveCooldown = map[shardNodeKey]time.Duration{}
					}
					c.abortedReplicaMoveCooldown[shardNodeKey{shardID: sid, nodeID: toNode}] = nowMono
					c.mu.Unlock()
					c.log().Warn("controller: aborting stalled voluntary replica move",
						"shard_id", sh.ShardID,
						"shard_kind", sh.Kind.String(),
						"from_node", fromNode,
						"to_node", toNode,
						"reason", reason,
						"elapsed", elapsed,
						"timeout", c.cfg.ReplicaMoveTimeout,
					)
					recordControllerActionMetric(ctx, "rebalance_replica", "aborted_timeout")
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				} else if errors.Is(err, ErrNotLeader) {
					c.clearRebalanceHealth()
					return nil, nil
				} else {
					c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
						"shard_id", sh.ShardID,
						"shard_kind", sh.Kind.String(),
						"from_node", fromNode,
						"to_node", toNode,
						"op", "abort_stalled_move",
					)
				}
				continue
			}

			if !ok {
				continue
			}
			if cmd.Type == CmdShrinkInSync {
				if c.cfg.PrimaryShrinkFunc == nil {
					continue
				}
				if nodeSyncFailed(sh.Primary) {
					c.recordActionSkippedBudget(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(),
						"shard_id", cmd.ShardID,
						"cmd", cmd.Type,
						"primary", sh.Primary,
						"node_id", cmd.NodeID,
					)
					continue
				}
				if err := c.cfg.PrimaryShrinkFunc(ctx, sh.Primary, cmd.ShardID, cmd.NodeID, sh.Term, sh.Epoch); err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					markFailedSyncNode(sh.Primary, err)
					c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
						"shard_id", cmd.ShardID,
						"cmd", cmd.Type,
						"primary", sh.Primary,
						"node_id", cmd.NodeID,
					)
					if syncBudgetExceeded() {
						return t, nil
					}
					continue
				}
				c.recordActionOK(ctx, "rebalance_replica")
				if cur := c.coord.Table(); cur != nil {
					t = cur
				}
				if syncBudgetExceeded() {
					return t, nil
				}
				// Immediately follow a successful voluntary shrink with
				// CmdRemoveReplica so a healthy live primary does not race to
				// re-expand fromNode back into InSync before the next step.
				if removeCmd, ok := c.PlanMoveShard(t, sh.ShardID, fromNode, toNode); ok && removeCmd.Type == CmdRemoveReplica {
					next, err := proposeCmd(removeCmd)
					if err == nil {
						c.recordActionOK(ctx, "rebalance_replica")
						if next != nil {
							t = next
						}
						rawCounts[removeCmd.NodeID]--
						c.finishReplicaMove(t, sid, step)
					} else if ctx.Err() != nil {
						return nil, ctx.Err()
					} else if errors.Is(err, ErrNotLeader) {
						c.clearRebalanceHealth()
						return nil, nil
					} else {
						c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
							"shard_id", removeCmd.ShardID,
							"cmd", removeCmd.Type,
							"node_id", removeCmd.NodeID,
						)
					}
				}
				continue
			}
			if cmd.Type == CmdTransferPrimary {
				if _, ineligible := transferTargetReportIneligible(t, sh, cmd.ToNode, reports, nowMono, c.cfg.NodeDeadAfter, true); ineligible {
					continue
				}
				if c.cfg.TransferPrimaryFunc != nil {
					if nodeSyncFailed(cmd.FromNode) {
						c.recordActionSkippedBudget(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(),
							"shard_id", cmd.ShardID,
							"cmd", cmd.Type,
							"from_node", cmd.FromNode,
							"to_node", cmd.ToNode,
						)
						continue
					}
					if err := c.cfg.TransferPrimaryFunc(ctx, cmd.FromNode, cmd.ShardID, cmd.ToNode, sh.Term); err == nil {
						c.recordActionOK(ctx, "rebalance_replica")
						c.mu.Lock()
						delete(c.initPrimarySince, cmd.ShardID)
						delete(c.unhealthyPrimarySince, cmd.ShardID)
						delete(c.slowPrimarySince, cmd.ShardID)
						c.mu.Unlock()
						if cur := c.coord.Table(); cur != nil {
							t = cur
						}
					} else if ctx.Err() != nil {
						return nil, ctx.Err()
					} else {
						markFailedSyncNode(cmd.FromNode, err)
						c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
							"shard_id", cmd.ShardID,
							"cmd", cmd.Type,
							"from_node", cmd.FromNode,
							"to_node", cmd.ToNode,
						)
					}
					if syncBudgetExceeded() {
						return t, nil
					}
					continue
				}
				if !c.cfg.AllowUnfencedTransferForTest {
					continue
				}
				cmd.ProposerNodeID = cmd.FromNode
				cmd.ProposerBootID = sh.PrimaryBootID
			}

			next, err := proposeCmd(cmd)
			if err == nil {
				c.recordActionOK(ctx, "rebalance_replica")
				if cmd.Type == CmdTransferPrimary {
					c.mu.Lock()
					delete(c.initPrimarySince, cmd.ShardID)
					delete(c.unhealthyPrimarySince, cmd.ShardID)
					delete(c.slowPrimarySince, cmd.ShardID)
					c.mu.Unlock()
				}
				if next != nil {
					t = next
				}
				if cmd.Type == CmdRemoveReplica {
					rawCounts[cmd.NodeID]--
					c.finishReplicaMove(t, sid, step)
				}
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			} else if errors.Is(err, ErrNotLeader) {
				c.clearRebalanceHealth()
				return nil, nil
			} else {
				c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
					"shard_id", cmd.ShardID,
					"cmd", cmd.Type,
					"node_id", cmd.NodeID,
				)
			}
		}

		if syncBudgetExceeded() {
			return t, nil
		}

		// Step B: Verify full pool health and settle timer, then start at most
		// one new voluntary move for this shard kind if under the concurrency cap.
		eligible := make([]string, 0, len(t.Nodes))
		eligibleSet := make(map[string]bool, len(t.Nodes))
		step.blocked = replicaReady
		for id, n := range t.Nodes {
			if n.Removed || !n.ShardKinds.Accepts(kind) {
				continue
			}
			live := c.isNodeLive(t, reports, id, nowMono)
			// a dead node stays in the routing table after its last replica
			// of this kind leaves.  counting it resets the settle timer on every step.
			if !live && rawCounts[id] == 0 && expired.contains(id, n.BootID) {
				continue
			}
			var reason replicaBlock
			switch {
			case !live:
				reason = replicaNodeDead
			case n.Drain:
				reason = replicaNodeDraining
			case n.Degraded:
				reason = replicaNodeDegraded
			case !c.reportBootMatches(t, reports, id):
				reason = replicaBootMismatch
			}
			if reason != replicaReady {
				// keep the same reason when the map returns nodes in a different order.
				if step.blocked == replicaReady || reason < step.blocked {
					step.blocked = reason
				}
				continue
			}
			eligible = append(eligible, id)
			eligibleSet[id] = true
		}
		slices.Sort(eligible)

		inFlight := 0
		var inFlightFrom map[uint32]string
		if step.blocked == replicaReady {
			for _, sid := range kindShardIDs {
				sh, exists := t.Shards[sid]
				if !exists {
					continue
				}
				if len(expired.replicasNeedingReplacement(t, sh)) > 0 {
					step.blocked = replicaReplacement
					break
				}
				if len(sh.InSync) < t.RF {
					step.blocked = replicaUnderReplicated
					break
				}
				if sh.Primary == "" ||
					sh.MinCommittedTerm < sh.Term ||
					!t.IsPrimaryBootCurrent(sh.ShardID) ||
					!c.isNodeLive(t, reports, sh.Primary, nowMono) ||
					!c.reportBootMatches(t, reports, sh.Primary) {
					step.blocked = replicaPrimaryUnhealthy
					break
				}
				for _, rid := range sh.Replicas {
					if !eligibleSet[rid] {
						step.blocked = replicaReplacement
						break
					}
				}
				if step.blocked != replicaReady {
					break
				}
				if len(sh.Replicas) > t.RF {
					inFlight++
					if inFlightFrom == nil {
						inFlightFrom = make(map[uint32]string)
					}
					c.mu.Lock()
					plan, hasPlan := c.activeReplicaMoves[sid]
					c.mu.Unlock()
					if hasPlan && slices.Contains(sh.Replicas, plan.fromNode) {
						inFlightFrom[sid] = plan.fromNode
					} else if fromNode, _ := c.pickFallbackReplicaMove(t, sh, rawCounts); fromNode != "" {
						inFlightFrom[sid] = fromNode
					}
				}
			}
		}
		if step.blocked == replicaReady {
			c.mu.Lock()
			for _, sid := range kindShardIDs {
				if _, ok := c.slowPrimarySince[sid]; ok {
					step.blocked = replicaPrimaryUnhealthy
					break
				}
				if _, ok := c.initPrimarySince[sid]; ok {
					step.blocked = replicaPrimaryUnhealthy
					break
				}
				if _, ok := c.unhealthyPrimarySince[sid]; ok {
					step.blocked = replicaPrimaryUnhealthy
					break
				}
			}
			c.mu.Unlock()
		}

		poolKey := eligibleNodePoolKey(t, eligible)
		c.mu.Lock()
		if step.blocked == replicaReady && len(eligible) <= t.RF {
			step.blocked = replicaInsufficientNodes
		}
		if step.blocked != replicaReady {
			delete(c.replicaPoolHealthySince, kind)
			delete(c.replicaPoolEligibleKey, kind)
			c.mu.Unlock()
			continue
		}
		entry, exists := c.replicaPoolHealthySince[kind]
		if !exists || entry.term != leaderTerm || c.replicaPoolEligibleKey[kind] != poolKey {
			entry = termTimer{term: leaderTerm, since: nowMono}
			c.replicaPoolHealthySince[kind] = entry
			c.replicaPoolEligibleKey[kind] = poolKey
		}
		settled := nowMono-entry.since >= c.cfg.ReplicaRebalanceSettle
		intervalElapsed := !c.hasStartedReplicaMove[kind] || nowMono-c.lastReplicaMoveStartedAt[kind] >= c.cfg.ReplicaRebalanceInterval
		c.mu.Unlock()

		switch {
		case c.cfg.PrimaryShrinkFunc == nil:
			step.blocked = replicaDisabled
		case !settled:
			step.blocked = replicaSettling
		case inFlight >= c.cfg.MaxConcurrentReplicaMoves:
			step.blocked = replicaMoveInFlight
		case !intervalElapsed:
			step.blocked = replicaInterval
		}
		if step.blocked != replicaReady {
			continue
		}

		// Compute effective per-node replica counts after accounting for
		// in-flight voluntary moves' outgoing replicas so concurrent moves do
		// not double-drain a donor node.
		effectiveCounts := make(map[string]int, len(eligible))
		for _, id := range eligible {
			effectiveCounts[id] = 0
		}
		totalReplicas := 0
		for _, sid := range kindShardIDs {
			sh := t.Shards[sid]
			skipFrom := inFlightFrom[sid]
			for _, rid := range sh.Replicas {
				if rid == skipFrom {
					continue
				}
				if eligibleSet[rid] {
					effectiveCounts[rid]++
					totalReplicas++
				}
			}
		}

		minCount := math.MaxInt
		maxCount := 0
		for _, id := range eligible {
			cnt := effectiveCounts[id]
			if cnt < minCount {
				minCount = cnt
			}
			if cnt > maxCount {
				maxCount = cnt
			}
		}
		if maxCount-minCount < 2 {
			if inFlight > 0 {
				step.blocked = replicaMoveInFlight
			}
			continue
		}

		targetLow := totalReplicas / len(eligible)
		targetHigh := (totalReplicas + len(eligible) - 1) / len(eligible)
		isDonor := func(nodeID string) bool {
			if maxCount > targetHigh {
				return effectiveCounts[nodeID] > targetHigh
			}
			return effectiveCounts[nodeID] == targetHigh
		}
		isReceiver := func(nodeID string) bool {
			if minCount < targetLow {
				return effectiveCounts[nodeID] < targetLow
			}
			return effectiveCounts[nodeID] == targetLow
		}
		canTransferPrimary := c.cfg.TransferPrimaryFunc != nil || c.cfg.AllowUnfencedTransferForTest

		var activeCooldowns map[shardNodeKey]struct{}
		c.mu.Lock()
		for k, ts := range c.abortedReplicaMoveCooldown {
			if nowMono-ts < c.cfg.ReplicaMoveAbortCooldown {
				if activeCooldowns == nil {
					activeCooldowns = make(map[shardNodeKey]struct{}, len(c.abortedReplicaMoveCooldown))
				}
				activeCooldowns[k] = struct{}{}
			}
		}
		c.mu.Unlock()

		cooledCandidate := false
		selectBest := func(strictDonorReceiver bool) replicaMoveCandidate {
			var best replicaMoveCandidate
			for _, sid := range kindShardIDs {
				sh := t.Shards[sid]
				if len(sh.Replicas) != t.RF {
					continue
				}
				beforeAZs := distinctAZCount(t, sh.Replicas)
				for _, fromNode := range sh.Replicas {
					if strictDonorReceiver && !isDonor(fromNode) {
						continue
					}
					if fromNode == sh.Primary && !canTransferPrimary {
						continue
					}
					fromC := effectiveCounts[fromNode]
					for _, toNode := range eligible {
						if strictDonorReceiver && !isReceiver(toNode) {
							continue
						}
						if slices.Contains(sh.Replicas, toNode) {
							continue
						}
						toC := effectiveCounts[toNode]
						diff := fromC - toC
						if diff < 2 {
							continue
						}
						if _, cooled := activeCooldowns[shardNodeKey{shardID: sid, nodeID: toNode}]; cooled {
							cooledCandidate = true
							continue
						}
						afterAZs := distinctAZCountAfterMove(t, sh.Replicas, fromNode, toNode)
						cand := replicaMoveCandidate{
							found:      true,
							shardID:    sid,
							fromNode:   fromNode,
							toNode:     toNode,
							azDelta:    afterAZs - beforeAZs,
							afterAZs:   afterAZs,
							diff:       diff,
							fromCount:  fromC,
							toCount:    toC,
							nonPrimary: fromNode != sh.Primary,
						}
						if cand.betterThan(best) {
							best = cand
						}
					}
				}
			}
			return best
		}

		best := selectBest(true)
		if !best.found {
			best = selectBest(false)
		}
		step.blocked = replicaNoCandidate
		if !best.found {
			if cooledCandidate {
				step.blocked = replicaCooldown
			}
			continue
		}

		cmd, ok := c.PlanMoveShard(t, best.shardID, best.fromNode, best.toNode)
		if !ok {
			continue
		}
		next, err := proposeCmd(cmd)
		if err == nil {
			c.recordActionOK(ctx, "rebalance_replica")
			if next != nil {
				t = next
			}
			startNow := c.cfg.Clock.MonoNow()
			c.mu.Lock()
			step.blocked = replicaMoveInFlight
			c.activeReplicaMoves[best.shardID] = replicaMovePlan{
				voluntary:    true,
				fromNode:     best.fromNode,
				toNode:       best.toNode,
				startedAt:    startNow,
				hasStartedAt: true,
			}
			c.lastReplicaMoveStartedAt[kind] = startNow
			c.hasStartedReplicaMove[kind] = true
			c.mu.Unlock()
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else if errors.Is(err, ErrNotLeader) {
			c.clearRebalanceHealth()
			return nil, nil
		} else {
			step.blocked = replicaProposalFailed
			c.recordActionErr(ctx, "rebalance_replica", c.cfg.Clock.MonoNow(), err,
				"shard_id", best.shardID,
				"cmd", cmd.Type,
				"from_node", best.fromNode,
				"to_node", best.toNode,
			)
		}
	}

	return t, nil
}

type rebalanceEdge struct {
	from  string
	to    string
	shard ShardRow
}

type multiHopCandidate struct {
	found   bool
	pathLen int
	diff    int
	fromC   int
	toC     int
	shard   ShardRow
	to      string
}

func (a multiHopCandidate) betterThan(b multiHopCandidate) bool {
	if !a.found {
		return false
	}
	if !b.found {
		return true
	}
	if a.pathLen != b.pathLen {
		return a.pathLen < b.pathLen
	}
	if a.diff != b.diff {
		return a.diff > b.diff
	}
	if a.fromC != b.fromC {
		return a.fromC > b.fromC
	}
	if a.toC != b.toC {
		return a.toC < b.toC
	}
	if a.shard.ShardID != b.shard.ShardID {
		return a.shard.ShardID < b.shard.ShardID
	}
	return a.to < b.to
}

// pickMultiHopRebalanceMove searches for a shortest augmenting path of length
// k >= 2 over healthy InSync transfer edges from any source s with
// primaryCounts[s] >= minC + 2 to any eligible target t with
// primaryCounts[s] - primaryCounts[t] >= 2. Executing the last edge of the
// shortest path strictly decreases (sum_of_squares, min_path_len)
// lexicographically, guaranteeing cycle-free convergence.
func (c *Controller) pickMultiHopRebalanceMove(
	t *Table,
	shards []ShardRow,
	eligible map[string]bool,
	primaryCounts map[string]int,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	best multiHopCandidate,
) multiHopCandidate {
	if len(eligible) < 2 {
		return best
	}
	minC := math.MaxInt
	for id := range eligible {
		if primaryCounts[id] < minC {
			minC = primaryCounts[id]
		}
	}

	type edgePair struct {
		from string
		to   string
	}
	seenEdge := make(map[edgePair]struct{})
	adj := make(map[string][]rebalanceEdge)
	for _, sh := range shards {
		for _, candidate := range sh.InSync {
			if !eligible[candidate] {
				continue
			}
			pair := edgePair{from: sh.Primary, to: candidate}
			if _, dup := seenEdge[pair]; dup {
				continue
			}
			if _, healthy := c.isHealthyFollowerForTransfer(t, sh, candidate, reports, nowMono); !healthy {
				continue
			}
			seenEdge[pair] = struct{}{}
			adj[sh.Primary] = append(adj[sh.Primary], rebalanceEdge{
				from:  sh.Primary,
				to:    candidate,
				shard: sh,
			})
		}
	}
	for u := range adj {
		slices.SortFunc(adj[u], func(a, b rebalanceEdge) int {
			if a.to < b.to {
				return -1
			}
			if a.to > b.to {
				return 1
			}
			if a.shard.ShardID < b.shard.ShardID {
				return -1
			}
			if a.shard.ShardID > b.shard.ShardID {
				return 1
			}
			return 0
		})
	}

	sources := make([]string, 0, len(primaryCounts))
	for id, cnt := range primaryCounts {
		if cnt >= minC+2 && len(adj[id]) > 0 {
			sources = append(sources, id)
		}
	}
	slices.Sort(sources)

	for _, s := range sources {
		sCount := primaryCounts[s]
		visited := map[string]bool{s: true}
		frontier := []string{s}
		foundForSource := false
		for depth := 1; len(frontier) > 0 && !foundForSource; depth++ {
			if best.found && depth > best.pathLen {
				break
			}
			nextSet := make(map[string]bool)
			var nextFrontier []string
			for _, u := range frontier {
				for _, e := range adj[u] {
					if visited[e.to] {
						continue
					}
					toC := primaryCounts[e.to]
					diff := sCount - toC
					if depth >= 2 && diff >= 2 {
						foundForSource = true
						cand := multiHopCandidate{
							found:   true,
							pathLen: depth,
							diff:    diff,
							fromC:   sCount,
							toC:     toC,
							shard:   e.shard,
							to:      e.to,
						}
						if cand.betterThan(best) {
							best = cand
						}
					}
					if !nextSet[e.to] {
						nextSet[e.to] = true
						nextFrontier = append(nextFrontier, e.to)
					}
				}
			}
			for _, v := range nextFrontier {
				visited[v] = true
			}
			frontier = nextFrontier
		}
	}
	return best
}

func (c *Controller) isShardHealthyForRebalanceLocked(
	t *Table,
	sh ShardRow,
	reports map[string]NodeReportState,
	nowMono time.Duration,
) bool {
	if sh.Primary == "" ||
		sh.MinCommittedTerm < sh.Term ||
		len(sh.Replicas) != t.RF ||
		len(sh.InSync) < t.RF ||
		!c.isNodeLive(t, reports, sh.Primary, nowMono) ||
		!t.IsPrimaryBootCurrent(sh.ShardID) ||
		!c.reportBootMatches(t, reports, sh.Primary) {
		return false
	}
	pNode, exists := t.Nodes[sh.Primary]
	if !exists || pNode.Degraded || pNode.Drain || pNode.Removed {
		return false
	}
	if _, ok := c.slowPrimarySince[sh.ShardID]; ok {
		return false
	}
	if _, ok := c.initPrimarySince[sh.ShardID]; ok {
		return false
	}
	if _, ok := c.unhealthyPrimarySince[sh.ShardID]; ok {
		return false
	}
	return true
}

// rebalancePrimaries paces voluntary fenced primary transfers for healthy,
// settled shards when primary counts within a shard-kind pool are skewed by at
// least 2 across eligible peers. Health and settle timers are tracked per shard
// so a transient wobble or catch-up on one unrelated shard cannot starve
// rebalancing of completely healthy shards. At most one transfer is attempted
// per PrimaryRebalanceInterval, and if the rebalancer's own last transferred
// shard stalls confirming its term barrier past the confirm grace window, that
// shard kind's settle timers reset for a full PrimaryRebalanceSettle backoff.
func (c *Controller) rebalancePrimaries(
	ctx context.Context,
	t *Table,
	reports map[string]NodeReportState,
	nowMono time.Duration,
	asyncRebalance bool,
	proposeCmd func(Command) (*Table, error),
) error {
	if c.cfg.DisablePrimaryRebalance || (c.cfg.TransferPrimaryFunc == nil && !c.cfg.AllowUnfencedTransferForTest) {
		return nil
	}
	if t == nil || len(t.Shards) < 2 {
		return nil
	}

	// Group shards by kind in deterministic ShardID order.
	byKind := make(map[ShardKind][]ShardRow, 3)
	for _, shardID := range sortedShardIDs(t) {
		sh := t.Shards[shardID]
		byKind[sh.Kind] = append(byKind[sh.Kind], sh)
	}

	var (
		chosenShard ShardRow
		chosenTo    string
		chosenDiff  int
		chosenFromC int
		chosenToC   int
		multiHop    multiHopCandidate
	)

	const (
		rebalanceConfirmGrace    = 5 * time.Second
		rebalanceTransferTimeout = 2 * time.Second
	)

	c.mu.Lock()
	canTransferNow := !c.rebalanceInFlight && (!c.hasRebalanced || nowMono-c.lastRebalanceAt >= c.cfg.PrimaryRebalanceInterval)

	// Gate the next transfer on the rebalancer's own previously transferred
	// shard confirming its term barrier. If it confirms within
	// rebalanceConfirmGrace, other healthy shards retain their settle timers so
	// subsequent transfers pace at PrimaryRebalanceInterval; if it stalls past
	// rebalanceConfirmGrace, reset settle timers for its shard kind.
	pendingConfirm := false
	var (
		stalledKind    ShardKind
		hasStalledKind bool
	)
	if !c.rebalanceInFlight && c.hasRebalanced && c.lastRebalanceShardID != 0 {
		if sh, exists := t.Shards[c.lastRebalanceShardID]; exists && sh.Term == c.lastRebalanceTargetTerm {
			unconfirmed := sh.MinCommittedTerm < sh.Term
			if !unconfirmed {
				_, inInit := c.initPrimarySince[sh.ShardID]
				_, inUnhealthy := c.unhealthyPrimarySince[sh.ShardID]
				unconfirmed = inInit || inUnhealthy
			}
			if unconfirmed {
				pendingConfirm = true
				if nowMono-c.lastRebalanceAt >= rebalanceConfirmGrace {
					stalledKind = sh.Kind
					hasStalledKind = true
				}
			} else {
				c.lastRebalanceShardID = 0
				c.lastRebalanceTargetTerm = 0
			}
		} else {
			if exists && sh.Term > c.lastRebalanceTargetTerm {
				stalledKind = sh.Kind
				hasStalledKind = true
			}
			c.lastRebalanceShardID = 0
			c.lastRebalanceTargetTerm = 0
		}
	}

	for _, kind := range [4]ShardKind{ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue} {
		shards := byKind[kind]
		if len(shards) < 2 {
			for _, sh := range shards {
				delete(c.shardHealthySince, sh.ShardID)
			}
			continue
		}
		if hasStalledKind && kind == stalledKind {
			for _, sh := range shards {
				delete(c.shardHealthySince, sh.ShardID)
			}
			continue
		}

		settledShards := make([]ShardRow, 0, len(shards))
		for _, sh := range shards {
			if !c.isShardHealthyForRebalanceLocked(t, sh, reports, nowMono) {
				delete(c.shardHealthySince, sh.ShardID)
				continue
			}
			entry, ok := c.shardHealthySince[sh.ShardID]
			if !ok || entry.term != sh.Term {
				c.shardHealthySince[sh.ShardID] = termTimer{term: sh.Term, since: nowMono}
				continue
			}
			if nowMono-entry.since >= c.cfg.PrimaryRebalanceSettle {
				settledShards = append(settledShards, sh)
			}
		}

		if pendingConfirm || !canTransferNow || len(settledShards) == 0 {
			continue
		}

		// Track eligible target nodes explicitly and count primaries per node
		// across all shards of this ShardKind so unhealthy shards still count
		// toward their primary's load.
		eligible := make(map[string]bool, len(t.Nodes))
		primaryCounts := make(map[string]int, len(t.Nodes))
		for id, n := range t.Nodes {
			if !n.Removed && !n.Drain && !n.Degraded &&
				n.ShardKinds.Accepts(kind) &&
				c.isNodeLive(t, reports, id, nowMono) &&
				c.reportBootMatches(t, reports, id) {
				eligible[id] = true
				primaryCounts[id] = 0
			}
		}
		for _, sh := range shards {
			if sh.Primary != "" {
				primaryCounts[sh.Primary]++
			}
		}

		// Priority 1: Pick the single direct 1-hop transfer maximizing
		// (fromCount - toCount) >= 2 among healthy, settled shards.
		for _, sh := range settledShards {
			fromC := primaryCounts[sh.Primary]
			for _, candidate := range sh.InSync {
				if !eligible[candidate] {
					continue
				}
				if _, healthy := c.isHealthyFollowerForTransfer(t, sh, candidate, reports, nowMono); !healthy {
					continue
				}
				toC := primaryCounts[candidate]
				diff := fromC - toC
				if diff < 2 {
					continue
				}
				better := chosenTo == "" ||
					diff > chosenDiff ||
					(diff == chosenDiff && fromC > chosenFromC) ||
					(diff == chosenDiff && fromC == chosenFromC && toC < chosenToC) ||
					(diff == chosenDiff && fromC == chosenFromC && toC == chosenToC && sh.ShardID < chosenShard.ShardID) ||
					(diff == chosenDiff && fromC == chosenFromC && toC == chosenToC && sh.ShardID == chosenShard.ShardID && candidate < chosenTo)
				if better {
					chosenShard = sh
					chosenTo = candidate
					chosenDiff = diff
					chosenFromC = fromC
					chosenToC = toC
				}
			}
		}

		// Priority 2: If no direct 1-hop move has been found across settled
		// kinds so far, evaluate shortest multi-hop augmenting paths over
		// healthy, settled shards for this kind (e.g. 7/6/5 -> 6/6/6 at RF=2).
		if chosenTo == "" {
			multiHop = c.pickMultiHopRebalanceMove(t, settledShards, eligible, primaryCounts, reports, nowMono, multiHop)
		}
	}

	if chosenTo == "" && multiHop.found {
		chosenShard = multiHop.shard
		chosenTo = multiHop.to
	}
	if chosenTo == "" {
		c.mu.Unlock()
		return nil
	}

	launchAsync := asyncRebalance && c.cfg.TransferPrimaryFunc != nil
	if launchAsync {
		c.rebalanceInFlight = true
		c.rebalanceInFlightShardID = chosenShard.ShardID
		c.rebalanceInFlightFromTerm = chosenShard.Term
	}
	c.mu.Unlock()

	if c.cfg.TransferPrimaryFunc != nil {
		runTransfer := func(parentCtx context.Context) error {
			callCtx, cancel := withClockTimeout(parentCtx, c.cfg.Clock, rebalanceTransferTimeout)
			defer cancel()
			err := c.cfg.TransferPrimaryFunc(callCtx, chosenShard.Primary, chosenShard.ShardID, chosenTo, chosenShard.Term)
			var targetTerm uint64
			if err == nil {
				targetTerm = chosenShard.Term + 1
				if curTbl := c.coord.Table(); curTbl != nil {
					if curSh, ok := curTbl.Shard(chosenShard.ShardID); ok && curSh.Term > chosenShard.Term {
						targetTerm = curSh.Term
					}
				}
			}
			c.mu.Lock()
			c.rebalanceInFlight = false
			c.rebalanceInFlightShardID = 0
			c.rebalanceInFlightFromTerm = 0
			c.lastRebalanceAt = c.cfg.Clock.MonoNow()
			c.hasRebalanced = true
			if err == nil {
				c.lastRebalanceShardID = chosenShard.ShardID
				c.lastRebalanceTargetTerm = targetTerm
				delete(c.shardHealthySince, chosenShard.ShardID)
				delete(c.slowPrimarySince, chosenShard.ShardID)
				delete(c.initPrimarySince, chosenShard.ShardID)
				delete(c.unhealthyPrimarySince, chosenShard.ShardID)
			}
			c.mu.Unlock()
			if err == nil {
				c.recordActionOK(parentCtx, "rebalance_primary")
			} else if parentCtx.Err() == nil {
				c.recordActionErr(parentCtx, "rebalance_primary", c.cfg.Clock.MonoNow(), err,
					"shard_id", chosenShard.ShardID,
					"shard_kind", chosenShard.Kind.String(),
					"from_node", chosenShard.Primary,
					"to_node", chosenTo,
					"term", chosenShard.Term,
				)
			}
			return err
		}
		if launchAsync {
			c.rebalanceWG.Add(1)
			go func() {
				defer c.rebalanceWG.Done()
				if err := runTransfer(ctx); err != nil && ctx.Err() == nil {
					// Already counted and rate-limit-logged inside runTransfer.
					return
				}
			}()
			return nil
		}
		err := runTransfer(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}

	next, err := proposeCmd(Command{
		Type:            CmdTransferPrimary,
		ShardID:         chosenShard.ShardID,
		ExpectedEpoch:   chosenShard.Epoch,
		ExpectedTerm:    chosenShard.Term,
		ProposerNodeID:  chosenShard.Primary,
		ProposerBootID:  chosenShard.PrimaryBootID,
		FromNode:        chosenShard.Primary,
		ToNode:          chosenTo,
		CandidateBootID: t.Nodes[chosenTo].BootID,
	})
	var targetTerm uint64
	if err == nil {
		targetTerm = chosenShard.Term + 1
		if next != nil {
			if curSh, ok := next.Shard(chosenShard.ShardID); ok && curSh.Term > chosenShard.Term {
				targetTerm = curSh.Term
			}
		}
	}
	c.mu.Lock()
	c.lastRebalanceAt = c.cfg.Clock.MonoNow()
	c.hasRebalanced = true
	if err == nil {
		c.lastRebalanceShardID = chosenShard.ShardID
		c.lastRebalanceTargetTerm = targetTerm
		delete(c.shardHealthySince, chosenShard.ShardID)
		delete(c.slowPrimarySince, chosenShard.ShardID)
		delete(c.initPrimarySince, chosenShard.ShardID)
		delete(c.unhealthyPrimarySince, chosenShard.ShardID)
	}
	c.mu.Unlock()
	if err == nil {
		c.recordActionOK(ctx, "rebalance_primary")
	} else if ctx.Err() == nil && !errors.Is(err, ErrNotLeader) {
		c.recordActionErr(ctx, "rebalance_primary", c.cfg.Clock.MonoNow(), err,
			"shard_id", chosenShard.ShardID,
			"shard_kind", chosenShard.Kind.String(),
			"from_node", chosenShard.Primary,
			"to_node", chosenTo,
			"term", chosenShard.Term,
		)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// a proposal can return a table with a new BootID in the same step.
// only the boot that missed reports for ReplaceAfter can use that timeout.
type expiredNodeBoots map[string]string

func (expired expiredNodeBoots) contains(id, bootID string) bool {
	boot, ok := expired[id]
	return ok && boot == bootID
}

func (c *Controller) updateDeadTracking(t *Table, reports map[string]NodeReportState, nowMono time.Duration, leader deathTrackingLeader) expiredNodeBoots {
	c.mu.Lock()
	defer c.mu.Unlock()
	// the controller can lose and regain leadership between steps.
	// time as a follower gives no evidence that a node missed reports.
	if c.deathTrackingLeader != leader {
		clear(c.nodeDeadSince)
		c.deathTrackingLeader = leader
	}
	var expired expiredNodeBoots
	for id, node := range t.Nodes {
		if node.Removed || c.isNodeLive(t, reports, id, nowMono) {
			delete(c.nodeDeadSince, id)
			continue
		}
		timer, exists := c.nodeDeadSince[id]
		// a report can arrive and expire between two controller steps.
		// it still ends the previous period of silence.
		report, reported := reports[id]
		if !exists || timer.bootID != node.BootID || (reported && report.ReceivedMono >= timer.since) {
			timer = nodeDeathTimer{bootID: node.BootID, since: nowMono}
			c.nodeDeadSince[id] = timer
			// the RPC budget can end the step before rebalanceReplicas
			// sees the outage.  the next move needs a full settle window.
			for kind := range c.replicaPoolHealthySince {
				if node.ShardKinds.Accepts(kind) {
					delete(c.replicaPoolHealthySince, kind)
				}
			}
		}
		if nowMono-timer.since >= c.cfg.ReplaceAfter {
			if expired == nil {
				expired = make(expiredNodeBoots)
			}
			expired[id] = timer.bootID
		}
	}
	return expired
}

func (c *Controller) pruneTracking(t *Table, nowMono time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for sid, entry := range c.slowPrimarySince {
		if shard, ok := t.Shards[sid]; !ok || shard.Term != entry.term {
			delete(c.slowPrimarySince, sid)
		}
	}
	for sid, entry := range c.initPrimarySince {
		if shard, ok := t.Shards[sid]; !ok || shard.Term != entry.term {
			delete(c.initPrimarySince, sid)
		}
	}
	for sid, entry := range c.unhealthyPrimarySince {
		if shard, ok := t.Shards[sid]; !ok || shard.Term != entry.term {
			delete(c.unhealthyPrimarySince, sid)
		}
	}
	for sid := range c.wipedPrimaryLogAt {
		if _, ok := t.Shards[sid]; !ok {
			delete(c.wipedPrimaryLogAt, sid)
		}
	}
	for sid, entry := range c.shardHealthySince {
		if shard, ok := t.Shards[sid]; !ok || shard.Term != entry.term {
			delete(c.shardHealthySince, sid)
		}
	}
	for sid := range c.activeReplicaMoves {
		if shard, ok := t.Shards[sid]; !ok || len(shard.Replicas) <= t.RF {
			delete(c.activeReplicaMoves, sid)
		}
	}
	for k, ts := range c.abortedReplicaMoveCooldown {
		if _, hasShard := t.Shards[k.shardID]; !hasShard {
			delete(c.abortedReplicaMoveCooldown, k)
			continue
		}
		if n, hasNode := t.Nodes[k.nodeID]; !hasNode || n.Removed {
			delete(c.abortedReplicaMoveCooldown, k)
			continue
		}
		if nowMono-ts >= c.cfg.ReplicaMoveAbortCooldown {
			delete(c.abortedReplicaMoveCooldown, k)
		}
	}
	for k, entry := range c.slowFollowerSince {
		shard, hasShard := t.Shards[k.shardID]
		if !hasShard || shard.Term != entry.term || !slices.Contains(shard.InSync, k.nodeID) {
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
	if lbp, ok := c.coord.(leaseBookProvider); ok {
		if lb := lbp.LeaseBook(); lb != nil {
			lb.PruneRemoved(t, nowMono)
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

// isOperatorDrain reports whether node has a persistent operator-initiated
// drain (DrainBootID == ""), as opposed to a boot-scoped graceful shutdown
// drain that clears automatically once the node restarts with a fresh BootID.
func isOperatorDrain(node NodeRow) bool {
	return node.Drain && node.DrainBootID == ""
}

func (expired expiredNodeBoots) replicasNeedingReplacement(t *Table, shard ShardRow) []string {
	var out []string
	for _, id := range shard.Replicas {
		node, ok := t.Nodes[id]
		// Operator drains (DrainBootID == "") trigger immediate RF+1 replica
		// replacement. Boot-scoped shutdown drains (DrainBootID != "") only
		// prevent primary/replica placement onto the stopping node during a
		// rolling restart and rely on ReplaceAfter if the node does not return.
		if !ok || node.Removed || node.Degraded || isOperatorDrain(node) {
			out = append(out, id)
			continue
		}
		if expired.contains(id, node.BootID) {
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
	liveOtherInSync := 0
	for _, id := range shard.InSync {
		if id == fromNode {
			continue
		}
		node, ok := t.Nodes[id]
		if !ok || node.Removed {
			continue
		}
		if !c.isNodeLive(t, reports, id, nowMono) || !c.reportBootMatches(t, reports, id) {
			continue
		}
		if sr, hasSR := reports[id].Report.Shards[shard.ShardID]; hasSR && (sr.NeedsCatchup || sr.Stuck || sr.Role == "catchup" || sr.Role == "recovering") {
			continue
		}
		liveOtherInSync++
		if node.Degraded || node.Drain {
			continue
		}
		healthyInSync = append(healthyInSync, id)
	}
	// the target is a healthy live InSync peer, and RF live InSync peers stay
	// after fromNode leaves.  live draining or degraded peers count toward the
	// RF when the shard is at RF+1.  without that, a drain of more than one
	// node at a time never frees the extra replica and stops.
	if len(healthyInSync) == 0 {
		return ""
	}
	if len(healthyInSync) < t.RF {
		if len(shard.Replicas) <= t.RF || len(shard.InSync) <= t.RF || liveOtherInSync < t.RF {
			return ""
		}
	}
	healthyLimit := c.slowPrimaryHealthyFollowerUS(shard.Kind)
	primaryAckP99 := c.primaryFollowerAckP99US(t, shard, reports, nowMono)
	type targetCand struct {
		id         string
		ineligible bool
		belowLimit bool
		effLatency uint64
	}
	cands := make([]targetCand, 0, len(healthyInSync))
	for _, id := range healthyInSync {
		lat := peerLatencyUS(shard, id, reports, primaryAckP99)
		ineligible := false
		if shard.Primary == fromNode {
			_, ineligible = transferTargetReportIneligible(t, shard, id, reports, nowMono, c.cfg.NodeDeadAfter, true)
		}
		cands = append(cands, targetCand{
			id:         id,
			ineligible: ineligible,
			belowLimit: lat < healthyLimit,
			effLatency: lat,
		})
	}
	slices.SortFunc(cands, func(a, b targetCand) int {
		if a.ineligible != b.ineligible {
			if !a.ineligible {
				return -1
			}
			return 1
		}
		if a.belowLimit != b.belowLimit {
			if a.belowLimit {
				return -1
			}
			return 1
		}
		if a.effLatency < b.effLatency {
			return -1
		}
		if a.effLatency > b.effLatency {
			return 1
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	return cands[0].id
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
		if !n.ShardKinds.Accepts(shard.Kind) {
			continue
		}
		if !c.isNodePlacementEligible(t, reports, n.ID, nowMono) {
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
