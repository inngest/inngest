package shard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type runtimeMutant struct {
	Name       string
	File       string
	Anchor     string
	Replace    string
	TargetTest string
}

type goOverlay struct {
	Replace map[string]string `json:"Replace"`
}

func shardPkgDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}

// TestShardRuntimeMutants verifies that our unit and invariant test suite
// genuinely kills 30 high-value behavioral mutants mapped directly to
// Shard{Commit,Apply,Install}_Bug*.cfg and Stage 2 lifecycle hazards using
// Go's `go test -overlay`.
//
// Each mutant asserts:
//  1. Its source anchor matches EXACTLY ONCE (stale anchors fail loudly).
//  2. The mutated package compiles cleanly (no "[build failed]" or "[setup failed]").
//  3. The targeted test fails cleanly with "--- FAIL:" (never timing out).
func TestShardRuntimeMutants(t *testing.T) {
	pkgDir := shardPkgDir(t)

	mutants := []runtimeMutant{
		{
			Name:       "BugCommitAboveDurable",
			File:       "runtime_stage.go",
			Anchor:     "durable := r.DurableLSN()\n\tcapLSN := durable\n\tif r.isBufferedPrimaryWAL() && !r.hookDetaching.Load() {\n\t\tcapLSN = max(capLSN, r.StagedLSN())\n\t}\n\tif target > capLSN {\n\t\ttarget = capLSN\n\t}",
			Replace:    "durable := r.DurableLSN()\n\tcapLSN := r.StagedLSN()\n\tif target > capLSN {\n\t\ttarget = capLSN\n\t}",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugAckBeforeVisible",
			File:       "runtime_stage.go",
			Anchor:     "if err := r.waitVisible(ctx, s.ID, startResetGen); err != nil {",
			Replace:    "if err := error(nil); err != nil {",
			TargetTest: "^TestRuntimePrimaryQueueVisibilityAppliedAndAutoPersistInWAL$",
		},
		{
			Name:       "BugFenceDropsStaged",
			File:       "runtime_fence.go",
			Anchor:     "\tr.stageMu.Lock()\n\tr.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging",
			Replace:    "\tr.stageMu.Lock()\n\tr.engine.Staging().Truncate(0)\n\tr.stageMu.Unlock()",
			TargetTest: "^TestRuntimeOutcomeKnownAndFenceVsCommitOrdering/FenceBeforeCommitReturnsUnknownAndKeepsStaged$",
		},
		{
			Name:       "BugUnfenceFollowerAllowsPrimaryWrites",
			File:       "runtime_fence.go",
			Anchor:     "r.replicaOnly.Store(true)\n\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tsim.BuggifyYield(\"shard.unfence.follower_before_clear_fence\")\n\t\tr.fenced.Store(false)",
			Replace:    "r.replicaOnly.Store(false)\n\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tsim.BuggifyYield(\"shard.unfence.follower_before_clear_fence\")\n\t\tr.fenced.Store(false)",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugTruncateWithoutGenBump",
			File:       "runtime_follower.go",
			Anchor:     "\tr.stageGen.Add(1)\n\tr.resetGen.Add(1)\n\n\tif r.wal != nil {",
			Replace:    "\tr.stageGen.Add(1)\n\n\tif r.wal != nil {",
			TargetTest: "^TestRuntimeOutcomeKnownAndFenceVsCommitOrdering/TruncateAndLSNReuseNeverMatchesOldRecordID$",
		},
		{
			Name:       "BugTruncateKeepsStaged",
			File:       "runtime_follower.go",
			Anchor:     "\tr.engine.Staging().Truncate(anchorLSN)",
			Replace:    "\t_ = anchorLSN // mutant: keep staged records after truncate",
			TargetTest: "^TestRuntimeOutcomeKnownAndFenceVsCommitOrdering/TruncateAndLSNReuseNeverMatchesOldRecordID$",
		},
		{
			Name:       "BugTruncateWhileUnfenced",
			File:       "runtime_follower.go",
			Anchor:     "\tif !r.clientWritesBlocked() {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"statestore/shard: shard %d must be fenced or follower before truncate: %w\", r.shardID, ErrFenced)\n\t}",
			Replace:    "\tif false && !r.clientWritesBlocked() {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"statestore/shard: shard %d must be fenced or follower before truncate: %w\", r.shardID, ErrFenced)\n\t}",
			TargetTest: "^TestRuntimeTruncateOrderingsAndPartialApply$",
		},
		{
			Name:       "BugFollowerAdvancesCommitInAppendReplicated",
			File:       "runtime_follower.go",
			Anchor:     "\tr.maybeNotifyStagingPressure()\n\treturn nil\n}",
			Replace:    "\tr.committedLSN.Store(lastRec.LSN)\n\tr.maybeNotifyStagingPressure()\n\treturn nil\n}",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugAppliedPastPartialRecord",
			File:       "runtime_apply.go",
			Anchor:     "if res.Partial {\n\t\t\tr.emitTrace(\"shard.apply.partial\", \"ApplyStartPartial\", RecordID{",
			Replace:    "if res.Partial {\n\t\t\tr.advanceAppliedLSN(upTo)\n\t\t\tr.emitTrace(\"shard.apply.partial\", \"ApplyStartPartial\", RecordID{",
			TargetTest: "^TestRuntimeApplyFiveBehaviors/PartialApplyDefersCheckpointWithoutHealthLatch$",
		},
		{
			Name:       "BugTransientLatchesHealth",
			File:       "runtime_apply.go",
			Anchor:     "case ClassTransient:\n\t\t\t\tlastStalled = res.Stalled\n\t\t\t\tif r.appliedLSN.Load() > prevApplied && transientRetries != nil {",
			Replace:    "case ClassTransient:\n\t\t\t\tlastStalled = res.Stalled\n\t\t\t\tr.latchHealthErr(res.Err)\n\t\t\t\tif r.appliedLSN.Load() > prevApplied && transientRetries != nil {",
			TargetTest: "^TestRuntimeErrorClassificationAndHealthLatch/TransientRetriesWithSimClockNeverLatchesHealthAndClearsStall$",
		},
		{
			Name:       "BugValidationLatchesHealth",
			File:       "runtime.go",
			Anchor:     "if class == ClassCallerValidation {\n\t\tr.emitTrace(\"shard.read.validation\", \"ReadValidationError\", RecordID{}, map[string]any{\"err\": err.Error()})\n\t}",
			Replace:    "if class == ClassCallerValidation {\n\t\tr.latchHealthErr(err)\n\t\tr.emitTrace(\"shard.read.validation\", \"ReadValidationError\", RecordID{}, map[string]any{\"err\": err.Error()})\n\t}",
			TargetTest: "^TestRuntimeErrorClassificationAndHealthLatch/ValidationAndDeferredNeverLatchHealth$",
		},
		{
			Name:       "BugFatalRetried",
			File:       "runtime_apply.go",
			Anchor:     "\t\t\tcase ClassFatalStorage:\n\t\t\t\tr.latchHealthErr(res.Err)\n\t\t\t\tr.emitTrace(\"shard.apply.fatal\", \"ApplyFatalError\", RecordID{\n\t\t\t\t\tTerm:     r.term.Load(),\n\t\t\t\t\tLSN:      r.appliedLSN.Load(),\n\t\t\t\t\tStageGen: r.stageGen.Load(),\n\t\t\t\t}, map[string]any{\"err\": res.Err.Error()})\n\t\t\t\treturn progressed, false, res.Err, res.Err",
			Replace:    "\t\t\tcase ClassFatalStorage:\n\t\t\t\treturn progressed, true, nil, nil",
			TargetTest: "^TestRuntimeErrorClassificationAndHealthLatch/FatalApplyLatchesHealthStopsApplyAndReclaimNeverClearsHealth$",
		},
		{
			Name:       "BugDeferredFailsReclaim",
			File:       "runtime_reclaim.go",
			Anchor:     "\tif res.Deferred {\n\t\tr.emitTrace(\"shard.reclaim.deferred\", \"ReclaimCheckpointDeferred\", RecordID{",
			Replace:    "\tif res.Deferred {\n\t\tr.latchHealthErr(ErrFenced)\n\t\treturn ErrFenced\n\t\tr.emitTrace(\"shard.reclaim.deferred\", \"ReclaimCheckpointDeferred\", RecordID{",
			TargetTest: "^TestRuntimeApplyFiveBehaviors/PartialApplyDefersCheckpointWithoutHealthLatch$",
		},
		{
			Name:       "BugFloorAboveCheckpoint",
			File:       "runtime_reclaim.go",
			Anchor:     "\trawFloor := nextFloorLSN(r.checkpointLSN.Load())",
			Replace:    "\trawFloor := nextFloorLSN(r.checkpointLSN.Load()) + 1",
			TargetTest: "^TestRuntimeReclaimGuardsAndPins$",
		},
		{
			Name:       "BugReclaimIgnoresFenceOrGen",
			File:       "runtime_reclaim.go",
			Anchor:     "\tif r.fenced.Load() ||\n\t\tr.needsCatchup.Load() ||\n\t\tr.installing.Load() ||\n\t\tr.UnhealthyError() != nil ||\n\t\t!r.walRegistered.Load() ||\n\t\tr.stageGen.Load() != snapStageGen ||\n\t\tr.resetGen.Load() != snapResetGen ||",
			Replace:    "\tif false ||\n\t\tr.needsCatchup.Load() ||\n\t\tr.installing.Load() ||\n\t\tr.UnhealthyError() != nil ||\n\t\t!r.walRegistered.Load() ||\n\t\tfalse && r.stageGen.Load() != snapStageGen ||\n\t\tfalse && r.resetGen.Load() != snapResetGen ||",
			TargetTest: "^TestRuntimeReclaimGuardsAndPins$",
		},
		{
			Name:       "BugForgetOnIndeterminateMarker",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif errors.Is(err, ErrInstallMarkerIndeterminate) && !r.closed.Load() && !r.closing.Load() {\n\t\t\t// the marker can exist on disk even though the write\n\t\t\t// failed.  keep both the fence and the WAL records.\n\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t}",
			Replace:    "\t\tif errors.Is(err, ErrInstallMarkerIndeterminate) && !r.closed.Load() && !r.closing.Load() {\n\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\tr.walRegistered.Store(false)\n\t\t\tr.reclaimFloor.Store(0)\n\t\t}",
			TargetTest: "^TestRuntimeFenceUnfenceEscalateAndWipeRaces/EscalateStuckFencedIndeterminateLatchesCatchupWithoutForgetShard$",
		},
		{
			Name:       "BugRecoverUsesFloorNotReplayStart",
			File:       "runtime_recover.go",
			Anchor:     "\trLSN := r.wal.Checkpoint(r.shardID)",
			Replace:    "\trLSN := uint64(0)",
			TargetTest: "^TestRuntimeRecoveryCoverageAndInitialFloor/MissingWALPrefixWipesAndLatchesNeedsCatchup/ReplayStartExceedsKPlus1$",
		},
		{
			Name:       "BugRecoverAppliesUncommittedSuffix",
			File:       "runtime_recover.go",
			Anchor:     "\tif initC > k {\n\t\tif err := r.applyReplayCommittedLocked(ctx, initC); err != nil {\n\t\t\treturn err\n\t\t}\n\t}",
			Replace:    "\tif d > k {\n\t\tr.engine.Staging().AdvanceCommit(d)\n\t\tif err := r.applyReplayCommittedLocked(ctx, d); err != nil {\n\t\t\treturn err\n\t\t}\n\t}",
			TargetTest: "^TestRuntimeRecoveryCoverageAndInitialFloor/InitialFloorMatchesKPlus1WhenR0AndRWhenRPositive$",
		},
		{
			Name:       "BugClearHealthOnWipe",
			File:       "runtime_install.go",
			Anchor:     "\tr.installing.Store(true)",
			Replace:    "\tr.clearHealthErrOnInstallComplete()\n\tr.installing.Store(true)",
			TargetTest: "^TestRuntimeSnapshotInstallAndHealthClearing/HealthClearsOnlyAtInstallCompleteAfterCutVerifyAndMarkerRemoval$",
		},
		{
			Name:       "BugInstallSkipsLSNCheck",
			File:       "runtime_install.go",
			Anchor:     "\tif coveredLSN != snapLSN {\n\t\treturn fmt.Errorf(\"statestore/shard: installed snapshot covered LSN %d != expected snapLSN %d\", coveredLSN, snapLSN)\n\t}",
			Replace:    "\tif false && coveredLSN != snapLSN {\n\t\treturn fmt.Errorf(\"statestore/shard: installed snapshot covered LSN %d != expected snapLSN %d\", coveredLSN, snapLSN)\n\t}",
			TargetTest: "^TestRuntimeSnapshotInstallAndHealthClearing/HealthClearsOnlyAtInstallCompleteAfterCutVerifyAndMarkerRemoval$",
		},
		{
			Name:       "BugUnfenceFollowerBeforeReplicaOnly",
			File:       "runtime_fence.go",
			Anchor:     "r.replicaOnly.Store(true)\n\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tsim.BuggifyYield(\"shard.unfence.follower_before_clear_fence\")\n\t\tr.fenced.Store(false)",
			Replace:    "r.fenced.Store(false)\n\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tsim.BuggifyYield(\"shard.unfence.follower_before_clear_fence\")\n\t\tr.replicaOnly.Store(true)",
			TargetTest: "^TestRuntimeUnfenceFollowerSetsReplicaOnlyBeforeClearingFenced$",
		},
		{
			Name:       "BugCloseLocksBeforeStopWorkers",
			File:       "runtime.go",
			Anchor:     "\tif r.applyStopCh != nil {\n\t\tr.applyStopOnce.Do(func() {\n\t\t\tclose(r.applyStopCh)\n\t\t})\n\t\t<-r.applyDoneCh\n\t}",
			Replace:    "\tr.reclaimMu.Lock()\n\tif r.applyStopCh != nil {\n\t\tr.applyStopOnce.Do(func() {\n\t\t\tclose(r.applyStopCh)\n\t\t})\n\t\t<-r.applyDoneCh\n\t}\n\tr.reclaimMu.Unlock()",
			TargetTest: "^TestRuntimeCloseStopsWorkersBeforeAcquiringLifecycleLocks$",
		},
		{
			Name:       "BugClearHealthBeforeMarkerRemoved",
			File:       "runtime_install.go",
			Anchor:     "\tsim.BuggifyYield(\"shard.install.before_remove_marker\")\n\tif markerStore, ok := r.engine.(InstallMarkerStore); ok {",
			Replace:    "\tr.clearHealthErrOnInstallComplete()\n\tsim.BuggifyYield(\"shard.install.before_remove_marker\")\n\tif markerStore, ok := r.engine.(InstallMarkerStore); ok {",
			TargetTest: "^TestRuntimeResetFromSnapshotRemoveMarkerFailureRollsBackCleanly$",
		},
		{
			Name:       "BugInstallClearsWALHalt",
			File:       "runtime.go",
			Anchor:     "\tif r.wal != nil && r.wal.Halted() {",
			Replace:    "\tif false && r.wal != nil && r.wal.Halted() {",
			TargetTest: "^TestRuntimeSnapshotInstallAndHealthClearing/SharedWALHaltNeverClearedByShardInstall$",
		},
		{
			Name:       "BugForgetZeroesPersistedAndReplayStart",
			File:       "runtime.go",
			Anchor:     "\tmem := r.persistedLSN.Load()\n\tif r.wal == nil || r.installing.Load() || r.wipedForInstall.Load() {\n\t\treturn mem\n\t}",
			Replace:    "\tif !r.walRegistered.Load() {\n\t\treturn 0\n\t}\n\tmem := r.persistedLSN.Load()\n\tif r.wal == nil || r.installing.Load() || r.wipedForInstall.Load() {\n\t\treturn mem\n\t}",
			TargetTest: "^TestRuntimeFenceUnfenceEscalateAndWipeRaces/EscalateStuckFencedRunsOffUnfenceMuAndBlocksConcurrentUnfenceAndBarrier$",
		},
		{
			Name:       "BugInitialFloorReturnsOne",
			File:       "watermarks.go",
			Anchor:     "\tif k == math.MaxUint64 {\n\t\treturn math.MaxUint64, nil\n\t}\n\treturn k + 1, nil",
			Replace:    "\tif k == math.MaxUint64 {\n\t\treturn math.MaxUint64, nil\n\t}\n\treturn 1, nil",
			TargetTest: "^TestRuntimeRecoveryCoverageAndInitialFloor/InitialFloorMatchesKPlus1WhenR0AndRWhenRPositive$",
		},
		{
			Name:       "BugTruncateBelowMinNonTruncatable",
			File:       "runtime_follower.go",
			Anchor:     "\tif minAllowed := r.minNonTruncatableLSN(); anchorLSN < minAllowed {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"%w: shard %d anchor lsn %d < floor %d\", wal.ErrTruncateBelowCommitted, r.shardID, anchorLSN, minAllowed)\n\t}",
			Replace:    "\tif minAllowed := r.minNonTruncatableLSN(); false && anchorLSN < minAllowed {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"%w: shard %d anchor lsn %d < floor %d\", wal.ErrTruncateBelowCommitted, r.shardID, anchorLSN, minAllowed)\n\t}",
			TargetTest: "^TestRuntimeTruncateOrderingsAndPartialApply$",
		},
		{
			Name:       "BugAppendReplicatedSkipsAdmit",
			File:       "runtime_follower.go",
			Anchor:     "\tadmitted, err := staging.Admit(items)\n\tif err != nil {\n\t\treturn err\n\t}\n\tif !admitted {",
			Replace:    "\t_, _ = staging.Admit(items)\n\tadmitted := true\n\tif !admitted {",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugAppendReplicatedAllowsZeroHash",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\tif rec.LSN > 0 && rec.PrefixHash == 0 {\n\t\t\t\treturn fmt.Errorf(\"statestore/shard: shard %d replicated record lsn %d missing PrefixHash: %w\",\n\t\t\t\t\tr.shardID, rec.LSN, wal.ErrPrefixHashMismatch)\n\t\t\t}",
			Replace:    "\t\t\tif false && rec.LSN > 0 && rec.PrefixHash == 0 {\n\t\t\t\treturn fmt.Errorf(\"statestore/shard: shard %d replicated record lsn %d missing PrefixHash: %w\",\n\t\t\t\t\tr.shardID, rec.LSN, wal.ErrPrefixHashMismatch)\n\t\t\t}",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugReclaimIgnoresPinWAL",
			File:       "runtime.go",
			Anchor:     "\tr.minPinLSN.Store(minLSN)",
			Replace:    "\t_ = minLSN\n\tr.minPinLSN.Store(0)",
			TargetTest: "^TestRuntimeReclaimWALNeverOverwritesConcurrentPinWAL$",
		},
		{
			Name:       "BugQuarantineRemovesMarkerBeforeCatchup",
			File:       "runtime_recover.go",
			Anchor:     "\t\tif err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tsim.BuggifyYield(\"shard.recover.before_remove_quarantine_marker\")\n\t\tif err := quarStore.RemoveQuarantineMarker(); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn nil",
			Replace:    "\t\tif err := quarStore.RemoveQuarantineMarker(); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true)",
			TargetTest: "^TestRuntimeInterleaving_InterruptedQuarantineRetainsMarker$",
		},
		{
			Name:       "BugStaleFinishCommitsReplacement",
			File:       "runtime_stage.go",
			Anchor:     "\tif err := r.advanceCommitGuarded(s.ID.LSN, true, true, s.ID.StageGen, s.ID.Term); err != nil {\n\t\treturn err\n\t}",
			Replace:    "\tr.AdvanceCommit(s.ID.LSN)",
			TargetTest: "^TestRuntimeInterleaving_StaleFinishAfterTruncateAndReplacement$",
		},
		{
			Name:       "BugStandaloneBufferedSkipsForceSync",
			File:       "runtime_stage.go",
			Anchor:     "\tforceSync := r.walCoord == nil || r.walCoord.IsAutoSync(r.shardID) || !r.hasHook.Load() || r.hookDetaching.Load()",
			Replace:    "\tforceSync := r.walCoord == nil || r.walCoord.IsAutoSync(r.shardID)",
			TargetTest: "^TestRuntimeTrackA_BufferedPrimaryWALAndDepositionAndStandaloneAndAutoPersist/StandaloneBufferedWriteCrashDurability/auto_persist$",
		},
		{
			Name:       "BugResetFromSnapshotForgetsUnforgetPin",
			File:       "runtime_install.go",
			Anchor:     "\tif r.walCoord != nil {\n\t\tr.walCoord.UnforgetShard(r.shardID)\n\t}",
			Replace:    "\tif false && r.walCoord != nil {\n\t\tr.walCoord.UnforgetShard(r.shardID)\n\t}",
			TargetTest: "^TestRuntimeTrackA_ResetFromSnapshotPinnedAgainstReclaimAndWipeDeadlock/ResetFromSnapshotPinsFreshAnchorAgainstConcurrentReclaim$",
		},
		{
			Name:       "BugAppendShardResetFloorExceedsKPlus1",
			File:       "runtime_follower.go",
			Anchor:     "\tnewK := min(r.checkpointLSN.Load(), lsn)\n\tvar resetCkpt uint64\n\tif lsn > 0 {\n\t\tresetCkpt = nextFloorLSN(newK)\n\t}",
			Replace:    "\tnewK := min(r.checkpointLSN.Load(), lsn)\n\tvar resetCkpt uint64\n\tif lsn > 0 {\n\t\tresetCkpt = nextFloorLSN(lsn)\n\t}",
			TargetTest: "^TestRuntimeTrackA_FollowerResetTruncateRollbackUnfenceAndUnhealthyReclaim/AppendShardResetKeepsFLessOrEqualKPlus1$",
		},
		{
			Name:       "BugMixedTruncateReplacesCommitted",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\tif rec.LSN < minTruncFloor {\n\t\t\t\treturn fmt.Errorf(\"%w: shard %d replicated truncate lsn %d < floor %d\",\n\t\t\t\t\twal.ErrTruncateBelowCommitted, r.shardID, rec.LSN, minTruncFloor)\n\t\t\t}",
			Replace:    "\t\t\tif false && rec.LSN < minTruncFloor {\n\t\t\t\treturn fmt.Errorf(\"%w: shard %d replicated truncate lsn %d < floor %d\",\n\t\t\t\t\twal.ErrTruncateBelowCommitted, r.shardID, rec.LSN, minTruncFloor)\n\t\t\t}",
			TargetTest: "^TestRuntimeInterleaving_MixedTruncateCannotReplaceCommitted$",
		},
		{
			Name:       "BugUnhealthyNeedsCatchupPinsWAL",
			File:       "runtime_reclaim.go",
			Anchor:     "\tif !r.needsCatchup.Load() {\n\t\tif err := r.UnhealthyError(); err != nil {\n\t\t\treturn err\n\t\t}\n\t}",
			Replace:    "\tif err := r.UnhealthyError(); err != nil {\n\t\treturn err\n\t}",
			TargetTest: "^TestRuntimeTrackA_FollowerResetTruncateRollbackUnfenceAndUnhealthyReclaim/ReclaimWALReleasesFloorWhenUnhealthyAndNeedsCatchup$",
		},
		{
			Name:       "BugInitialFloorIgnoresR",
			File:       "watermarks.go",
			Anchor:     "\tif r > 0 {\n\t\treturn r, nil\n\t}",
			Replace:    "\tif false && r > 0 {\n\t\treturn r, nil\n\t}",
			TargetTest: "^TestRuntimeTrackA_FollowerResetTruncateRollbackUnfenceAndUnhealthyReclaim/RecoverInitialFloorUsesRWhenRLessThanKPlus1$",
		},
		{
			Name:       "BugCallerValidationWedgesApply",
			File:       "runtime_apply.go",
			Anchor:     "\tif r.applyLastErr != nil && r.applyLastIsValidation {\n\t\tif r.committedLSN.Load() == r.applyValidationCommittedLSN &&",
			Replace:    "\tif r.applyLastErr != nil && r.applyLastIsValidation {\n\t\tif true || r.committedLSN.Load() == r.applyValidationCommittedLSN &&",
			TargetTest: "^TestRuntimeTrackA_CallerValidationDoesNotSpinOrWedgeAndWaitVisibleNoMissedWakeup/CallerValidationDoesNotSpinDrainApplyOrPermanentlyWedge$",
		},
		{
			Name:       "BugFinishDropsCanceledRecordBeforeHandoff",
			File:       "runtime_stage.go",
			Anchor:     "\t// Do not bail out on ctx.Err() before handing the staged record to the\n\t// replication hook or tail publisher.  the record already occupies s.ID.LSN\n\t// in the WAL; skipping handoff leaves a gap in Tail and stalls unrelated\n\t// writes buffered behind it.\n",
			Replace:    "\tif err := ctx.Err(); err != nil {\n\t\treturn wrapOutcomeUnknown(contextCauseOrErr(ctx))\n\t}\n",
			TargetTest: "^TestRuntimeFinishCanceledContextStillDeliversToHookAndTail$",
		},
	}

	sem := make(chan struct{}, 4)

	for _, m := range mutants {
		m := m
		t.Run(m.Name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()

			origPath := filepath.Join(pkgDir, m.File)
			rawBytes, err := os.ReadFile(origPath)
			require.NoError(t, err, "read %s", origPath)
			src := string(rawBytes)

			count := strings.Count(src, m.Anchor)
			require.Equal(t, 1, count, "mutant %s anchor in %s matched %d times (must match exactly once!)", m.Name, m.File, count)

			mutatedSrc := strings.Replace(src, m.Anchor, m.Replace, 1)
			tmpDir := t.TempDir()
			mutatedPath := filepath.Join(tmpDir, m.File)
			require.NoError(t, os.WriteFile(mutatedPath, []byte(mutatedSrc), 0o600))

			overlayData, err := json.Marshal(goOverlay{
				Replace: map[string]string{
					origPath: mutatedPath,
				},
			})
			require.NoError(t, err)
			overlayPath := filepath.Join(tmpDir, "overlay.json")
			require.NoError(t, os.WriteFile(overlayPath, overlayData, 0o600))

			cmd := exec.Command(
				"go", "test",
				"-overlay", overlayPath,
				"-tags", "lockrank invariants",
				"-timeout", "15s",
				"-count=1",
				"-run", m.TargetTest,
				".",
			)
			cmd.Dir = pkgDir
			outBytes, runErr := cmd.CombinedOutput()
			out := string(outBytes)

			require.NotContains(t, out, "[build failed]",
				"mutant %s failed to compile instead of being killed by %s:\n%s", m.Name, m.TargetTest, out)
			require.NotContains(t, out, "[setup failed]",
				"mutant %s failed setup instead of being killed by %s:\n%s", m.Name, m.TargetTest, out)
			require.NotContains(t, out, "test timed out",
				"mutant %s timed out instead of failing cleanly in %s:\n%s", m.Name, m.TargetTest, out)
			killed := strings.Contains(out, "--- FAIL:") || strings.Contains(out, "panic: shard:")
			require.True(t, killed,
				"mutant %s did not produce a clean test failure or shard invariant panic in %s:\n%s", m.Name, m.TargetTest, out)
			require.Error(t, runErr,
				"MUTANT SURVIVED! %s was NOT detected by %s:\n%s", m.Name, m.TargetTest, out)
		})
	}
}
