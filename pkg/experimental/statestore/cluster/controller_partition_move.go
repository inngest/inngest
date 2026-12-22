package cluster

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// Default thresholds for PartitionMoveOrchestrator.
const (
	// DefaultPartSnapChunkBytes is the default payload byte budget per logical
	// snapshot chunk RPC (1 MiB).
	DefaultPartSnapChunkBytes uint32 = 1 << 20
	// DefaultPartTailFetchBytes is the default payload byte budget per tail
	// batch fetch RPC (4 MiB, safely within CallBulk's 40 MiB frame limit).
	DefaultPartTailFetchBytes uint32 = 4 << 20
	// DefaultPartMaxFreezeTailGap is the default pre-freeze sequence lag
	// ceiling between source CommittedSeq and target DurableSeq before
	// durably marking FreezeSent in the control plane.
	DefaultPartMaxFreezeTailGap uint64 = 512

	// defaultMaxPreFreezeCatchupRounds bounds tight consecutive FetchTail +
	// InstallTail catchup rounds inside a single stepPreFreeze call so hot
	// partitions converge without yielding Controller.StepInterval per round
	// while still bounding per-tick controller work.
	defaultMaxPreFreezeCatchupRounds = 16
	// defaultMaxPreFreezeForceFreezeLag caps the remaining lag under which
	// stepPreFreeze proceeds to CmdPartitionMarkFreezeSent when catchup stalls
	// or exhausts its tight round budget on a sustained hot writer (Step 3
	// Freeze + Step 4a frozen tail drain safely finishes any bounded lag).
	defaultMaxPreFreezeForceFreezeLag uint64 = 16384
	// preFreezeStallThreshold is the number of consecutive non-shrinking
	// catchup rounds before breaking out to FreezeSent when within
	// defaultMaxPreFreezeForceFreezeLag.
	preFreezeStallThreshold = 3

	// DefaultPartSnapSliceDuration is the default per-tick wall-clock slice
	// budget for streaming snapshot chunks of one partition when
	// SnapResumeCache is enabled.
	DefaultPartSnapSliceDuration = 500 * time.Millisecond
	// DefaultPartMaxSnapChunksPerStep is the default maximum number of snapshot
	// chunks transferred for one partition in a single step when
	// SnapResumeCache is enabled.
	DefaultPartMaxSnapChunksPerStep = 32
	// DefaultTier0TargetRPCTimeout bounds per-RPC wait time for lightweight
	// Tier-0 PartitionStatus probes during post-freeze / post-publish phases so
	// a crashed or blackholed target primary fails fast and rolls back to the
	// alive retained source well within client retry budgets. Kept with
	// DefaultTier0TargetWriteTimeout well below the 2s partitionMoveStepContext
	// budget (1350ms combined, >=650ms headroom for prior RPCs + rollback Raft).
	DefaultTier0TargetRPCTimeout = 350 * time.Millisecond
	// DefaultTier0TargetWriteTimeout bounds durable Tier-0 target write RPCs
	// (InstallTail, ActivatePartition) that execute replicated WAL fsyncs so a
	// slow healthy primary does not spuriously time out and roll back; if this
	// budget expires, the orchestrator probes PartitionStatus with
	// Tier0TargetRPCTimeout before declaring the target primary dead.
	DefaultTier0TargetWriteTimeout = 1000 * time.Millisecond
)

var errSnapSliceYield = errors.New("cluster: snapshot transfer yielded per-tick slice budget")

type partSnapResumeKey struct {
	partID    partition.PartitionID
	epoch     partition.OwnershipEpoch
	targetGen uint64
}

type partSnapResumeEntry struct {
	srcGroupID     uint32
	targetGroupID  uint32
	srcTopo        string
	targetTopo     string
	snapID         uint64
	snapSeq        partition.PartitionSeq
	cursor         []byte
	nextChunkIndex uint64
}

// PartSnapResumeCache holds volatile per-migration snapshot transfer cursors
// across controller ticks so large multi-chunk snapshots advance monotonically
// without restarting from chunk 0 on every tick. Because this cache is strictly
// an optimization (never authoritative), controller failover, source/target
// topology changes, or source session expiry cleanly fall back to SnapID == 0.
type PartSnapResumeCache struct {
	mu      sync.Mutex
	entries map[partSnapResumeKey]partSnapResumeEntry
}

// NewPartSnapResumeCache constructs an empty volatile snapshot resume cache.
func NewPartSnapResumeCache() *PartSnapResumeCache {
	return &PartSnapResumeCache{
		entries: make(map[partSnapResumeKey]partSnapResumeEntry),
	}
}

func (c *PartSnapResumeCache) get(
	key partSnapResumeKey,
	srcGroupID, targetGroupID uint32,
	srcTopo, targetTopo string,
) (partSnapResumeEntry, bool) {
	if c == nil {
		return partSnapResumeEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return partSnapResumeEntry{}, false
	}
	if ent.snapID == 0 ||
		ent.srcGroupID != srcGroupID ||
		ent.targetGroupID != targetGroupID ||
		ent.srcTopo != srcTopo ||
		ent.targetTopo != targetTopo {
		delete(c.entries, key)
		return partSnapResumeEntry{}, false
	}
	ent.cursor = bytes.Clone(ent.cursor)
	return ent, true
}

func (c *PartSnapResumeCache) put(key partSnapResumeKey, ent partSnapResumeEntry) {
	if c == nil {
		return
	}
	ent.cursor = bytes.Clone(ent.cursor)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[partSnapResumeKey]partSnapResumeEntry)
	}
	c.entries[key] = ent
	c.mu.Unlock()
}

func (c *PartSnapResumeCache) delete(key partSnapResumeKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *PartSnapResumeCache) prune(tbl *Table) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return
	}
	if tbl == nil || len(tbl.Partitions) == 0 {
		clear(c.entries)
		return
	}
	for k, ent := range c.entries {
		row, ok := tbl.Partition(k.partID)
		if !ok ||
			row.Migration == nil ||
			row.Migration.Aborting ||
			row.OwnerGroupID != row.Migration.SrcGroupID ||
			row.OwnershipEpoch != k.epoch ||
			row.Migration.TargetGen != k.targetGen ||
			row.Migration.SrcGroupID != ent.srcGroupID ||
			row.Migration.TargetGroupID != ent.targetGroupID {
			delete(c.entries, k)
		}
	}
}

// Len returns the number of cached snapshot resume entries.
func (c *PartSnapResumeCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

// groupTopologyFingerprint captures a group's current term, epoch, primary boot
// identity, and InSync member boot identities so a primary failover or member
// restart automatically invalidates any volatile snapshot resume cursor (whose
// in-memory staging buffer on target or read session on source may have been
// dropped across restart).
func groupTopologyFingerprint(tbl *Table, groupID uint32) string {
	if tbl == nil {
		return ""
	}
	sr, ok := tbl.Shard(groupID)
	if !ok {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d:%d:%s:%s", sr.Term, sr.Epoch, sr.Primary, sr.PrimaryBootID)
	if len(sr.InSync) > 0 {
		peers := slices.Clone(sr.InSync)
		slices.Sort(peers)
		for _, pid := range peers {
			bootID := ""
			if nr, exists := tbl.Nodes[pid]; exists {
				bootID = nr.BootID
			}
			fmt.Fprintf(&b, "|%s=%s", pid, bootID)
		}
	}
	return b.String()
}

// PartitionMoveTransport abstracts inter-group partition migration RPCs so the
// 7-step controller orchestrator is decoupled from raw TCP framing and testable
// under deterministic fault injection.
type PartitionMoveTransport interface {
	ReadSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapReadReq) (PartSnapReadResp, error)
	InstallSnapshotChunk(ctx context.Context, groupID uint32, req PartSnapInstallReq) (PartSnapInstallResp, error)
	FetchTail(ctx context.Context, groupID uint32, req PartTailFetchReq) (PartTailFetchResp, error)
	InstallTail(ctx context.Context, groupID uint32, req PartTailInstallReq) (PartTailInstallResp, error)
	FreezePartition(ctx context.Context, groupID uint32, req PartFreezeReq) (PartFreezeResp, error)
	PartitionStatus(ctx context.Context, groupID uint32, req PartStatusReq) (PartStatusResp, error)
	ActivatePartition(ctx context.Context, groupID uint32, req PartActivateReq) (PartActivateResp, error)
	UnfreezePartition(ctx context.Context, groupID uint32, req PartUnfreezeReq) (PartUnfreezeResp, error)
	ReclaimPartition(ctx context.Context, groupID uint32, req PartReclaimReq) (PartReclaimResp, error)
}

// PartitionGroupHealth supplies replication-group liveness and post-freeze
// retarget selection to PartitionMoveOrchestrator.
type PartitionGroupHealth interface {
	IsGroupAlive(tbl *Table, groupID uint32) bool
	PickRetargetGroup(tbl *Table, row PartitionRow) (uint32, bool)
}

// PartitionMoveConfig configures chunk sizes and freeze-lag thresholds for
// PartitionMoveOrchestrator. Zero values fall back to package defaults.
type PartitionMoveConfig struct {
	SnapChunkBytes uint32
	TailFetchBytes uint32
	// MaxFreezeTailGap sets the maximum sequence lag allowed between source
	// CommittedSeq and target DurableSeq before proposing
	// CmdPartitionMarkFreezeSent. Zero defaults to DefaultPartMaxFreezeTailGap
	// unless FreezeOnlyWhenZeroLag is true.
	MaxFreezeTailGap uint64
	// FreezeOnlyWhenZeroLag forces MaxFreezeTailGap to 0 so Step 3a waits
	// until target DurableSeq == source CommittedSeq before marking FreezeSent.
	FreezeOnlyWhenZeroLag bool
	// AllowFrozenRetarget permits post-freeze CmdPartitionRetarget onto a cold
	// replacement group (which holds the source frozen across a full snapshot
	// transfer). When false (the default), post-freeze target death prefers
	// CmdPartitionAbortMigration (abort + unfreeze + fresh restart) unless a
	// replacement group already holds a warm snapshot at OwnershipEpoch.
	AllowFrozenRetarget bool
	// SnapResumeCache, when non-nil, enables volatile resumable chunked
	// snapshot transfers across controller ticks and bounds per-tick snapshot
	// work by SnapSliceDuration / MaxSnapChunksPerStep. When nil, snapshot
	// transfer runs synchronously to completion in a single step.
	SnapResumeCache *PartSnapResumeCache
	// SnapSliceDuration bounds wall-clock time spent streaming snapshot chunks
	// for one partition in a single step when SnapResumeCache != nil.
	SnapSliceDuration time.Duration
	// MaxSnapChunksPerStep bounds the number of snapshot chunks transferred for
	// one partition in a single step when SnapResumeCache != nil.
	MaxSnapChunksPerStep int
	// Tier0TargetRPCTimeout bounds lightweight PartitionStatus probes during
	// unwritable Tier-0 phases (post-freeze / published-unactivated) so a dead
	// or blackholed target primary triggers prompt rollback/abort to the alive
	// retained source rather than blocking writes across a full failover window.
	// Zero defaults to DefaultTier0TargetRPCTimeout.
	Tier0TargetRPCTimeout time.Duration
	// Tier0TargetWriteTimeout bounds durable write RPCs (InstallTail,
	// ActivatePartition) during unwritable Tier-0 phases. Zero defaults to
	// DefaultTier0TargetWriteTimeout.
	Tier0TargetWriteTimeout time.Duration
	Logger                  *slog.Logger
}

func (cfg PartitionMoveConfig) withDefaults() PartitionMoveConfig {
	if cfg.SnapChunkBytes == 0 {
		cfg.SnapChunkBytes = DefaultPartSnapChunkBytes
	}
	if cfg.TailFetchBytes == 0 {
		cfg.TailFetchBytes = DefaultPartTailFetchBytes
	}
	if cfg.MaxFreezeTailGap == 0 && !cfg.FreezeOnlyWhenZeroLag {
		cfg.MaxFreezeTailGap = DefaultPartMaxFreezeTailGap
	}
	if cfg.SnapResumeCache != nil {
		if cfg.SnapSliceDuration <= 0 {
			cfg.SnapSliceDuration = DefaultPartSnapSliceDuration
		}
		if cfg.MaxSnapChunksPerStep <= 0 {
			cfg.MaxSnapChunksPerStep = DefaultPartMaxSnapChunksPerStep
		}
	}
	if cfg.Tier0TargetRPCTimeout <= 0 {
		cfg.Tier0TargetRPCTimeout = DefaultTier0TargetRPCTimeout
	}
	if cfg.Tier0TargetWriteTimeout <= 0 {
		cfg.Tier0TargetWriteTimeout = DefaultTier0TargetWriteTimeout
	}
	return cfg
}

// PartitionMoveOrchestrator drives the 7-step live partition migration state
// machine (ClusterPartitionMove.tla) strictly from durable control-plane
// Table state and idempotent PartitionStatus queries on source/target groups.
// It keeps zero mandatory volatile per-migration state so controller failover
// (CoordinatorRecover) resumes any in-flight migration seamlessly.
type PartitionMoveOrchestrator struct {
	coord     Coordinator
	transport PartitionMoveTransport
	health    PartitionGroupHealth
	cfg       PartitionMoveConfig
}

// NewPartitionMoveOrchestrator constructs a stateless orchestrator backed by
// coord, transport, and health.
func NewPartitionMoveOrchestrator(
	coord Coordinator,
	transport PartitionMoveTransport,
	health PartitionGroupHealth,
	cfg PartitionMoveConfig,
) *PartitionMoveOrchestrator {
	return &PartitionMoveOrchestrator{
		coord:     coord,
		transport: transport,
		health:    health,
		cfg:       cfg.withDefaults(),
	}
}

func (o *PartitionMoveOrchestrator) log() *slog.Logger {
	return defaultLogger(o.cfg.Logger)
}

func (o *PartitionMoveOrchestrator) maxFreezeTailGap() uint64 {
	if o.cfg.FreezeOnlyWhenZeroLag {
		return 0
	}
	return o.cfg.MaxFreezeTailGap
}

func (o *PartitionMoveOrchestrator) isGroupAlive(tbl *Table, groupID uint32) bool {
	if o.health == nil {
		return true
	}
	return o.health.IsGroupAlive(tbl, groupID)
}

func (o *PartitionMoveOrchestrator) propose(ctx context.Context, raftTerm uint64, cmd Command) (*Table, error) {
	if raftTerm > 0 {
		if tfc, ok := o.coord.(termFencedCoordinator); ok {
			return tfc.ProposeForTerm(ctx, raftTerm, cmd)
		}
		cmd.ExpectedRaftTerm = raftTerm
	}
	if !o.coord.IsLeader() {
		return nil, ErrNotLeader
	}
	return o.coord.Propose(ctx, cmd)
}

// StartMove proposes Step 1a (CmdPartitionStartMigration) to begin migrating
// partID from its current owner group to targetGroupID.
func (o *PartitionMoveOrchestrator) StartMove(
	ctx context.Context,
	raftTerm uint64,
	partID partition.PartitionID,
	targetGroupID uint32,
) (*Table, error) {
	if o.coord == nil {
		return nil, fmt.Errorf("%w: coordinator is nil", ErrInvalidCommand)
	}
	return o.StartMoveWithTable(ctx, raftTerm, o.coord.Table(), partID, targetGroupID)
}

// StartMoveWithTable proposes Step 1a (CmdPartitionStartMigration) against a
// caller-snapshotted routing table tbl (e.g. captured alongside leaderTerm in
// Controller.StartPartitionMove).
func (o *PartitionMoveOrchestrator) StartMoveWithTable(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	partID partition.PartitionID,
	targetGroupID uint32,
) (*Table, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if o.coord == nil {
		return nil, fmt.Errorf("%w: coordinator is nil", ErrInvalidCommand)
	}
	if tbl == nil {
		tbl = o.coord.Table()
	}
	if tbl == nil {
		return nil, fmt.Errorf("%w: routing table unavailable", ErrInvalidCommand)
	}
	row, ok := tbl.Partition(partID)
	if !ok {
		return nil, fmt.Errorf("%w: partition %d", ErrPartitionNotFound, partID)
	}
	if row.Migration != nil {
		return nil, fmt.Errorf("%w: partition %d already has an active migration", ErrInvalidCommand, partID)
	}
	if !o.isGroupAlive(tbl, row.OwnerGroupID) {
		return nil, fmt.Errorf("%w: source group %d is not alive", ErrPeerUnavailable, row.OwnerGroupID)
	}
	if !o.isGroupAlive(tbl, targetGroupID) {
		return nil, fmt.Errorf("%w: target group %d is not alive", ErrPartTargetDead, targetGroupID)
	}
	return o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		TargetGroupID:          targetGroupID,
	})
}

// partitionMovePriorityTier assigns an urgency tier to an active partition
// migration so unwritable partitions always make progress before bulk
// pre-freeze snapshot transfers:
//   - Tier 0 (unwritable/critical): Aborting, published-unactivated (Step 6),
//     or post-freeze (FreezeSent, Steps 3b-5).
//   - Tier 1 (fast control cleanup): OwnerActivated on Target (Step 7 reclaim).
//   - Tier 2 (pre-freeze bulk work): !FreezeSent (Step 1b snapshot / Step 2 tail).
func partitionMovePriorityTier(row PartitionRow) int {
	m := row.Migration
	if m == nil {
		return 3
	}
	if m.Aborting {
		return 0
	}
	if row.OwnerGroupID == m.TargetGroupID {
		if !row.OwnerActivated {
			return 0
		}
		return 1
	}
	if m.FreezeSent {
		return 0
	}
	return 2
}

// StepAllPartitions advances every partition in tbl that has an active
// migration by one idempotent step, prioritized by urgency tier (Tier 0
// unwritable/frozen/aborting -> Tier 1 post-activation reclaim -> Tier 2
// pre-freeze bulk work) and deterministic ascending PartitionID within each tier.
func (o *PartitionMoveOrchestrator) StepAllPartitions(ctx context.Context, raftTerm uint64, tbl *Table) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.coord == nil || o.transport == nil {
		return fmt.Errorf("%w: orchestrator missing coordinator or transport", ErrInvalidCommand)
	}
	if tbl == nil {
		tbl = o.coord.Table()
	}
	if o.cfg.SnapResumeCache != nil {
		o.cfg.SnapResumeCache.prune(tbl)
	}
	if tbl == nil || len(tbl.Partitions) == 0 {
		return nil
	}
	var ids []partition.PartitionID
	for id, row := range tbl.Partitions {
		if row.Migration != nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.SortFunc(ids, func(a, b partition.PartitionID) int {
		ta := partitionMovePriorityTier(tbl.Partitions[a])
		tb := partitionMovePriorityTier(tbl.Partitions[b])
		if ta != tb {
			return cmp.Compare(ta, tb)
		}
		return cmp.Compare(a, b)
	})
	curTbl := tbl
	var firstErr error
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if i > 0 {
			if latest := o.coord.Table(); latest != nil && latest.Version >= curTbl.Version {
				curTbl = latest
			}
		}
		_, err := o.StepPartitionMove(ctx, raftTerm, curTbl, id)
		if err != nil {
			if errors.Is(err, ErrNotLeader) || ctx.Err() != nil {
				return err
			}
			o.log().Warn("controller: partition migration step failed",
				"partition_id", id,
				"err", err,
			)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// StepPartitionMove executes one idempotent state-machine step for partID
// strictly according to ClusterPartitionMove.tla and durable Table state.
//
// It returns done=true when partID has resolved to the idle state
// (Migration == nil), either because it was already idle or because this step
// committed a terminal command (CompleteMigration, CancelPreFreeze, or
// CompleteAbort). It returns done=false, err=nil when progress was made (or
// waiting on async commit) and another step should be scheduled against the
// updated Table.
func (o *PartitionMoveOrchestrator) StepPartitionMove(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	partID partition.PartitionID,
) (done bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if o.coord == nil || o.transport == nil {
		return false, fmt.Errorf("%w: orchestrator missing coordinator or transport", ErrInvalidCommand)
	}
	if tbl == nil {
		tbl = o.coord.Table()
	}
	row, ok := tbl.Partition(partID)
	if !ok {
		return false, fmt.Errorf("%w: partition %d", ErrPartitionNotFound, partID)
	}

	// Branch 1: Idle.
	if row.Migration == nil {
		return true, nil
	}
	m := row.Migration

	// Branch 2: Aborting (entered via AbortMigration or RecoverDeadDest).
	if m.Aborting {
		return o.stepAborting(ctx, raftTerm, tbl, row)
	}

	// Branch 3: Published to Target, not yet activated (Step 6 or RecoverDeadDest).
	if row.OwnerGroupID == m.TargetGroupID && !row.OwnerActivated {
		return o.stepPublished(ctx, raftTerm, tbl, row)
	}

	// Branch 4: Published and activated on Target (Step 7 SafeReclaim).
	if row.OwnerGroupID == m.TargetGroupID && row.OwnerActivated {
		return o.stepActivatedReclaim(ctx, raftTerm, tbl, row)
	}

	// Branch 5: Source still owns the partition.
	if row.OwnerGroupID != m.SrcGroupID {
		return false, fmt.Errorf("%w: partition %d owner %d is neither src %d nor target %d",
			ErrInvalidCommand, partID, row.OwnerGroupID, m.SrcGroupID, m.TargetGroupID)
	}
	if !m.FreezeSent {
		// Branch 5a: Pre-freeze (Steps 1b, 2, 3a, or CancelPreFreeze).
		return o.stepPreFreeze(ctx, raftTerm, tbl, row)
	}
	// Branch 5b: Post-freeze (Steps 3b-3d, 4a-4b, 5, Retarget, or AbortMigration).
	return o.stepPostFreeze(ctx, raftTerm, tbl, row)
}

// stepAborting drives DeliverUnfreezeCmd + CompleteAbort for both
// AbortMigration (localEpoch == cpEpoch-1) and RecoverDeadDest
// (localEpoch == cpEpoch-2), querying Src status rather than guessing the delta.
func (o *PartitionMoveOrchestrator) stepAborting(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if row.OwnerGroupID != m.SrcGroupID {
		return false, fmt.Errorf("%w: aborting partition %d owner %d != src %d",
			ErrInvalidCommand, row.PartitionID, row.OwnerGroupID, m.SrcGroupID)
	}
	if !o.isGroupAlive(tbl, m.SrcGroupID) {
		return false, fmt.Errorf("%w: source group %d unavailable during abort", ErrPeerUnavailable, m.SrcGroupID)
	}

	srcStatus, err := o.queryStatus(ctx, m.SrcGroupID, row.PartitionID)
	if err != nil {
		return false, err
	}
	if srcStatus.Reclaimed {
		return false, fmt.Errorf("%w: aborting source group %d already reclaimed partition %d",
			ErrPartReclaimed, m.SrcGroupID, row.PartitionID)
	}
	if srcStatus.LocalEpoch > row.OwnershipEpoch {
		return false, fmt.Errorf("%w: aborting source epoch %d ahead of CP epoch %d",
			ErrPartFutureEpoch, srcStatus.LocalEpoch, row.OwnershipEpoch)
	}

	// Idempotent recovery: strictly match ClusterPartitionMove.tla CompleteAbort
	// + PartitionWritable (active, unfrozen, unreclaimed at exact CP epoch).
	if !srcStatus.Frozen && srcStatus.LocalEpoch == row.OwnershipEpoch {
		if !srcStatus.Active {
			return false, fmt.Errorf("%w: aborting source group %d is not active at epoch %d",
				ErrPartStaleEpoch, m.SrcGroupID, row.OwnershipEpoch)
		}
		if _, err := o.propose(ctx, raftTerm, Command{
			Type:                   CmdPartitionCompleteAbort,
			PartitionID:            row.PartitionID,
			ExpectedOwnershipEpoch: row.OwnershipEpoch,
		}); err != nil {
			return false, err
		}
		return true, nil
	}

	// Src is still frozen (or at a lower epoch than row.OwnershipEpoch):
	// deliver UnfreezePartition with ExpectedEpoch == srcStatus.LocalEpoch and
	// NewEpoch == row.OwnershipEpoch.
	if !srcStatus.LocalEpoch.Valid() || srcStatus.LocalEpoch >= row.OwnershipEpoch {
		return false, fmt.Errorf("%w: partition %d frozen source epoch %d incompatible with CP epoch %d",
			ErrPartStaleEpoch, row.PartitionID, srcStatus.LocalEpoch, row.OwnershipEpoch)
	}
	resp, err := o.transport.UnfreezePartition(ctx, m.SrcGroupID, PartUnfreezeReq{
		GroupID:       m.SrcGroupID,
		PartitionID:   row.PartitionID,
		ExpectedEpoch: srcStatus.LocalEpoch,
		NewEpoch:      row.OwnershipEpoch,
	})
	if err != nil {
		return false, err
	}
	if rerr := resp.Err.Err(); rerr != nil {
		return false, rerr
	}
	// Yield so the next step verifies status and commits CmdPartitionCompleteAbort.
	return false, nil
}

func (o *PartitionMoveOrchestrator) tier0TargetCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if o.cfg.Tier0TargetRPCTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, o.cfg.Tier0TargetRPCTimeout)
}

func (o *PartitionMoveOrchestrator) tier0TargetWriteCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if o.cfg.Tier0TargetWriteTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, o.cfg.Tier0TargetWriteTimeout)
}

// confirmTargetPrimaryUnavailableOnWriteErr decides whether an error from a
// durable Tier-0 write RPC (InstallTail, ActivatePartition) proves the target
// primary is unavailable and warrants rollback/abort. Definitive transport or
// role errors return true immediately; DeadlineExceeded triggers a fast
// PartitionStatus probe (Tier0TargetRPCTimeout) so a slow healthy fsync does
// not spuriously roll back a live migration.
func (o *PartitionMoveOrchestrator) confirmTargetPrimaryUnavailableOnWriteErr(
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
	rpcErr error,
) bool {
	if !isTargetPrimaryUnavailableErr(rpcErr, ctx) {
		return false
	}
	if !errors.Is(rpcErr, context.DeadlineExceeded) {
		return true
	}
	probeCtx, cancelProbe := o.tier0TargetCtx(ctx)
	_, _, probeErr := o.queryStatusAllowAbsent(probeCtx, groupID, partID)
	cancelProbe()
	return isTargetPrimaryUnavailableErr(probeErr, ctx)
}

// isTargetPrimaryUnavailableErr reports whether err from a migration RPC
// indicates that the group's primary is currently unreachable, dead, fenced,
// or not serving (as opposed to caller/controller cancellation or an
// authoritative protocol rejection from a live primary).
func isTargetPrimaryUnavailableErr(err error, parentCtx context.Context) bool {
	if err == nil {
		return false
	}
	if parentCtx != nil && parentCtx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrPartFutureEpoch) ||
		errors.Is(err, ErrPartSeqGap) ||
		errors.Is(err, ErrPartNotFound) ||
		errors.Is(err, ErrPartReclaimed) ||
		errors.Is(err, ErrPartFrozen) ||
		errors.Is(err, ErrInvalidCommand) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, ErrNotLeader) ||
		errors.Is(err, ErrCatchupAborted) ||
		errors.Is(err, ErrCatchupStalled) ||
		errors.Is(err, ErrNeedCatchup) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrPeerUnavailable) ||
		errors.Is(err, ErrPartTargetDead) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrShardNotFound) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, shard.ErrFenced) ||
		errors.Is(err, shard.ErrWALHalted) ||
		errors.Is(err, wal.ErrWALHalted) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var npe *NotPrimaryError
	if errors.As(err, &npe) {
		return true
	}
	var wse *WrongShardError
	if errors.As(err, &wse) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// stepPublished handles Step 6 activation (ActivatePartition -> AckActivated)
// or dead-destination rollback (RecoverDeadDest) when Target died, lost its
// primary while Source is open and frozen, or lost its durable copy before Step 6.
func (o *PartitionMoveOrchestrator) stepPublished(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if !o.isGroupAlive(tbl, m.TargetGroupID) {
		return o.proposeRecoverDeadDest(ctx, raftTerm, tbl, row)
	}

	if row.OwnershipEpoch <= 1 {
		return false, fmt.Errorf("%w: published partition %d has invalid epoch %d",
			ErrPartStaleEpoch, row.PartitionID, row.OwnershipEpoch)
	}
	prevEpoch := row.OwnershipEpoch - 1

	// Always derive ExpectedSeq from durable CP PartitionMigration.FrozenAtSeq
	// (NEVER fall back to target's reported DurableSeq). When SrcGroupID is
	// alive, cross-check that the retained frozen source still agrees. If the
	// source primary is transiently unreachable (e.g. failing over), do not
	// block activation of a healthy target, and record srcReachable so we only
	// fast-rollback a dead target primary onto an open source primary.
	expectedSeq := m.FrozenAtSeq
	srcReachable := false
	if o.isGroupAlive(tbl, m.SrcGroupID) {
		srcCtx, cancelSrc := o.tier0TargetCtx(ctx)
		srcStatus, err := o.queryStatus(srcCtx, m.SrcGroupID, row.PartitionID)
		cancelSrc()
		if err != nil {
			if !isTargetPrimaryUnavailableErr(err, ctx) {
				return false, err
			}
			o.log().Warn("controller: retained source primary transiently unreachable during Step 6; proceeding with durable CP frozen_at_seq",
				"partition_id", row.PartitionID,
				"src_group_id", m.SrcGroupID,
				"err", err,
			)
		} else {
			if srcStatus.Reclaimed || !srcStatus.Frozen || srcStatus.LocalEpoch != prevEpoch {
				return false, fmt.Errorf("%w: retained source group %d invalid during Step 6 (frozen=%v reclaimed=%v epoch=%d want=%d)",
					ErrPartStaleEpoch, m.SrcGroupID, srcStatus.Frozen, srcStatus.Reclaimed, srcStatus.LocalEpoch, prevEpoch)
			}
			if srcStatus.FrozenAtSeq != expectedSeq {
				return false, fmt.Errorf("%w: retained source frozen seq %d != durable CP frozen_at_seq %d",
					ErrPartSeqGap, srcStatus.FrozenAtSeq, expectedSeq)
			}
			srcReachable = true
		}
	}

	recoverIfTargetPrimaryUnreachable := func(rpcErr error) (bool, error) {
		if !isTargetPrimaryUnavailableErr(rpcErr, ctx) {
			return false, rpcErr
		}
		// If Target already committed AckActivated before crashing or timing
		// out, Step 6 is already complete and we must NOT roll back.
		if latestRow, ok := o.coord.Table().Partition(row.PartitionID); ok &&
			(latestRow.OwnershipEpoch != row.OwnershipEpoch ||
				latestRow.OwnerGroupID != m.TargetGroupID ||
				latestRow.OwnerActivated) {
			return false, nil
		}
		if !srcReachable {
			return false, rpcErr
		}
		o.log().Warn("controller: published target primary unreachable before activation; rolling back promptly via RecoverDeadDest",
			"partition_id", row.PartitionID,
			"target_group_id", m.TargetGroupID,
			"src_group_id", m.SrcGroupID,
			"epoch", row.OwnershipEpoch,
			"err", rpcErr,
		)
		done, recErr := o.proposeRecoverDeadDest(ctx, raftTerm, tbl, row)
		if recErr != nil {
			if latestRow, ok := o.coord.Table().Partition(row.PartitionID); ok &&
				latestRow.OwnershipEpoch == row.OwnershipEpoch &&
				latestRow.OwnerGroupID == m.TargetGroupID &&
				latestRow.OwnerActivated {
				return false, nil
			}
		}
		return done, recErr
	}

	destCtx, cancelDest := o.tier0TargetCtx(ctx)
	destStatus, notHosted, err := o.queryStatusAllowAbsent(destCtx, m.TargetGroupID, row.PartitionID)
	cancelDest()
	if err != nil {
		return recoverIfTargetPrimaryUnreachable(err)
	}
	if !notHosted && destStatus.LocalEpoch > row.OwnershipEpoch {
		return false, fmt.Errorf("%w: published target group %d epoch %d ahead of CP epoch %d",
			ErrPartFutureEpoch, m.TargetGroupID, destStatus.LocalEpoch, row.OwnershipEpoch)
	}

	if !notHosted && destStatus.Active && !destStatus.Reclaimed && destStatus.LocalEpoch == row.OwnershipEpoch {
		if destStatus.DurableSeq < expectedSeq {
			return false, fmt.Errorf("%w: activated target durable seq %d < durable CP frozen_at_seq %d",
				ErrPartSeqGap, destStatus.DurableSeq, expectedSeq)
		}
		if _, err := o.propose(ctx, raftTerm, Command{
			Type:                   CmdPartitionAckActivated,
			PartitionID:            row.PartitionID,
			ExpectedOwnershipEpoch: row.OwnershipEpoch,
			GroupID:                m.TargetGroupID,
		}); err != nil {
			return false, err
		}
		if o.isGroupAlive(tbl, m.SrcGroupID) {
			o.closeSnapshotSessionBestEffort(ctx, m.SrcGroupID, row.PartitionID, prevEpoch, 0)
		}
		return false, nil
	}

	// If an alive, non-activated published target lost its copy or holds a
	// stale/mismatched snapshot or seq != FrozenAtSeq, treat it as lost for this
	// partition and roll back cleanly via RecoverDeadDest instead of wedging.
	invalidCopy := notHosted ||
		destStatus.Reclaimed ||
		!destStatus.SnapInstalled ||
		destStatus.SnapEpoch != prevEpoch ||
		destStatus.DurableSeq != expectedSeq
	if invalidCopy {
		return o.proposeRecoverDeadDest(ctx, raftTerm, tbl, row)
	}

	actCtx, cancelAct := o.tier0TargetWriteCtx(ctx)
	resp, err := o.transport.ActivatePartition(actCtx, m.TargetGroupID, PartActivateReq{
		GroupID:     m.TargetGroupID,
		PartitionID: row.PartitionID,
		Epoch:       row.OwnershipEpoch,
		ExpectedSeq: expectedSeq,
		TargetGen:   m.TargetGen,
	})
	cancelAct()
	if err != nil {
		if !o.confirmTargetPrimaryUnavailableOnWriteErr(ctx, m.TargetGroupID, row.PartitionID, err) {
			return false, err
		}
		return recoverIfTargetPrimaryUnreachable(err)
	}
	if rerr := resp.Err.Err(); rerr != nil {
		if !o.confirmTargetPrimaryUnavailableOnWriteErr(ctx, m.TargetGroupID, row.PartitionID, rerr) {
			return false, rerr
		}
		return recoverIfTargetPrimaryUnreachable(rerr)
	}
	if !resp.Activated {
		return false, nil
	}

	// Commit CmdPartitionAckActivated immediately (unless Target already
	// committed it inside ActivatePartition) so Target can observe
	// OwnerActivated == true without waiting an extra controller tick.
	if latestRow, ok := o.coord.Table().Partition(row.PartitionID); ok &&
		latestRow.OwnershipEpoch == row.OwnershipEpoch &&
		latestRow.OwnerGroupID == m.TargetGroupID &&
		latestRow.OwnerActivated {
		if o.isGroupAlive(tbl, m.SrcGroupID) {
			o.closeSnapshotSessionBestEffort(ctx, m.SrcGroupID, row.PartitionID, prevEpoch, 0)
		}
		return false, nil
	}
	if _, err := o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionAckActivated,
		PartitionID:            row.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		GroupID:                m.TargetGroupID,
	}); err != nil {
		return false, err
	}
	if o.isGroupAlive(tbl, m.SrcGroupID) {
		o.closeSnapshotSessionBestEffort(ctx, m.SrcGroupID, row.PartitionID, prevEpoch, 0)
	}
	return false, nil
}

func (o *PartitionMoveOrchestrator) proposeRecoverDeadDest(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if !o.isGroupAlive(tbl, m.SrcGroupID) {
		return false, fmt.Errorf("%w: published target %d unusable and source %d unavailable for rollback",
			ErrPeerUnavailable, m.TargetGroupID, m.SrcGroupID)
	}
	if _, err := o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionRecoverDeadDest,
		PartitionID:            row.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
	}); err != nil {
		return false, err
	}
	return false, nil
}

// stepActivatedReclaim executes Step 7 (SafeReclaim): reclaims former Src ONLY
// after OwnerActivated == true, then commits CmdPartitionCompleteMigration.
// If former Src is dead, completes Step 7 cleanly so a permanently dead source
// never blocks future moves (if Src ever heals and is targeted later,
// reclaimStaleTarget cleans it up safely before snapshot install).
func (o *PartitionMoveOrchestrator) stepActivatedReclaim(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if !o.isGroupAlive(tbl, m.SrcGroupID) {
		if _, err := o.propose(ctx, raftTerm, Command{
			Type:                   CmdPartitionCompleteMigration,
			PartitionID:            row.PartitionID,
			ExpectedOwnershipEpoch: row.OwnershipEpoch,
		}); err != nil {
			return false, err
		}
		return true, nil
	}

	srcStatus, notHosted, err := o.queryStatusAllowAbsent(ctx, m.SrcGroupID, row.PartitionID)
	if err != nil {
		return false, err
	}
	if notHosted || srcStatus.Reclaimed {
		if _, err := o.propose(ctx, raftTerm, Command{
			Type:                   CmdPartitionCompleteMigration,
			PartitionID:            row.PartitionID,
			ExpectedOwnershipEpoch: row.OwnershipEpoch,
		}); err != nil {
			return false, err
		}
		return true, nil
	}

	resp, err := o.transport.ReclaimPartition(ctx, m.SrcGroupID, PartReclaimReq{
		GroupID:            m.SrcGroupID,
		PartitionID:        row.PartitionID,
		ReclaimBelowEpoch:  row.OwnershipEpoch,
		TargetGen:          m.TargetGen,
		ExpectedLocalEpoch: srcStatus.LocalEpoch,
		ExpectedSnapEpoch:  srcStatus.SnapEpoch,
	})
	if err != nil {
		return false, err
	}
	if rerr := resp.Err.Err(); rerr != nil && !errors.Is(rerr, ErrPartReclaimed) && !errors.Is(rerr, ErrPartNotFound) {
		return false, rerr
	}
	return false, nil
}

// stepPreFreeze executes Steps 1b (snapshot install), 2 (committed tail
// catch-up), and 3a (durable CmdPartitionMarkFreezeSent) — or CancelPreFreeze
// if Target died before FreezeSent was committed.
func (o *PartitionMoveOrchestrator) stepPreFreeze(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if !o.isGroupAlive(tbl, m.TargetGroupID) {
		if o.isGroupAlive(tbl, m.SrcGroupID) {
			o.closeSnapshotSessionBestEffort(ctx, m.SrcGroupID, row.PartitionID, row.OwnershipEpoch, 0)
		}
		if _, err := o.propose(ctx, raftTerm, Command{
			Type:                   CmdPartitionCancelPreFreeze,
			PartitionID:            row.PartitionID,
			ExpectedOwnershipEpoch: row.OwnershipEpoch,
			ExpectedTargetGroupID:  m.TargetGroupID,
			ExpectedTargetGen:      m.TargetGen,
		}); err != nil {
			return false, err
		}
		return true, nil
	}
	if !o.isGroupAlive(tbl, m.SrcGroupID) {
		return false, fmt.Errorf("%w: source group %d unavailable", ErrPeerUnavailable, m.SrcGroupID)
	}

	destStatus, notHosted, err := o.queryStatusAllowAbsent(ctx, m.TargetGroupID, row.PartitionID)
	if err != nil {
		return false, err
	}
	if !notHosted && !destStatus.Reclaimed && (destStatus.Active || destStatus.Frozen) {
		if err := o.reclaimStaleTarget(ctx, row, destStatus); err != nil {
			return false, err
		}
		return false, nil
	}
	if targetNeedsSnapshot(destStatus, notHosted, row.OwnershipEpoch) {
		if err := o.transferSnapshotWithTable(ctx, tbl, m.SrcGroupID, m.TargetGroupID, row.PartitionID, row.OwnershipEpoch, m.TargetGen); err != nil {
			if errors.Is(err, errSnapSliceYield) {
				return false, nil
			}
			return false, err
		}
		return false, nil
	}

	// Step 2: Fetch and install strictly committed tail batches after destStatus.DurableSeq.
	maxGap := o.maxFreezeTailGap()
	if o.cfg.FreezeOnlyWhenZeroLag {
		// Preserve exact single-round strict zero-lag semantics for deterministic
		// unit and everystate conformance tests.
		fetchResp, err := o.transport.FetchTail(ctx, m.SrcGroupID, PartTailFetchReq{
			GroupID:        m.SrcGroupID,
			PartitionID:    row.PartitionID,
			OwnershipEpoch: row.OwnershipEpoch,
			AfterSeq:       destStatus.DurableSeq,
			MaxBytes:       o.cfg.TailFetchBytes,
		})
		if err != nil {
			return false, err
		}
		if rerr := fetchResp.Err.Err(); rerr != nil {
			// If source compacted its WAL past destStatus.DurableSeq (e.g. after a
			// same-epoch CancelPreFreeze retry), fall back to a fresh snapshot
			// instead of wedging the migration.
			if errors.Is(rerr, ErrNeedCatchup) {
				if err := o.transferSnapshotWithTable(ctx, tbl, m.SrcGroupID, m.TargetGroupID, row.PartitionID, row.OwnershipEpoch, m.TargetGen); err != nil {
					if errors.Is(err, errSnapSliceYield) {
						return false, nil
					}
					return false, err
				}
				return false, nil
			}
			return false, rerr
		}
		if fetchResp.CommittedSeq < destStatus.DurableSeq {
			return false, fmt.Errorf("%w: target durable seq %d exceeds source committed seq %d",
				ErrPartSeqGap, destStatus.DurableSeq, fetchResp.CommittedSeq)
		}

		lagBefore := uint64(fetchResp.CommittedSeq - destStatus.DurableSeq)
		durableSeq := destStatus.DurableSeq
		if len(fetchResp.Batches) > 0 {
			lastSeq, err := validateTailBatches(durableSeq, fetchResp.CommittedSeq, fetchResp.Batches)
			if err != nil {
				return false, err
			}
			instResp, err := o.transport.InstallTail(ctx, m.TargetGroupID, PartTailInstallReq{
				GroupID:       m.TargetGroupID,
				PartitionID:   row.PartitionID,
				ExpectedEpoch: row.OwnershipEpoch,
				Batches:       fetchResp.Batches,
				TargetGen:     m.TargetGen,
			})
			if err != nil {
				return false, err
			}
			if rerr := instResp.Err.Err(); rerr != nil {
				return false, rerr
			}
			if instResp.DurableSeq < lastSeq || instResp.DurableSeq > fetchResp.CommittedSeq {
				return false, fmt.Errorf("%w: target tail install returned durable seq %d (expected [%d, %d])",
					ErrPartSeqGap, instResp.DurableSeq, lastSeq, fetchResp.CommittedSeq)
			}
			durableSeq = instResp.DurableSeq
		}

		remainingLag := uint64(fetchResp.CommittedSeq - durableSeq)
		if len(fetchResp.Batches) == 0 && remainingLag > maxGap {
			return false, fmt.Errorf("%w: source committed seq %d exceeds target durable seq %d with empty tail fetch",
				ErrPartSeqGap, fetchResp.CommittedSeq, durableSeq)
		}
		if lagBefore > maxGap || remainingLag > maxGap {
			// Still catching up tail; yield for another Step 2 round.
			return false, nil
		}
	} else {
		// Run a bounded tight catchup loop without yielding Controller.StepInterval
		// between rounds so hot partitions converge and never livelock Step 2.
		curDurableSeq := destStatus.DurableSeq
		var (
			prevRemainingLag uint64
			stalledRounds    int
			readyToFreeze    bool
		)
		for round := 0; round < defaultMaxPreFreezeCatchupRounds; round++ {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			fetchResp, err := o.transport.FetchTail(ctx, m.SrcGroupID, PartTailFetchReq{
				GroupID:        m.SrcGroupID,
				PartitionID:    row.PartitionID,
				OwnershipEpoch: row.OwnershipEpoch,
				AfterSeq:       curDurableSeq,
				MaxBytes:       o.cfg.TailFetchBytes,
			})
			if err != nil {
				return false, err
			}
			if rerr := fetchResp.Err.Err(); rerr != nil {
				// If source compacted its WAL past curDurableSeq (e.g. after a
				// same-epoch CancelPreFreeze retry), fall back to a fresh snapshot
				// instead of wedging the migration.
				if errors.Is(rerr, ErrNeedCatchup) {
					if err := o.transferSnapshotWithTable(ctx, tbl, m.SrcGroupID, m.TargetGroupID, row.PartitionID, row.OwnershipEpoch, m.TargetGen); err != nil {
						if errors.Is(err, errSnapSliceYield) {
							return false, nil
						}
						return false, err
					}
					return false, nil
				}
				return false, rerr
			}
			if fetchResp.CommittedSeq < curDurableSeq {
				return false, fmt.Errorf("%w: target durable seq %d exceeds source committed seq %d",
					ErrPartSeqGap, curDurableSeq, fetchResp.CommittedSeq)
			}

			if len(fetchResp.Batches) > 0 {
				lastSeq, err := validateTailBatches(curDurableSeq, fetchResp.CommittedSeq, fetchResp.Batches)
				if err != nil {
					return false, err
				}
				instResp, err := o.transport.InstallTail(ctx, m.TargetGroupID, PartTailInstallReq{
					GroupID:       m.TargetGroupID,
					PartitionID:   row.PartitionID,
					ExpectedEpoch: row.OwnershipEpoch,
					Batches:       fetchResp.Batches,
					TargetGen:     m.TargetGen,
				})
				if err != nil {
					return false, err
				}
				if rerr := instResp.Err.Err(); rerr != nil {
					return false, rerr
				}
				if instResp.DurableSeq < lastSeq || instResp.DurableSeq > fetchResp.CommittedSeq {
					return false, fmt.Errorf("%w: target tail install returned durable seq %d (expected [%d, %d])",
						ErrPartSeqGap, instResp.DurableSeq, lastSeq, fetchResp.CommittedSeq)
				}
				curDurableSeq = instResp.DurableSeq
			}

			remainingLag := uint64(fetchResp.CommittedSeq - curDurableSeq)
			if len(fetchResp.Batches) == 0 && remainingLag > maxGap {
				return false, fmt.Errorf("%w: source committed seq %d exceeds target durable seq %d with empty tail fetch",
					ErrPartSeqGap, fetchResp.CommittedSeq, curDurableSeq)
			}
			if remainingLag <= maxGap {
				readyToFreeze = true
				break
			}
			if round > 0 {
				if remainingLag >= prevRemainingLag {
					stalledRounds++
				} else {
					stalledRounds = 0
				}
			}
			prevRemainingLag = remainingLag
			if stalledRounds >= preFreezeStallThreshold && remainingLag <= defaultMaxPreFreezeForceFreezeLag {
				readyToFreeze = true
				break
			}
		}
		if !readyToFreeze {
			// Still actively shrinking (or above force-freeze lag cap); yield
			// for controller fairness and continue draining on the next tick.
			return false, nil
		}
	}

	// Step 3a: Durably commit FreezeSent in CP BEFORE ever calling FreezePartition.
	if _, err := o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionMarkFreezeSent,
		PartitionID:            row.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		ExpectedTargetGroupID:  m.TargetGroupID,
		ExpectedTargetGen:      m.TargetGen,
	}); err != nil {
		return false, err
	}
	return false, nil
}

// stepPostFreeze executes Steps 3b-3d (durable freeze on Src), post-freeze
// target death recovery (Retarget or epoch-bumped AbortMigration), Step 4a
// (retarget snapshot + frozen tail through F), Step 4b (VerifyDestDurable),
// and Step 5 (CmdPartitionPublishOwner).
func (o *PartitionMoveOrchestrator) stepPostFreeze(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if !o.isGroupAlive(tbl, m.SrcGroupID) {
		return false, fmt.Errorf("%w: source group %d unavailable", ErrPeerUnavailable, m.SrcGroupID)
	}

	// Steps 3b-3d: Always ensure Src is durably frozen at row.OwnershipEpoch
	// before Retarget, AbortMigration, or frozen tail verification.
	srcStatus, err := o.queryStatus(ctx, m.SrcGroupID, row.PartitionID)
	if err != nil {
		return false, err
	}
	if !(srcStatus.Frozen && srcStatus.LocalEpoch == row.OwnershipEpoch) {
		if srcStatus.LocalEpoch > row.OwnershipEpoch {
			return false, fmt.Errorf("%w: source epoch %d ahead of CP epoch %d",
				ErrPartFutureEpoch, srcStatus.LocalEpoch, row.OwnershipEpoch)
		}
		freezeResp, err := o.transport.FreezePartition(ctx, m.SrcGroupID, PartFreezeReq{
			GroupID:       m.SrcGroupID,
			PartitionID:   row.PartitionID,
			ExpectedEpoch: row.OwnershipEpoch,
		})
		if err != nil {
			return false, err
		}
		if rerr := freezeResp.Err.Err(); rerr != nil {
			return false, rerr
		}
		// Never treat an uncommitted freeze as durable (ClusterPartitionMove.tla).
		// Yield in both cases so crash recovery after freeze commit is cleanly separated.
		return false, nil
	}

	frozenAtSeq := srcStatus.FrozenAtSeq

	// Target died after FreezeSent: by default (AllowFrozenRetarget == false),
	// prefer AbortMigration (abort + unfreeze + fresh restart) so the partition
	// is not held frozen across a cold snapshot copy, unless a replacement group
	// already holds a warm snapshot at row.OwnershipEpoch.
	if !o.isGroupAlive(tbl, m.TargetGroupID) {
		return o.recoverPostFreezeTargetUnavailable(ctx, raftTerm, tbl, row)
	}

	// Step 4a: Ensure Target has snapshot installed (required after Retarget
	// to a fresh group) and all frozen tail batches through frozenAtSeq.
	destCtx, cancelDest := o.tier0TargetCtx(ctx)
	destStatus, notHosted, err := o.queryStatusAllowAbsent(destCtx, m.TargetGroupID, row.PartitionID)
	cancelDest()
	if err != nil {
		if isTargetPrimaryUnavailableErr(err, ctx) {
			o.log().Warn("controller: post-freeze target primary unreachable; aborting or retargeting promptly",
				"partition_id", row.PartitionID,
				"target_group_id", m.TargetGroupID,
				"src_group_id", m.SrcGroupID,
				"epoch", row.OwnershipEpoch,
				"err", err,
			)
			return o.recoverPostFreezeTargetUnavailable(ctx, raftTerm, tbl, row)
		}
		return false, err
	}
	if !notHosted && !destStatus.Reclaimed && (destStatus.Active || destStatus.Frozen) {
		if err := o.reclaimStaleTarget(ctx, row, destStatus); err != nil {
			return false, err
		}
		return false, nil
	}
	if targetNeedsSnapshot(destStatus, notHosted, row.OwnershipEpoch) {
		if err := o.transferSnapshotWithTable(ctx, tbl, m.SrcGroupID, m.TargetGroupID, row.PartitionID, row.OwnershipEpoch, m.TargetGen); err != nil {
			if errors.Is(err, errSnapSliceYield) {
				return false, nil
			}
			return false, err
		}
		return false, nil
	}
	if destStatus.DurableSeq > frozenAtSeq {
		return false, fmt.Errorf("%w: target durable seq %d exceeds frozen seq %d",
			ErrPartSeqGap, destStatus.DurableSeq, frozenAtSeq)
	}
	if destStatus.DurableSeq < frozenAtSeq {
		fetchResp, err := o.transport.FetchTail(ctx, m.SrcGroupID, PartTailFetchReq{
			GroupID:        m.SrcGroupID,
			PartitionID:    row.PartitionID,
			OwnershipEpoch: row.OwnershipEpoch,
			AfterSeq:       destStatus.DurableSeq,
			MaxBytes:       o.cfg.TailFetchBytes,
		})
		if err != nil {
			return false, err
		}
		if rerr := fetchResp.Err.Err(); rerr != nil {
			if errors.Is(rerr, ErrNeedCatchup) {
				if err := o.transferSnapshotWithTable(ctx, tbl, m.SrcGroupID, m.TargetGroupID, row.PartitionID, row.OwnershipEpoch, m.TargetGen); err != nil {
					if errors.Is(err, errSnapSliceYield) {
						return false, nil
					}
					return false, err
				}
				return false, nil
			}
			return false, rerr
		}
		if !fetchResp.Frozen || fetchResp.FrozenAtSeq != frozenAtSeq {
			return false, fmt.Errorf("%w: source freeze watermark mismatch (frozen=%v seq=%d, expected=%d)",
				ErrPartSeqGap, fetchResp.Frozen, fetchResp.FrozenAtSeq, frozenAtSeq)
		}
		if len(fetchResp.Batches) == 0 {
			return false, fmt.Errorf("%w: empty frozen tail fetch after seq %d (frozen at %d)",
				ErrPartSeqGap, destStatus.DurableSeq, frozenAtSeq)
		}
		lastSeq, err := validateTailBatches(destStatus.DurableSeq, frozenAtSeq, fetchResp.Batches)
		if err != nil {
			return false, err
		}
		tailCtx, cancelTail := o.tier0TargetWriteCtx(ctx)
		instResp, err := o.transport.InstallTail(tailCtx, m.TargetGroupID, PartTailInstallReq{
			GroupID:       m.TargetGroupID,
			PartitionID:   row.PartitionID,
			ExpectedEpoch: row.OwnershipEpoch,
			Batches:       fetchResp.Batches,
			TargetGen:     m.TargetGen,
		})
		cancelTail()
		if err != nil {
			if o.confirmTargetPrimaryUnavailableOnWriteErr(ctx, m.TargetGroupID, row.PartitionID, err) {
				o.log().Warn("controller: post-freeze target primary unreachable during frozen tail install; aborting or retargeting promptly",
					"partition_id", row.PartitionID,
					"target_group_id", m.TargetGroupID,
					"src_group_id", m.SrcGroupID,
					"epoch", row.OwnershipEpoch,
					"err", err,
				)
				return o.recoverPostFreezeTargetUnavailable(ctx, raftTerm, tbl, row)
			}
			return false, err
		}
		if rerr := instResp.Err.Err(); rerr != nil {
			if o.confirmTargetPrimaryUnavailableOnWriteErr(ctx, m.TargetGroupID, row.PartitionID, rerr) {
				o.log().Warn("controller: post-freeze target primary unavailable during frozen tail install; aborting or retargeting promptly",
					"partition_id", row.PartitionID,
					"target_group_id", m.TargetGroupID,
					"src_group_id", m.SrcGroupID,
					"epoch", row.OwnershipEpoch,
					"err", rerr,
				)
				return o.recoverPostFreezeTargetUnavailable(ctx, raftTerm, tbl, row)
			}
			return false, rerr
		}
		if instResp.DurableSeq < lastSeq || instResp.DurableSeq > frozenAtSeq {
			return false, fmt.Errorf("%w: target frozen tail install returned durable seq %d (expected [%d, %d])",
				ErrPartSeqGap, instResp.DurableSeq, lastSeq, frozenAtSeq)
		}
		return false, nil
	}

	// Step 4b (VerifyDestDurable) satisfied: Src is durably frozen at
	// frozenAtSeq, Target has SnapInstalled and DurableSeq == frozenAtSeq.
	// Step 5: Atomically publish new owner in CP with Epoch + Target + TargetGen
	// CAS and durable FrozenAtSeq.
	if _, err := o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionPublishOwner,
		PartitionID:            row.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		ExpectedTargetGroupID:  m.TargetGroupID,
		ExpectedTargetGen:      m.TargetGen,
		FrozenAtSeq:            frozenAtSeq,
	}); err != nil {
		return false, err
	}
	return false, nil
}

func (o *PartitionMoveOrchestrator) recoverPostFreezeTargetUnavailable(
	ctx context.Context,
	raftTerm uint64,
	tbl *Table,
	row PartitionRow,
) (bool, error) {
	m := row.Migration
	if o.health != nil {
		if nextTarget, ok := o.health.PickRetargetGroup(tbl, row); ok &&
			nextTarget != 0 &&
			nextTarget != m.SrcGroupID &&
			nextTarget != m.TargetGroupID &&
			o.isGroupAlive(tbl, nextTarget) {
			shouldRetarget := o.cfg.AllowFrozenRetarget
			if !shouldRetarget {
				candCtx, cancelCand := o.tier0TargetCtx(ctx)
				candStatus, notHosted, qerr := o.queryStatusAllowAbsent(candCtx, nextTarget, row.PartitionID)
				cancelCand()
				if qerr == nil && !notHosted && !candStatus.Active && !candStatus.Frozen &&
					!targetNeedsSnapshot(candStatus, notHosted, row.OwnershipEpoch) {
					shouldRetarget = true
				}
			}
			if shouldRetarget {
				if _, err := o.propose(ctx, raftTerm, Command{
					Type:                   CmdPartitionRetarget,
					PartitionID:            row.PartitionID,
					ExpectedOwnershipEpoch: row.OwnershipEpoch,
					ExpectedTargetGroupID:  m.TargetGroupID,
					ExpectedTargetGen:      m.TargetGen,
					NewTargetGroupID:       nextTarget,
				}); err != nil {
					return false, err
				}
				return false, nil
			}
		}
	}
	if _, err := o.propose(ctx, raftTerm, Command{
		Type:                   CmdPartitionAbortMigration,
		PartitionID:            row.PartitionID,
		ExpectedOwnershipEpoch: row.OwnershipEpoch,
		ExpectedTargetGroupID:  m.TargetGroupID,
		ExpectedTargetGen:      m.TargetGen,
	}); err != nil {
		return false, err
	}
	return false, nil
}

func (o *PartitionMoveOrchestrator) queryStatus(
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
) (PartStatusResp, error) {
	resp, err := o.transport.PartitionStatus(ctx, groupID, PartStatusReq{
		GroupID:     groupID,
		PartitionID: partID,
	})
	if err != nil {
		return PartStatusResp{}, err
	}
	if rerr := resp.Err.Err(); rerr != nil {
		return PartStatusResp{}, rerr
	}
	return resp, nil
}

func (o *PartitionMoveOrchestrator) queryStatusAllowAbsent(
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
) (resp PartStatusResp, notHosted bool, err error) {
	resp, err = o.transport.PartitionStatus(ctx, groupID, PartStatusReq{
		GroupID:     groupID,
		PartitionID: partID,
	})
	if err != nil {
		return PartStatusResp{}, false, err
	}
	if rerr := resp.Err.Err(); rerr != nil {
		if errors.Is(rerr, ErrPartNotFound) || errors.Is(rerr, ErrPartReclaimed) {
			return PartStatusResp{}, true, nil
		}
		return PartStatusResp{}, false, rerr
	}
	return resp, false, nil
}

// reclaimStaleTarget cleans up a non-owner staging target that still reports
// Active or Frozen from a strictly older epoch (e.g. a healed destination that
// was activated at epoch E, died before CmdPartitionAckActivated, and was rolled
// back via RecoverDeadDest to Src at epoch E+1). SafeReclaim is preserved
// because OwnerGroupID == SrcGroupID, OwnerActivated == true, TargetGroupID !=
// OwnerGroupID, and ReclaimBelowEpoch fences strictly on < row.OwnershipEpoch.
func (o *PartitionMoveOrchestrator) reclaimStaleTarget(
	ctx context.Context,
	row PartitionRow,
	destStatus PartStatusResp,
) error {
	m := row.Migration
	if !destStatus.LocalEpoch.Valid() || destStatus.LocalEpoch >= row.OwnershipEpoch {
		return fmt.Errorf("%w: staging target group %d for partition %d is unexpectedly active=%v frozen=%v at epoch %d (cp epoch %d)",
			ErrPartStaleEpoch, m.TargetGroupID, row.PartitionID, destStatus.Active, destStatus.Frozen, destStatus.LocalEpoch, row.OwnershipEpoch)
	}
	if !row.OwnerActivated || row.OwnerGroupID != m.SrcGroupID || m.TargetGroupID == row.OwnerGroupID {
		return fmt.Errorf("%w: cannot reclaim target group %d while owner=%d activated=%v",
			ErrPartStaleEpoch, m.TargetGroupID, row.OwnerGroupID, row.OwnerActivated)
	}
	resp, err := o.transport.ReclaimPartition(ctx, m.TargetGroupID, PartReclaimReq{
		GroupID:            m.TargetGroupID,
		PartitionID:        row.PartitionID,
		ReclaimBelowEpoch:  row.OwnershipEpoch,
		TargetGen:          m.TargetGen,
		ExpectedLocalEpoch: destStatus.LocalEpoch,
		ExpectedSnapEpoch:  destStatus.SnapEpoch,
	})
	if err != nil {
		return err
	}
	if rerr := resp.Err.Err(); rerr != nil && !errors.Is(rerr, ErrPartReclaimed) && !errors.Is(rerr, ErrPartNotFound) {
		return rerr
	}
	return nil
}

func targetNeedsSnapshot(destStatus PartStatusResp, notHosted bool, epoch partition.OwnershipEpoch) bool {
	if notHosted || !destStatus.SnapInstalled || destStatus.Reclaimed {
		return true
	}
	return destStatus.SnapEpoch != epoch
}

func isStaleSnapResumeErr(err error) bool {
	return errors.Is(err, ErrCatchupAborted) ||
		errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, ErrPartNotFound) ||
		errors.Is(err, ErrPartitionNotFound)
}

// transferSnapshot streams logical snapshot chunks from srcGroupID and installs
// them onto targetGroupID until Final is durably committed at SnapSeq.
func (o *PartitionMoveOrchestrator) transferSnapshot(
	ctx context.Context,
	srcGroupID, targetGroupID uint32,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	targetGen uint64,
) error {
	return o.transferSnapshotWithTable(ctx, nil, srcGroupID, targetGroupID, partID, epoch, targetGen)
}

func (o *PartitionMoveOrchestrator) closeSnapshotSessionBestEffort(
	ctx context.Context,
	srcGroupID uint32,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	snapID uint64,
) {
	if ctx.Err() != nil {
		return
	}
	_, _ = o.transport.ReadSnapshotChunk(ctx, srcGroupID, PartSnapReadReq{
		GroupID:        srcGroupID,
		PartitionID:    partID,
		OwnershipEpoch: epoch,
		SnapID:         snapID,
		CloseOnly:      true,
	})
}

func (o *PartitionMoveOrchestrator) transferSnapshotWithTable(
	ctx context.Context,
	tbl *Table,
	srcGroupID, targetGroupID uint32,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	targetGen uint64,
) error {
	cache := o.cfg.SnapResumeCache
	resumeKey := partSnapResumeKey{
		partID:    partID,
		epoch:     epoch,
		targetGen: targetGen,
	}
	srcTopo := groupTopologyFingerprint(tbl, srcGroupID)
	targetTopo := groupTopologyFingerprint(tbl, targetGroupID)

	var (
		snapID       uint64
		snapSeq      partition.PartitionSeq
		cursor       []byte
		chunkIdx     uint64
		started      bool
		retriedFresh bool
		yielded      bool
		chunksInStep int
		sliceStart   = time.Now()
	)
	defer func() {
		if !yielded && snapID != 0 {
			o.closeSnapshotSessionBestEffort(ctx, srcGroupID, partID, epoch, snapID)
		}
	}()
	if cache != nil {
		if ent, ok := cache.get(resumeKey, srcGroupID, targetGroupID, srcTopo, targetTopo); ok {
			snapID = ent.snapID
			snapSeq = ent.snapSeq
			cursor = ent.cursor
			chunkIdx = ent.nextChunkIndex
			started = true
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		readResp, err := o.transport.ReadSnapshotChunk(ctx, srcGroupID, PartSnapReadReq{
			GroupID:        srcGroupID,
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			SnapID:         snapID,
			Cursor:         cursor,
			MaxBytes:       o.cfg.SnapChunkBytes,
		})
		if err != nil {
			if ctx.Err() == nil && cache != nil {
				cache.delete(resumeKey)
			}
			return err
		}
		if rerr := readResp.Err.Err(); rerr != nil {
			if cache != nil && snapID != 0 && !retriedFresh && isStaleSnapResumeErr(rerr) {
				cache.delete(resumeKey)
				snapID = 0
				snapSeq = 0
				cursor = nil
				chunkIdx = 0
				started = false
				retriedFresh = true
				continue
			}
			if cache != nil {
				cache.delete(resumeKey)
			}
			return rerr
		}
		if readResp.OwnershipEpoch != epoch {
			if cache != nil {
				cache.delete(resumeKey)
			}
			if readResp.OwnershipEpoch < epoch {
				return fmt.Errorf("%w: snapshot read epoch %d < expected %d", ErrPartStaleEpoch, readResp.OwnershipEpoch, epoch)
			}
			return fmt.Errorf("%w: snapshot read epoch %d > expected %d", ErrPartFutureEpoch, readResp.OwnershipEpoch, epoch)
		}
		if !readResp.Done {
			if readResp.SnapID == 0 {
				if cache != nil {
					cache.delete(resumeKey)
				}
				return fmt.Errorf("%w: multi-chunk snapshot read returned zero snap_id", ErrInvalidMessage)
			}
			if len(readResp.NextCursor) == 0 || bytes.Equal(cursor, readResp.NextCursor) {
				if cache != nil {
					cache.delete(resumeKey)
				}
				return fmt.Errorf("%w: snapshot read made no progress (cursor empty or unchanged)", ErrCatchupStalled)
			}
		}
		if !started {
			snapID = readResp.SnapID
			snapSeq = readResp.SnapSeq
			started = true
		} else if readResp.SnapID != snapID || readResp.SnapSeq != snapSeq {
			if cache != nil {
				cache.delete(resumeKey)
			}
			return fmt.Errorf("%w: snapshot stream changed mid-transfer (snap_id %d->%d, snap_seq %d->%d)",
				ErrPartSeqGap, snapID, readResp.SnapID, snapSeq, readResp.SnapSeq)
		}

		instResp, err := o.transport.InstallSnapshotChunk(ctx, targetGroupID, PartSnapInstallReq{
			GroupID:       targetGroupID,
			PartitionID:   partID,
			ExpectedEpoch: epoch,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			Entries:       readResp.Entries,
			Final:         readResp.Done,
			TargetGen:     targetGen,
			ChunkIndex:    chunkIdx,
		})
		if err != nil {
			if cache != nil {
				cache.delete(resumeKey)
			}
			return err
		}
		if rerr := instResp.Err.Err(); rerr != nil {
			if cache != nil && chunkIdx > 0 && !retriedFresh && errors.Is(rerr, ErrCatchupAborted) {
				// Target (or a follower) evicted its volatile staging buffer while
				// we were resuming a cached cursor: release the source session,
				// evict cache, and restart cleanly from SnapID == 0, ChunkIndex == 0.
				if snapID != 0 {
					o.closeSnapshotSessionBestEffort(ctx, srcGroupID, partID, epoch, snapID)
				}
				cache.delete(resumeKey)
				snapID = 0
				snapSeq = 0
				cursor = nil
				chunkIdx = 0
				started = false
				retriedFresh = true
				continue
			}
			if cache != nil {
				cache.delete(resumeKey)
			}
			return rerr
		}

		chunkIdx++
		if readResp.Done {
			if !instResp.SnapInstalled || instResp.DurableSeq != snapSeq {
				if cache != nil {
					cache.delete(resumeKey)
				}
				return fmt.Errorf("%w: final snapshot chunk acked SnapInstalled=%v DurableSeq=%d (expected true, %d)",
					ErrPartSeqGap, instResp.SnapInstalled, instResp.DurableSeq, snapSeq)
			}
			if cache != nil {
				cache.delete(resumeKey)
			}
			if snapID != 0 {
				o.closeSnapshotSessionBestEffort(ctx, srcGroupID, partID, epoch, snapID)
				snapID = 0
			}
			return nil
		}
		cursor = readResp.NextCursor
		chunksInStep++
		if cache != nil {
			cache.put(resumeKey, partSnapResumeEntry{
				srcGroupID:     srcGroupID,
				targetGroupID:  targetGroupID,
				srcTopo:        srcTopo,
				targetTopo:     targetTopo,
				snapID:         snapID,
				snapSeq:        snapSeq,
				cursor:         cursor,
				nextChunkIndex: chunkIdx,
			})
			if (o.cfg.MaxSnapChunksPerStep > 0 && chunksInStep >= o.cfg.MaxSnapChunksPerStep) ||
				(o.cfg.SnapSliceDuration > 0 && time.Since(sliceStart) >= o.cfg.SnapSliceDuration) {
				yielded = true
				return errSnapSliceYield
			}
		}
	}
}

// validateTailBatches verifies that batches form a strictly contiguous
// non-overflowing sequence starting at afterSeq+1 and not exceeding maxSeq.
func validateTailBatches(
	afterSeq partition.PartitionSeq,
	maxSeq partition.PartitionSeq,
	batches []PartTailBatch,
) (partition.PartitionSeq, error) {
	prev := afterSeq
	for i, b := range batches {
		if err := partition.ValidateContiguousNextSeq(prev, b.FirstSeq); err != nil {
			return 0, fmt.Errorf("%w: batch[%d] first_seq %d after %d (%v)", ErrPartSeqGap, i, b.FirstSeq, prev, err)
		}
		lastSeq, err := b.LastSeq()
		if err != nil {
			return 0, fmt.Errorf("%w: batch[%d] invalid range (%v)", ErrPartSeqGap, i, err)
		}
		if lastSeq > maxSeq {
			return 0, fmt.Errorf("%w: batch[%d] last_seq %d exceeds source watermark %d", ErrPartSeqGap, i, lastSeq, maxSeq)
		}
		prev = lastSeq
	}
	return prev, nil
}
