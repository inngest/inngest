package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func init() {
	shard.RegisterErrorClassifier(classifyRunError)
}

// classifyRunError maps Run engine, record, and cold store error sentinels to
// their canonical shard.ErrorClass.
func classifyRunError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}

	// Fatal storage / corruption errors.
	if errors.Is(err, cold.ErrColdHalted) ||
		errors.Is(err, cold.ErrCorruptData) ||
		errors.Is(err, cold.ErrBlockLimitReached) ||
		errors.Is(err, ErrCorruptFrame) ||
		errors.Is(err, ErrInvalidHandle) ||
		errors.Is(err, ErrCorruptFreeChunk) ||
		errors.Is(err, ErrInstallMarkerIndeterminate) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EROFS) {
		return shard.ClassFatalStorage, true
	}

	// Runtime lifecycle / control flow sentinels.
	if errors.Is(err, ErrEngineClosed) ||
		errors.Is(err, ErrIndexClosed) ||
		errors.Is(err, ErrArenaClosed) ||
		errors.Is(err, ErrFenced) ||
		errors.Is(err, ErrMutationOutcomeUnknown) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, ErrSuffixAlreadyApplied) ||
		errors.Is(err, cold.ErrStoreClosed) ||
		errors.Is(err, cold.ErrNoEligibleBlock) {
		return shard.ClassRuntimeControl, true
	}

	// Transient / overload / retryable errors.
	if errors.Is(err, ErrIndexFull) ||
		errors.Is(err, ErrIndexBudgetSoftLimit) ||
		errors.Is(err, ErrOutOfMemory) ||
		errors.Is(err, ErrOverlayFull) ||
		errors.Is(err, cold.ErrInvalidColdLoc) ||
		errors.Is(err, cold.ErrBlockDefragging) ||
		errors.Is(err, cold.ErrDefragAborted) {
		return shard.ClassTransient, true
	}

	// Deterministic caller validation / domain rejections.
	if errors.Is(err, record.ErrNotFound) ||
		errors.Is(err, record.ErrAlreadyExists) ||
		errors.Is(err, record.ErrTombstoned) ||
		errors.Is(err, record.ErrDuplicateItem) ||
		errors.Is(err, record.ErrIdempotentItem) ||
		errors.Is(err, record.ErrLimitExceeded) ||
		errors.Is(err, record.ErrAggregateExceeded) ||
		errors.Is(err, record.ErrSubRecordNotFound) ||
		errors.Is(err, record.ErrMailboxClosed) ||
		errors.Is(err, record.ErrInvalidArg) ||
		errors.Is(err, ErrChunkTooLarge) ||
		errors.Is(err, ErrInvalidSize) ||
		errors.Is(err, ErrColdNotConfigured) ||
		errors.Is(err, cold.ErrStepTooLarge) ||
		errors.Is(err, cold.ErrRunTooLarge) {
		return shard.ClassCallerValidation, true
	}

	return shard.ClassNone, false
}

// mapRunShardErr maps shard.Runtime sentinel errors to their record/engine
// counterparts while preserving the underlying shard sentinel in the unwrap
// chain so callers matching either sentinel succeed.
func mapRunShardErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrMutationOutcomeUnknown) {
		if errors.Is(err, shard.ErrClosed) && !errors.Is(err, ErrEngineClosed) {
			if !errors.Is(err, ErrMutationOutcomeUnknown) {
				return fmt.Errorf("%w: %w: %w", ErrMutationOutcomeUnknown, ErrEngineClosed, err)
			}
			return fmt.Errorf("%w: %w", ErrEngineClosed, err)
		}
		if (errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary)) && !errors.Is(err, ErrFenced) {
			if !errors.Is(err, ErrMutationOutcomeUnknown) {
				return fmt.Errorf("%w: %w: %w", ErrMutationOutcomeUnknown, ErrFenced, err)
			}
			return fmt.Errorf("%w: %w", ErrFenced, err)
		}
		if !errors.Is(err, ErrMutationOutcomeUnknown) {
			return fmt.Errorf("%w: %w", ErrMutationOutcomeUnknown, err)
		}
		return err
	}
	if errors.Is(err, shard.ErrClosed) && !errors.Is(err, ErrEngineClosed) {
		return fmt.Errorf("%w: %w", ErrEngineClosed, err)
	}
	if (errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNotPrimary)) && !errors.Is(err, ErrFenced) {
		return fmt.Errorf("%w: %w", ErrFenced, err)
	}
	if errors.Is(err, shard.ErrSuffixAlreadyApplied) && !errors.Is(err, ErrSuffixAlreadyApplied) {
		return fmt.Errorf("%w: %w", ErrSuffixAlreadyApplied, err)
	}
	if errors.Is(err, shard.ErrNeedsCatchup) && !errors.Is(err, ErrNeedCatchup) {
		return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
	}
	return err
}

// runOpenedSnapshot carries state opened during OpenInstalledSnapshot into
// VerifyCut so ResetFromSnapshot validates the cut strictly before appending
// RecShardReset or removing install.inprogress.
type runOpenedSnapshot struct {
	coldFlushedLSN    map[ulid.ULID]uint64
	coldStats         cold.RecoverStats
	prevRecentDeletes []DeletedTombstoneInfo
	cut               runSnapshotCut
	cutErr            error
	blockFiles        int
	segmentsDigest    uint64
}

// runShardAdapter adapts *Engine to shard.Engine and its optional verification,
// durability, health, and install-completion interfaces.
type runShardAdapter struct {
	eng     *Engine
	staging *runOverlayStaging

	// Populated once by OnWALOpened during shard.OpenRuntime before Recover runs.
	hasWALInit   bool
	walDurInit   uint64
	walMinInit   uint64
	walCkptInit  uint64
	walResetInit uint64
	// cut comes from run.cut, read once by Recover.  a missing or damaged file
	// leaves cut zero, and its SnapLSN 0 never matches a reset anchor.
	cut runSnapshotCut

	hasColdTombs           atomic.Bool
	pendingSnapLSN         atomic.Uint64
	verifiedButUncommitted atomic.Bool

	// ckptMu serializes writes/removals of run.ckpt in coldFS and guards the
	// cached durable checkpoint watermark. Leaf lock only.
	ckptMu               sync.Mutex
	hasPersistedCkpt     bool
	lastPersistedCkptLSN uint64
	lastPersistedCkptSeq partition.PartitionSeq
	recoveredCoveredLSN  uint64
	recoveredCoveredSeq  partition.PartitionSeq
}

// runMarkerShardAdapter wraps *runShardAdapter with shard.InstallMarkerStore
// only when the Engine has a cold FileStore configured.
type runMarkerShardAdapter struct {
	*runShardAdapter
}

var (
	_ shard.Engine                  = (*runShardAdapter)(nil)
	_ shard.SnapshotCutVerifier     = (*runShardAdapter)(nil)
	_ shard.SnapshotInstallAborter  = (*runShardAdapter)(nil)
	_ shard.InstallCompleteHook     = (*runShardAdapter)(nil)
	_ shard.LocalDataChecker        = (*runShardAdapter)(nil)
	_ shard.MaxPersistedLSNProvider = (*runShardAdapter)(nil)
	_ shard.BackgroundErrorChecker  = (*runShardAdapter)(nil)
	_ shard.InstallMarkerStore      = (*runMarkerShardAdapter)(nil)
	_ shard.LocalDataKeeper         = (*runMarkerShardAdapter)(nil)
)

func newRunShardAdapter(eng *Engine) *runShardAdapter {
	a := &runShardAdapter{eng: eng}
	a.staging = newRunOverlayStaging(eng)
	return a
}

func (a *runShardAdapter) asShardEngine() shard.Engine {
	if a.eng.coldFS != nil {
		return &runMarkerShardAdapter{runShardAdapter: a}
	}
	return a
}

func (a *runShardAdapter) Staging() shard.Staging {
	return a.staging
}

func (a *runShardAdapter) ClassifyError(err error) (shard.ErrorClass, bool) {
	return classifyRunError(err)
}

func (a *runShardAdapter) SpillForHeadroom(_ context.Context, _ uint64) error {
	e := a.eng
	if e.cold == nil {
		return nil
	}
	_, err := e.flushForPressureNoDrain()
	return err
}

func (a *runShardAdapter) Checkpoint(_ context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) shard.CheckpointResult {
	e := a.eng
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return shard.CheckpointResult{Err: ErrEngineClosed}
	}
	if e.cold != nil {
		if hErr := e.cold.HaltErr(); hErr != nil {
			return shard.CheckpointResult{Err: hErr}
		}
		if e.hasUnpersistedColdDeletes() {
			if persistCommit != nil && upTo > 0 {
				if _, err := persistCommit(upTo); err != nil {
					return shard.CheckpointResult{Err: err}
				}
			}
			if err := e.flushColdTombstonesUnlocked(true); err != nil {
				return shard.CheckpointResult{Err: err}
			}
		}
	}

	minLSN := e.checkpointLSNWithCapLocked(upTo)
	if pinFloor := e.minSnapPinWALFloor(); pinFloor > 0 && pinFloor < minLSN {
		minLSN = pinFloor
	}
	var covered uint64
	if minLSN > 1 {
		covered = min(minLSN-1, upTo)
	}
	var coveredSeq partition.PartitionSeq
	if covered > 0 {
		coveredSeq = e.AppliedPartSeq()
	}
	if err := a.persistRunCheckpoint(covered, coveredSeq, false); err != nil {
		return shard.CheckpointResult{Err: err}
	}
	return shard.CheckpointResult{CoveredLSN: covered}
}

func (a *runShardAdapter) persistRunCheckpoint(covered uint64, coveredSeq partition.PartitionSeq, force bool) error {
	e := a.eng
	if e.coldFS == nil {
		return nil
	}
	a.ckptMu.Lock()
	defer a.ckptMu.Unlock()

	target := covered
	targetSeq := coveredSeq
	if !force {
		if target < a.recoveredCoveredLSN {
			target = a.recoveredCoveredLSN
		}
		if targetSeq < a.recoveredCoveredSeq {
			targetSeq = a.recoveredCoveredSeq
		}
		if a.hasPersistedCkpt && target <= a.lastPersistedCkptLSN && targetSeq <= a.lastPersistedCkptSeq {
			return nil
		}
	}
	if err := writeRunCheckpoint(e.coldFS, runCheckpoint{
		ShardID:    e.shardID,
		CoveredLSN: target,
		CoveredSeq: targetSeq,
	}); err != nil {
		return err
	}
	a.hasPersistedCkpt = true
	a.lastPersistedCkptLSN = target
	a.lastPersistedCkptSeq = targetSeq
	if force || target > a.recoveredCoveredLSN {
		a.recoveredCoveredLSN = target
	}
	if force || targetSeq > a.recoveredCoveredSeq {
		a.recoveredCoveredSeq = targetSeq
	}
	return nil
}

func (a *runShardAdapter) resetRunCheckpointCache() {
	a.ckptMu.Lock()
	a.hasPersistedCkpt = false
	a.lastPersistedCkptLSN = 0
	a.lastPersistedCkptSeq = 0
	a.recoveredCoveredLSN = 0
	a.recoveredCoveredSeq = 0
	a.ckptMu.Unlock()
}

func (a *runShardAdapter) removeRunCheckpoint() error {
	a.ckptMu.Lock()
	defer a.ckptMu.Unlock()
	a.hasPersistedCkpt = false
	a.lastPersistedCkptLSN = 0
	a.lastPersistedCkptSeq = 0
	a.recoveredCoveredLSN = 0
	a.recoveredCoveredSeq = 0
	return removeRunCheckpoint(a.eng.coldFS)
}

func (a *runShardAdapter) Recover(_ context.Context) (uint64, error) {
	e := a.eng
	a.hasColdTombs.Store(false)

	var (
		coldFlushedLSN map[ulid.ULID]uint64
		hasColdTombs   bool
	)
	a.cut = runSnapshotCut{}
	// a missing or damaged run.cut gives no bound, and cold data above the WAL
	// quarantines the shard.  any other read error fails the open, so a
	// transient disk error does not discard cold data that run.cut covers.
	switch cut, err := readRunSnapshotCut(e.coldFS); {
	case err == nil:
		a.cut = cut
	case errors.Is(err, errRunCutMissing), errors.Is(err, cold.ErrCorruptData):
	default:
		return 0, fmt.Errorf("engine: read %s: %w", runCutFileName, err)
	}

	var (
		hasCkpt bool
		ckpt    runCheckpoint
	)
	if e.coldFS != nil {
		var err error
		ckpt, err = readRunCheckpoint(e.coldFS)
		switch {
		case err == nil:
			if ckpt.ShardID != e.shardID {
				return 0, fmt.Errorf("engine: %s is for shard %d, not shard %d: %w",
					runCkptFileName, ckpt.ShardID, e.shardID, cold.ErrCorruptData)
			}
			hasCkpt = true
		case errors.Is(err, errRunCkptMissing):
		default:
			return 0, fmt.Errorf("engine: read %s: %w", runCkptFileName, err)
		}
	}
	if e.cold != nil {
		var err error
		coldFlushedLSN, hasColdTombs, _, err = e.recoverFromColdFiltered(a.hasWALInit, a.walDurInit, a.walMinInit)
		if err != nil {
			return 0, fmt.Errorf("engine: cold recovery: %w", err)
		}
		a.hasColdTombs.Store(hasColdTombs)
	}

	// Preserve the WAL-loss operational alert when cold state exists on disk
	// while the WAL has no records for this shard; Runtime.recoverOnOpen then
	// wipes local state, writes install.inprogress, and latches NeedsCatchup.
	flsn := e.coldMaxFlushedLSN.Load()
	var coldBlocks int64
	if e.cold != nil {
		coldBlocks = e.cold.Stats().AllocatedColdBlocks
	}
	if a.hasWALInit && a.walDurInit == 0 && (flsn > 0 || coldBlocks > 0 || hasColdTombs || (hasCkpt && ckpt.CoveredLSN > 0)) {
		e.log().Error("statestore: local data ahead of the WAL is deleted", "cause", "wal_lost_or_damaged", "fork", false,
			"shard_id", e.shardID, "snapshot_lsn", flsn, "wal_durable_lsn", uint64(0), "cold_blocks", coldBlocks)
	}

	// Keep cold-flushed dedup LSNs available during WAL replay (records with
	// LSN <= coldFlushedLSN[runID] are skipped) and retain any entries above
	// walDurInit for subsequent catchup WAL replay.
	if len(coldFlushedLSN) > 0 {
		var maxFlushed uint64
		for _, v := range coldFlushedLSN {
			if v > maxFlushed {
				maxFlushed = v
			}
		}
		e.setCatchupColdFlushed(coldFlushedLSN, maxFlushed)
	}

	if hasCkpt {
		a.ckptMu.Lock()
		a.hasPersistedCkpt = true
		a.lastPersistedCkptLSN = ckpt.CoveredLSN
		a.lastPersistedCkptSeq = ckpt.CoveredSeq
		a.recoveredCoveredLSN = ckpt.CoveredLSN
		a.recoveredCoveredSeq = ckpt.CoveredSeq
		a.ckptMu.Unlock()
		if ckpt.CoveredSeq.Valid() {
			e.AdvancePartitionSeqFloor(ckpt.CoveredSeq)
		}
		return ckpt.CoveredLSN, nil
	}

	// When a cold store is configured, run.ckpt is the authoritative durable
	// checkpoint for the data volume. Never fall back to trusting the WAL's
	// checkpoint/reset position when run.ckpt is missing: a wiped or recreated
	// data volume must report covered=0 so recovery forces catchup whenever the
	// WAL starts past LSN 1.
	if e.coldFS != nil || !a.hasWALInit {
		a.resetRunCheckpointCache()
		return 0, nil
	}

	// WAL-only mode (no coldFS / no data volume): run.ckpt cannot be stored,
	// and WAL checkpoints only advance past fully deleted runs.
	var covered uint64
	if a.walCkptInit > 1 {
		covered = a.walCkptInit - 1
	}
	if a.walResetInit > covered {
		covered = a.walResetInit
	}
	a.ckptMu.Lock()
	a.hasPersistedCkpt = false
	a.lastPersistedCkptLSN = 0
	a.recoveredCoveredLSN = covered
	a.ckptMu.Unlock()
	return covered, nil
}

func (a *runShardAdapter) HasLocalData() (bool, error) {
	if a.verifiedButUncommitted.Load() {
		return false, nil
	}
	e := a.eng
	if e.coldMaxFlushedLSN.Load() > 0 || a.hasColdTombs.Load() {
		return true, nil
	}
	if e.cold != nil && e.cold.Stats().AllocatedColdBlocks > 0 {
		return true, nil
	}
	return false, nil
}

func (a *runShardAdapter) MaxPersistedLSN() uint64 {
	if a.verifiedButUncommitted.Load() {
		return 0
	}
	m := a.eng.coldMaxFlushedLSN.Load()
	// after an install, cold blocks can contain runs flushed above the snapshot
	// LSN.  catchup replay skips those records, so they are not lost WAL.  the
	// run.cut file of that install bounds them.  cold data above that bound,
	// or with no valid run.cut, quarantines the shard.
	// KNOWN LIMITATION: after an install with bound B, a local flush with LSN
	// in (D, B] followed by loss of fsynced WAL records is capped, not
	// quarantined.  this stays true while the RecShardReset record of that
	// install is the reset anchor in the WAL.
	if a.eng.inWALRecovery.Load() && a.walResetInit > 0 && a.walDurInit >= a.walResetInit && m > a.walDurInit &&
		a.cut.ShardID == a.eng.shardID && a.cut.SnapLSN == a.walResetInit && m <= a.cut.MaxFlushedLSN {
		return a.walDurInit
	}
	return m
}

// CanUnfencePrimary rejects primary unfence when cold-flushed run state is
// ahead of walLastLSN. Purely lock-free (single atomic load) so Runtime.Unfence
// can invoke it safely under unfenceMu.
func (a *runShardAdapter) CanUnfencePrimary(walLastLSN uint64) error {
	if a.eng == nil {
		return nil
	}
	if coldMax := a.eng.coldMaxFlushedLSN.Load(); coldMax > walLastLSN {
		return fmt.Errorf("engine: cold flushed lsn %d exceeds wal lsn %d: %w", coldMax, walLastLSN, shard.ErrNeedsCatchup)
	}
	return nil
}

func (a *runShardAdapter) BackgroundError() error {
	e := a.eng
	if e.cold != nil {
		return e.cold.HaltErr()
	}
	return nil
}

// WipeLocal clears snapshot pins and cold blocks. During startup recovery
// (inWALRecovery == true), it also resets the in-memory index/slab allocator
// so discarded cold runs cannot remain readable; during runtime WipeForInstall,
// it releases lifecycleMu BEFORE slow disk cold.WipeForInstall() so concurrent
// reads fast-fail instead of blocking on disk I/O (leaving recentDeletes intact
// until OpenInstalledSnapshot).
func (a *runShardAdapter) WipeLocal() error {
	e := a.eng
	sim.BuggifyYield("record.install.before_wipe")
	e.lifecycleMu.LockAll()
	if e.closed.Load() {
		e.lifecycleMu.UnlockAll()
		return ErrEngineClosed
	}
	e.releaseAllSnapshotPins()
	e.coldMaxFlushedLSN.Store(0)
	e.coldFlushIntentLSN.Store(0)
	a.resetRunCheckpointCache()
	if e.inWALRecovery.Load() {
		if err := e.resetInMemoryStateAllLocked(); err != nil {
			e.lifecycleMu.UnlockAll()
			return err
		}
	}
	e.lifecycleMu.UnlockAll()

	sim.BuggifyYield("record.install.during_wipe")
	if err := e.removeRunSnapshotCut(); err != nil {
		return err
	}
	if err := a.removeRunCheckpoint(); err != nil {
		return err
	}
	if e.cold != nil {
		return e.cold.WipeForInstall()
	}
	return nil
}

func (a *runShardAdapter) AbortSnapshotInstall() error {
	e := a.eng
	e.lifecycleMu.LockAll()
	if e.closed.Load() {
		e.lifecycleMu.UnlockAll()
		return nil
	}
	e.releaseAllSnapshotPins()
	e.coldMaxFlushedLSN.Store(0)
	e.coldFlushIntentLSN.Store(0)
	a.resetRunCheckpointCache()
	e.lifecycleMu.UnlockAll()

	if err := e.removeRunSnapshotCut(); err != nil {
		e.log().Error("statestore: failed to remove run cut during aborted snapshot install",
			"shard_id", e.shardID, "err", err)
		return err
	}
	if err := a.removeRunCheckpoint(); err != nil {
		e.log().Error("statestore: failed to remove run checkpoint during aborted snapshot install",
			"shard_id", e.shardID, "err", err)
		return err
	}
	if e.cold != nil {
		if err := e.cold.WipeForInstall(); err != nil {
			e.log().Error("statestore: failed to wipe cold store during aborted snapshot install",
				"shard_id", e.shardID, "err", err)
			return err
		}
	}
	return nil
}

func (a *runShardAdapter) OpenInstalledSnapshot(_ context.Context, manifest shard.SnapshotCutManifest) (any, error) {
	e := a.eng
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	e.releaseAllSnapshotPins()

	e.recentDelMu.Lock()
	prevRecentDeletes := e.recentDeletes.snapshot()
	e.recentDelMu.Unlock()

	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return nil, fmt.Errorf("engine: reset in-memory state: %w", err)
	}
	e.coldMaxFlushedLSN.Store(0)

	var (
		coldFlushedLSN map[ulid.ULID]uint64
		coldStats      cold.RecoverStats
		cut            runSnapshotCut
		cutErr         error
		blockFiles     int
		segmentsDigest uint64
	)
	if e.cold != nil {
		cut, cutErr = readRunSnapshotCut(e.coldFS)
		var err error
		if blockFiles, err = countColdBlockFiles(e.coldFS); err != nil {
			return nil, fmt.Errorf("engine: list installed cold blocks: %w", err)
		}
		coldFlushedLSN, _, coldStats, err = e.recoverFromColdFilteredForInstall(true, manifest.SnapLSN, 0)
		if err != nil {
			_ = e.resetInMemoryStateAllLocked()
			e.coldMaxFlushedLSN.Store(0)
			return nil, fmt.Errorf("engine: reload cold snapshot: %w", err)
		}
		segmentsDigest = e.cold.SegmentsDigest()
	}
	return &runOpenedSnapshot{
		coldFlushedLSN:    coldFlushedLSN,
		coldStats:         coldStats,
		prevRecentDeletes: prevRecentDeletes,
		cut:               cut,
		cutErr:            cutErr,
		blockFiles:        blockFiles,
		segmentsDigest:    segmentsDigest,
	}, nil
}

func (a *runShardAdapter) VerifyCut(_ context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	e := a.eng
	snap, ok := opened.(*runOpenedSnapshot)
	if !ok || snap == nil {
		return 0, fmt.Errorf("engine: invalid opened snapshot handle")
	}

	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}

	if err := e.verifyColdSnapshotCutLocked(manifest.SnapLSN, manifest.PrefixHash, snap); err != nil {
		_ = e.resetInMemoryStateAllLocked()
		e.coldMaxFlushedLSN.Store(0)
		return 0, err
	}
	if err := a.persistRunCheckpoint(manifest.SnapLSN, e.AppliedPartSeq(), true); err != nil {
		_ = e.resetInMemoryStateAllLocked()
		e.coldMaxFlushedLSN.Store(0)
		return 0, err
	}

	// Preserve recent delete entries for runs that are not live in the newly
	// installed snapshot so a newly promoted primary can re-emit global
	// tombstones, while discarding any uncommitted delete for a live run.
	if len(snap.prevRecentDeletes) > 0 {
		var kept []DeletedTombstoneInfo
		for _, item := range snap.prevRecentDeletes {
			if ent, found := e.index.Lookup(item.RunID); found && ent.IsLive() {
				continue
			}
			kept = append(kept, item)
		}
		if len(kept) > 0 {
			e.recentDelMu.Lock()
			for _, item := range kept {
				e.recentDeletes.push(item)
			}
			e.recentDelMu.Unlock()
		}
	}

	e.retainCatchupColdDedup(manifest.SnapLSN, snap.coldFlushedLSN)
	a.pendingSnapLSN.Store(manifest.SnapLSN)
	a.verifiedButUncommitted.Store(true)
	return manifest.SnapLSN, nil
}

func (a *runShardAdapter) OnInstallComplete() {
	e := a.eng
	a.verifiedButUncommitted.Store(false)
	if e.cold != nil {
		e.cold.ClearHaltOnInstallComplete()
	}
	if snapLSN := a.pendingSnapLSN.Swap(0); snapLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, snapLSN)
	}
}

// OnInstallRollback discards verified-but-uncommitted in-memory snapshot state
// when Runtime.ResetFromSnapshot fails after VerifyCut succeeded (whether
// invoked directly on shard.Runtime or via Engine.ResetFromColdSnapshot).
func (a *runShardAdapter) OnInstallRollback() {
	if !a.verifiedButUncommitted.Swap(false) {
		return
	}
	a.pendingSnapLSN.Store(0)
	a.resetRunCheckpointCache()
	e := a.eng
	e.lifecycleMu.LockAll()
	if !e.closed.Load() {
		_ = e.resetInMemoryStateAllLocked()
		e.coldMaxFlushedLSN.Store(0)
	}
	e.lifecycleMu.UnlockAll()
}

func (a *runShardAdapter) Close() error {
	e := a.eng
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return nil
	}
	e.drainOverlayAllLocked()
	e.releaseAllSnapshotPins()
	e.notifyFlushDone()
	e.notifyColdDeleteDone()
	e.notifyApplyBatchDone()

	var firstErr error
	if e.cold != nil {
		if err := e.cold.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.index != nil {
		if err := e.index.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.alloc != nil {
		if err := e.alloc.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (a *runMarkerShardAdapter) HasInstallMarker() (bool, error) {
	return installmarker.Has(a.eng.coldFS)
}

func (a *runMarkerShardAdapter) WriteInstallMarker() error {
	return installmarker.Write(a.eng.coldFS)
}

func (a *runMarkerShardAdapter) RemoveInstallMarker() error {
	return installmarker.Remove(a.eng.coldFS)
}

func (a *runMarkerShardAdapter) KeepFS() sys.FileStore { return a.eng.keepFS }

// KeepLocal leaves the cold store open, because only a flush, a delete or a
// catchup writes to it and all three stop until the snapshot starts.
func (a *runMarkerShardAdapter) KeepLocal() error {
	e := a.eng
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	e.releaseAllSnapshotPins()
	e.coldMaxFlushedLSN.Store(0)
	e.coldFlushIntentLSN.Store(0)
	a.resetRunCheckpointCache()
	return e.resetInMemoryStateAllLocked()
}

// KeptSummary inspects the durable checkpoint LSN read-only without mutating
// any cold files or running recovery.
func (a *runMarkerShardAdapter) KeptSummary() (uint64, map[string]uint64) {
	e := a.eng
	if ckpt, err := readRunCheckpoint(e.coldFS); err == nil && ckpt.ShardID == e.shardID {
		return ckpt.CoveredLSN, nil
	}
	a.ckptMu.Lock()
	lsn := a.lastPersistedCkptLSN
	if a.recoveredCoveredLSN > lsn {
		lsn = a.recoveredCoveredLSN
	}
	a.ckptMu.Unlock()
	if flsn := e.coldMaxFlushedLSN.Load(); flsn > lsn {
		lsn = flsn
	}
	return lsn, nil
}

// runReplicationHookAdapter adapts Engine's ReplicationHook and MutationObserver
// onto shard.LocalSyncReplicationHook while preserving DeferPostCommitWait and
// local apply latency telemetry (so remote follower quorum ack waits never
// inflate LocalApplyP99US).
type runReplicationHookAdapter struct {
	eng  *Engine
	hook ReplicationHook
	obs  MutationObserver
}

var _ shard.LocalSyncReplicationHook = (*runReplicationHookAdapter)(nil)

func (h *runReplicationHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	if h.obs != nil {
		return h.obs(rec, func() error { return nil })
	}
	if h.hook != nil {
		return h.hook.OnMutation(ctx, rec)
	}
	return nil
}

func (h *runReplicationHookAdapter) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	mut, _ := ctx.Value(postCommitKey{}).(*mutationTelemetry)
	var localRecorded atomic.Bool
	trackLocal := mut != nil && mut.active && !mut.recorded
	var stripe uint32
	var startMono time.Duration
	if trackLocal {
		stripe = mut.stripe
		startMono = mut.startMono
		// Prevent leaveMutation from recording remote follower ack time if the
		// hook returns an error before waitLocal completes.
		mut.recorded = true
	}
	wrappedWait := func() error {
		werr := waitLocal()
		if trackLocal && localRecorded.CompareAndSwap(false, true) {
			h.eng.recordApplyLatency(stripe, startMono)
		}
		return werr
	}
	defer localRecorded.Store(true)

	if h.obs != nil {
		return h.obs(rec, wrappedWait)
	}
	if lsh, ok := h.hook.(LocalSyncReplicationHook); ok {
		return lsh.OnMutationWithLocalSync(ctx, rec, wrappedWait)
	}
	if h.hook != nil {
		if err := wrappedWait(); err != nil {
			return err
		}
		return h.hook.OnMutation(ctx, rec)
	}
	return nil
}
