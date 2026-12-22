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
// Shard{Commit,Apply,Install}_Bug*.cfg and lifecycle hazards using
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
			Anchor:     "\t\tcapLSN := durable\n\t\tif buffered {\n\t\t\tcapLSN = max(capLSN, r.StagedLSN())\n\t\t}\n\t\ttarget = min(target, capLSN)",
			Replace:    "\t\tcapLSN := r.StagedLSN()\n\t\ttarget = min(target, capLSN)",
			TargetTest: "^TestRuntimeFollowerAppendReplicatedAndBudgetReject$",
		},
		{
			Name:       "BugAckBeforeVisible",
			File:       "runtime_stage.go",
			Anchor:     "if err := r.waitVisible(ctx, s.ID, s.ResetGen); err != nil {",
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
			Anchor:     "\t\t\tcase ClassFatalStorage:\n\t\t\t\tr.latchFatalApplyErr(res.Err)\n\t\t\t\tr.emitTrace(\"shard.apply.fatal\", \"ApplyFatalError\", RecordID{\n\t\t\t\t\tTerm:     r.term.Load(),\n\t\t\t\t\tLSN:      r.appliedLSN.Load(),\n\t\t\t\t\tStageGen: r.stageGen.Load(),\n\t\t\t\t}, map[string]any{\"err\": res.Err.Error()})\n\t\t\t\treturn progressed, false, res.Err, res.Err",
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
			Anchor:     "\t\treturn r.needsCatchup.Load() ||\n\t\t\tr.installing.Load() ||\n\t\t\t(r.fenced.Load() && r.appliedLSN.Load() > r.committedLSN.Load()) ||\n\t\t\tr.UnhealthyError() != nil ||\n\t\t\t!r.walRegistered.Load() ||\n\t\t\tr.stageGen.Load() != snapStageGen ||\n\t\t\treset()",
			Replace:    "\t\treturn r.needsCatchup.Load() ||\n\t\t\tr.installing.Load() ||\n\t\t\t(r.fenced.Load() && r.appliedLSN.Load() > r.committedLSN.Load()) ||\n\t\t\tr.UnhealthyError() != nil ||\n\t\t\t!r.walRegistered.Load() ||\n\t\t\tfalse && r.stageGen.Load() != snapStageGen ||\n\t\t\tfalse && reset()",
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
			Anchor:     "\t\tif err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, markerLSN, reason); err != nil {\n\t\t\treturn err\n\t\t}\n\t\tsim.BuggifyYield(\"shard.recover.before_remove_quarantine_marker\")\n\t\tif err := quarStore.RemoveQuarantineMarker(); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn nil",
			Replace:    "\t\tif err := quarStore.RemoveQuarantineMarker(); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, true, markerLSN, reason)",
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
		{
			Name:       "BugInstallSkipsVerifyCut",
			File:       "runtime_install.go",
			Anchor:     "\t\tsim.BuggifyYield(\"shard.install.before_verify_cut\")\n\t\tcoveredLSN, err = v.VerifyCut(ctx, manifest, opened)",
			Replace:    "\t\tsim.BuggifyYield(\"shard.install.before_verify_cut\")\n\t\t_ = opened\n\t\tcoveredLSN, err = snapLSN, nil",
			TargetTest: "^TestRuntimeSnapshotCutVerifierAndPrefixHash/VerifyCutFailureAbortsBeforeResetAndKeepsMarker$",
		},
		{
			Name:       "BugInstallVerifyCutAfterReset",
			File:       "runtime_install.go",
			Anchor:     "\tcase SnapshotCutVerifier:\n\t\tvar opened any\n\t\topened, err = v.OpenInstalledSnapshot(ctx, manifest)\n\t\tif err != nil {\n\t\t\treturn err\n\t\t}\n\t\tsim.BuggifyYield(\"shard.install.before_verify_cut\")\n\t\tcoveredLSN, err = v.VerifyCut(ctx, manifest, opened)",
			Replace:    "\tcase SnapshotCutVerifier:\n\t\tvar opened any\n\t\topened, err = v.OpenInstalledSnapshot(ctx, manifest)\n\t\tif err != nil {\n\t\t\treturn err\n\t\t}\n\t\tif r.wal != nil {\n\t\t\t_ = r.wal.AppendShardReset(r.shardID, term, snapLSN, prefixHash)\n\t\t}\n\t\tsim.BuggifyYield(\"shard.install.before_verify_cut\")\n\t\tcoveredLSN, err = v.VerifyCut(ctx, manifest, opened)",
			TargetTest: "^TestRuntimeSnapshotCutVerifierAndPrefixHash/VerifyCutRunsStrictlyBeforeWALReset$",
		},
		{
			Name:       "BugInstallAllowsZeroPrefixHash",
			File:       "runtime_install.go",
			Anchor:     "\tif snapLSN > 0 && prefixHash == 0 {\n\t\treturn fmt.Errorf(\"statestore/shard: shard %d snapshot reset at lsn %d missing PrefixHash: %w\",\n\t\t\tr.shardID, snapLSN, wal.ErrPrefixHashMismatch)\n\t}",
			Replace:    "\tif false && snapLSN > 0 && prefixHash == 0 {\n\t\treturn fmt.Errorf(\"statestore/shard: shard %d snapshot reset at lsn %d missing PrefixHash: %w\",\n\t\t\tr.shardID, snapLSN, wal.ErrPrefixHashMismatch)\n\t}",
			TargetTest: "^TestRuntimeSnapshotCutVerifierAndPrefixHash/ZeroPrefixHashAtPositiveSnapLSNRejectedBeforeReset$",
		},
		{
			Name:       "BugWipeDoesNotSetWipingFlag",
			File:       "runtime_install.go",
			Anchor:     "\tr.wiping.Store(true)\n\tr.unfenceMu.Unlock()\n\tdefer r.wiping.Store(false)",
			Replace:    "\tr.unfenceMu.Unlock()\n\tdefer r.wiping.Store(false)",
			TargetTest: "^TestRuntimeWipeForInstallFastFailsConcurrentReads$",
		},
		{
			Name:       "BugStandaloneCanceledFinishLeavesUncommitted",
			File:       "runtime_stage.go",
			Anchor:     "\t\tif !r.commitTracking.Load() {\n\t\t\t// The record is already durable in the local WAL for this standalone\n\t\t\t// shard. Advance the commit watermark and wake the applier before\n\t\t\t// returning so the record cannot remain stranded uncommitted forever.\n\t\t\t_ = r.finishCommitPrimary(s)\n\t\t}",
			Replace:    "\t\tif false && !r.commitTracking.Load() {\n\t\t\t_ = r.finishCommitPrimary(s)\n\t\t}",
			TargetTest: "^TestRuntimeFinishCanceledContextStillDeliversToHookAndTail/StandaloneTailReceivesCanceledRecord$",
		},
		{
			Name:       "BugEnginePinSkipsPauseRecheck",
			File:       "runtime_stage.go",
			Anchor:     "paused := !counted || r.opPauseCount.Load() > 0",
			Replace:    "paused := !counted",
			TargetTest: "^TestRuntimePauseBeforeEnginePin$",
		},
		{
			Name:       "BugVisibleRecordRegistersWaiter",
			File:       "runtime_stage.go",
			Anchor:     "\tfor {\n\t\tif r.appliedLSN.Load() >= id.LSN {\n\t\t\treturn nil\n\t\t}",
			Replace:    "\tfor {",
			TargetTest: "^TestRuntimeVisibleRecordSkipsApplyWait$",
		},
		{
			Name:       "BugWithEnginePinnedFalseIgnoresWiping",
			File:       "runtime.go",
			Anchor:     "\t} else if r.opPauseCount.Load() > 0 || r.wiping.Load() {",
			Replace:    "\t} else if r.opPauseCount.Load() > 0 {",
			TargetTest: "^TestRuntimeWipeForInstallFastFailsConcurrentReads$",
		},
		{
			Name:       "BugListStagingTruncateClampsVolatileCommit",
			File:       "list_staging.go",
			Anchor:     "\teffective := max(afterLSN, s.minNonTruncatableLocked())\n\tif s.committedLSN > effective {\n\t\ts.committedLSN = effective\n\t}",
			Replace:    "\teffective := max(afterLSN, s.minNonTruncatableLocked(), s.committedLSN)",
			TargetTest: "^TestListStaging_TruncateProtectsCommittedAndApplied$",
		},
		{
			Name:       "BugListStagingOutcomeForIgnoresStageGen",
			File:       "list_staging.go",
			Anchor:     "func (s *ListStaging) OutcomeFor(id RecordID) (delivered bool, err error) {\n\tif !id.Valid() {\n\t\treturn false, nil\n\t}\n\ts.mu.Lock()\n\tdefer s.mu.Unlock()\n\tif out, ok := s.waiterOutcomes[id]; ok {\n\t\treturn true, out.err\n\t}\n\tnode, ok := s.outcomes[id]\n\tif !ok {\n\t\treturn false, nil\n\t}\n\treturn true, node.err\n}",
			Replace:    "func (s *ListStaging) OutcomeFor(id RecordID) (delivered bool, err error) {\n\tif !id.Valid() {\n\t\treturn false, nil\n\t}\n\ts.mu.Lock()\n\tdefer s.mu.Unlock()\n\tfor k, out := range s.waiterOutcomes {\n\t\tif k.LSN == id.LSN {\n\t\t\treturn true, out.err\n\t\t}\n\t}\n\tfor k, node := range s.outcomes {\n\t\tif k.LSN == id.LSN {\n\t\t\treturn true, node.err\n\t\t}\n\t}\n\treturn false, nil\n}",
			TargetTest: "^TestListStaging_RecordIDStrictMatchAcrossTruncateReuse$",
		},
		{
			Name:       "BugListStagingAdmitChargesAlreadyAppliedLSN",
			File:       "list_staging.go",
			Anchor:     "\t\tcase AdmitEngineRecord:\n\t\t\tif it.LSN > 0 && it.LSN <= appliedLSN {\n\t\t\t\t// Already covered by applied state; appendEntry skips duplicates\n\t\t\t\t// without charging staging budget.\n\t\t\t\tcontinue\n\t\t\t}",
			Replace:    "\t\tcase AdmitEngineRecord:\n\t\t\tif false && it.LSN > 0 && it.LSN <= appliedLSN {\n\t\t\t\tcontinue\n\t\t\t}",
			TargetTest: "^TestListStaging_AdmitBudgetsAndMixedControlBatches$",
		},
		{
			Name:       "BugListStagingApplyPopsFailedHead",
			File:       "list_staging.go",
			Anchor:     "\tif appliedThrough > s.appliedLSN {\n\t\ts.completeThroughLocked(appliedThrough, res.Outcomes)\n\t}",
			Replace:    "\tif appliedThrough > s.appliedLSN {\n\t\ts.completeThroughLocked(appliedThrough, res.Outcomes)\n\t} else if res.Err != nil {\n\t\ts.completeThroughLocked(batch[0].LSN, res.Outcomes)\n\t}",
			TargetTest: "^TestListStaging_ApplyPartialHeadAndRetrySemantics$",
		},
		{
			Name:       "BugListStagingAdmitIgnoresTruncateCostDrop",
			File:       "list_staging.go",
			Anchor:     "\t\tcase AdmitShardTruncate:\n\t\t\teffective := max(it.AnchorLSN, truncFloor)\n\t\t\tkept := simEntries[:0]\n\t\t\tvar nextBytes int64\n\t\t\tfor _, se := range simEntries {\n\t\t\t\tif se.lsn <= effective {\n\t\t\t\t\tkept = append(kept, se)\n\t\t\t\t\tnextBytes += se.cost\n\t\t\t\t}\n\t\t\t}\n\t\t\tsimEntries = kept\n\t\t\tsimBytes = nextBytes",
			Replace:    "\t\tcase AdmitShardTruncate:\n\t\t\t_ = max(it.AnchorLSN, truncFloor)",
			TargetTest: "^TestListStaging_AdmitBudgetsAndMixedControlBatches$",
		},
		{
			Name:       "BugListStagingEvictsActiveWaiterOutcome",
			File:       "list_staging.go",
			Anchor:     "\t\t\tif e.hasWaiter {\n\t\t\t\ts.waiterOutcomes[e.ID] = listOutcomeValue{value: val, err: err}\n\t\t\t} else {\n\t\t\t\ts.putOutcomeLocked(e.ID, val, err)\n\t\t\t}",
			Replace:    "\t\t\tif false && e.hasWaiter {\n\t\t\t\ts.waiterOutcomes[e.ID] = listOutcomeValue{value: val, err: err}\n\t\t\t} else {\n\t\t\t\ts.putOutcomeLocked(e.ID, val, err)\n\t\t\t}",
			TargetTest: "^TestListStaging5000ConcurrentWaitersNeverDropOutcomes$",
		},
		{
			Name:       "BugListStagingAddStagedSilentlyDropsBehindApplied",
			File:       "list_staging.go",
			Anchor:     "\tif lsn <= s.appliedLSN {\n\t\tif id.Valid() {\n\t\t\terr := fmt.Errorf(\"statestore/shard: ListStaging primary staged record %s <= appliedLSN %d: %w\",\n\t\t\t\tid, s.appliedLSN, wal.ErrNonMonotonicLSN)\n\t\t\tif InvariantsEnabled {\n\t\t\t\tpanic(err)\n\t\t\t}\n\t\t\treturn err\n\t\t}\n\t\t// Replicated/replayed record is already covered by applied state (e.g., duplicate replay).\n\t\treturn nil\n\t}",
			Replace:    "\tif lsn <= s.appliedLSN {\n\t\treturn nil\n\t}",
			TargetTest: "^TestListStagingAddStagedRejectsBehindApplied$",
		},
		{
			Name:       "BugRecordCommitBeforeRaiseC",
			File:       "runtime_stage.go",
			Anchor:     "\t\tr.advanceQuorumLSN(target)\n\t\traised = r.advanceCommittedLSN(target)\n\t\tif r.wal != nil && (r.commitTracking.Load() || !r.allowPrimaryApplyBeforeCommit) {\n\t\t\tif !durableRead {\n\t\t\t\tdurable = r.DurableLSN()\n\t\t\t}\n\t\t\tif recTarget := min(target, durable); recTarget > 0 {\n\t\t\t\tr.wal.RecordCommittedLSN(r.shardID, recTarget)\n\t\t\t}\n\t\t}",
			Replace:    "\t\tif r.wal != nil && (r.commitTracking.Load() || !r.allowPrimaryApplyBeforeCommit) {\n\t\t\tif !durableRead {\n\t\t\t\tdurable = r.DurableLSN()\n\t\t\t}\n\t\t\tif recTarget := min(target, durable); recTarget > 0 {\n\t\t\t\tr.wal.RecordCommittedLSN(r.shardID, recTarget)\n\t\t\t}\n\t\t}\n\t\tr.advanceQuorumLSN(target)\n\t\traised = r.advanceCommittedLSN(target)",
			TargetTest: "^TestRuntimeAdvanceCommitRaisesCBeforeWALRecordCommit$",
		},
		{
			Name:       "BugWaitCommittedRejectsAlreadyCommittedWhenUnhealthy",
			File:       "runtime_stage.go",
			Anchor:     "\tif lsn == 0 || r.committedLSN.Load() >= lsn {\n\t\treturn nil\n\t}",
			Replace:    "\tif err := r.UnhealthyError(); err != nil {\n\t\treturn err\n\t}\n\tif lsn == 0 || r.committedLSN.Load() >= lsn {\n\t\treturn nil\n\t}",
			TargetTest: "^TestRuntimeWaitCommittedAlreadyCommittedWhenUnhealthyAndSingleHealthCheck$",
		},
		{
			Name:       "BugCallerValidationSilentApplyStall",
			File:       "runtime_apply.go",
			Anchor:     "\t\t\tcase ClassCallerValidation:\n\t\t\t\tif r.appliedLSN.Load() < upTo {\n\t\t\t\t\tr.applyStalled.Store(true)\n\t\t\t\t}\n\t\t\t\treturn progressed, false, res.Err, nil",
			Replace:    "\t\t\tcase ClassCallerValidation:\n\t\t\t\treturn progressed, false, res.Err, nil",
			TargetTest: "^TestRuntimePersistentCallerValidationReportsApplyStalledWithoutSpinning$",
		},
		{
			Name:       "BugAdvanceCommitWakesWaitersBeforeApplier",
			File:       "runtime_stage.go",
			Anchor:     "\tif r.canBackgroundApply() {\n\t\tr.WakeApplier()\n\t}\n\tif raised {\n\t\tr.broadcastCommitWaiters()\n\t}",
			Replace:    "\tif raised {\n\t\tr.broadcastCommitWaiters()\n\t}\n\tif r.canBackgroundApply() {\n\t\tr.WakeApplier()\n\t}",
			TargetTest: "^TestRuntimeAdvanceCommitWakesApplierBeforeCommitWaiters$",
		},
		{
			Name:       "BugAbortSnapshotInstallSkipsResetGenBump",
			File:       "runtime_install.go",
			Anchor:     "func (r *Runtime) AbortSnapshotInstall() error {\n\tr.stageGen.Add(1)\n\tr.resetGen.Add(1)",
			Replace:    "func (r *Runtime) AbortSnapshotInstall() error {\n\tr.stageGen.Add(1)",
			TargetTest: "^TestRuntimeAbortSnapshotInstallBumpsResetGen$",
		},
		{
			Name:       "BugInstallPersistCommitBeforeCoordReset",
			File:       "runtime_install.go",
			Anchor:     "\tif r.wal != nil {\n\t\tif err := r.wal.AppendShardReset(r.shardID, term, snapLSN, prefixHash); err != nil {\n\t\t\tr.stageMu.Unlock()\n\t\t\tif Classify(err) == ClassFatalStorage {\n\t\t\t\tr.latchHealthErr(err)\n\t\t\t}\n\t\t\trollbackInstall()\n\t\t\treturn err\n\t\t}\n\t}",
			Replace:    "\tif r.wal != nil {\n\t\tif err := r.wal.AppendShardReset(r.shardID, term, snapLSN, prefixHash); err != nil {\n\t\t\tr.stageMu.Unlock()\n\t\t\tif Classify(err) == ClassFatalStorage {\n\t\t\t\tr.latchHealthErr(err)\n\t\t\t}\n\t\t\trollbackInstall()\n\t\t\treturn err\n\t\t}\n\t\tif snapLSN > 0 {\n\t\t\t_ = r.wal.PersistCommittedLSN(r.shardID, snapLSN)\n\t\t}\n\t}",
			TargetTest: "^TestRuntimeInstallTailOrderAndRNeverExceedsKPlus1$",
		},
		{
			Name:       "BugInstallPublishesRBeforeK",
			File:       "runtime_install.go",
			Anchor:     "\tr.quorumLSN.Store(snapLSN)\n\tr.committedLSN.Store(snapLSN)\n\tr.persistedLSN.Store(snapLSN)\n\tr.checkpointLSN.Store(snapLSN)\n\tr.replayStart.Store(newFloor)",
			Replace:    "\tr.replayStart.Store(newFloor)\n\tr.quorumLSN.Store(snapLSN)\n\tr.committedLSN.Store(snapLSN)\n\tr.persistedLSN.Store(snapLSN)",
			TargetTest: "^TestRuntimeInstallTailOrderAndRNeverExceedsKPlus1$",
		},
		{
			Name:       "BugFollowerPrimaryPreCommitBypassesAC",
			File:       "watermarks.go",
			Anchor:     "\tif w.PrimaryPreCommit && w.Primary {",
			Replace:    "\tif w.PrimaryPreCommit {",
			TargetTest: "^TestRuntimePreCommitWatermarkContract$",
		},
		{
			Name:       "BugRuntimeExposesPrimaryPreCommitOnFollower",
			File:       "runtime.go",
			Anchor:     "\t\tPrimaryPreCommit:          r.allowPrimaryApplyBeforeCommit && primary,",
			Replace:    "\t\tPrimaryPreCommit:          r.allowPrimaryApplyBeforeCommit,",
			TargetTest: "^TestRuntimePreCommitWatermarkContract$",
		},
		{
			Name:       "BugTruncateSkipsSuffixAlreadyApplied",
			File:       "runtime_follower.go",
			Anchor:     "\tif r.allowPrimaryApplyBeforeCommit {\n\t\tif applied := r.appliedLSN.Load(); anchorLSN < applied {",
			Replace:    "\tif false && r.allowPrimaryApplyBeforeCommit {\n\t\tif applied := r.appliedLSN.Load(); anchorLSN < applied {",
			TargetTest: "^TestRuntimePreCommitTruncateAndRebuildFromWAL/TruncateReturnsErrSuffixAlreadyAppliedOnDemotedPrimary$",
		},
		{
			Name:       "BugRebuildFromWALIgnoresPersistedFloor",
			File:       "runtime_follower.go",
			Anchor:     "\t\tif floor > maxLSN {\n\t\t\treturn refuseRollbackLocked(fmt.Sprintf(\"non-rollbackable lsn %d exceeds rollback lsn %d\", floor, maxLSN))\n\t\t}",
			Replace:    "\t\tif false && floor > maxLSN {\n\t\t\treturn refuseRollbackLocked(fmt.Sprintf(\"non-rollbackable lsn %d exceeds rollback lsn %d\", floor, maxLSN))\n\t\t}",
			TargetTest: "^TestRuntimePreCommitTruncateAndRebuildFromWAL/RebuildFromWALRefusesBelowPersistedWritesMarkerAndForgetsShard$",
		},
		{
			Name:       "BugUnfenceFollowerAllowsAppliedAheadOfCommitted",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif r.allowPrimaryApplyBeforeCommit {\n\t\t\tif applied, committed := r.appliedLSN.Load(), r.committedLSN.Load(); applied > committed {\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\treturn fmt.Errorf(\"%w: shard %d cannot unfence follower with applied lsn %d > committed lsn %d\",\n\t\t\t\t\tErrSuffixAlreadyApplied, r.shardID, applied, committed)\n\t\t\t}\n\t\t}",
			Replace:    "\t\tif false && r.allowPrimaryApplyBeforeCommit {\n\t\t\tif applied, committed := r.appliedLSN.Load(), r.committedLSN.Load(); applied > committed {\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\treturn fmt.Errorf(\"%w: shard %d cannot unfence follower with applied lsn %d > committed lsn %d\",\n\t\t\t\t\tErrSuffixAlreadyApplied, r.shardID, applied, committed)\n\t\t\t}\n\t\t}",
			TargetTest: "^TestRuntimePreCommitUnfenceFollowerRefusesAppliedAheadOfCommitted$",
		},
		{
			Name:       "BugFollowerRebuildReplaysUncommittedIntoDRAM",
			File:       "runtime_follower.go",
			Anchor:     "\tfollowerMode := r.replicaOnly.Load() || r.followerRebuildDepth.Load() > 0 || !r.allowPrimaryApplyBeforeCommit",
			Replace:    "\tfollowerMode := false",
			TargetTest: "^TestRuntimeFollowerRebuildFromWALPreservesUncommittedStaging$",
		},
		{
			Name:       "BugFollowerRebuildSkipsRestagingUncommitted",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\tcase r.recordType:\n\t\t\t\tif addErr := staging.Add(rec.LSN, rec.Payload); addErr != nil {\n\t\t\t\t\treturn refuseRollbackLocked(fmt.Sprintf(\"re-stage uncommitted lsn %d: %v\", rec.LSN, addErr))\n\t\t\t\t}",
			Replace:    "\t\t\tcase r.recordType:\n\t\t\t\t_ = rec.Payload",
			TargetTest: "^TestRuntimeFollowerRebuildFromWALPreservesUncommittedStaging$",
		},
		{
			Name:       "BugRebuildDoesNotBlockConcurrentUnfence",
			File:       "runtime_fence.go",
			Anchor:     "\tfor r.escalating || r.rebuilding {",
			Replace:    "\tfor r.escalating {",
			TargetTest: "^TestRuntimeRebuildFromWALBlocksConcurrentUnfenceAndStage$",
		},
		{
			Name:       "BugRebuildDoesNotBlockConcurrentStage",
			File:       "runtime_stage.go",
			Anchor:     "\tif r.fenced.Load() || r.rebuildingFlag.Load() {\n\t\tr.stageMu.RUnlock()\n\t\treturn Staged{}, ErrFenced\n\t}",
			Replace:    "\tif r.fenced.Load() {\n\t\tr.stageMu.RUnlock()\n\t\treturn Staged{}, ErrFenced\n\t}",
			TargetTest: "^TestRuntimeRebuildFromWALBlocksConcurrentUnfenceAndStage$",
		},
		{
			Name:       "BugWaitCommittedFailsOnFollowerTermBump",
			File:       "runtime_stage.go",
			Anchor:     "\treturn r.waitCommittedWithResetGen(ctx, lsn, false, 0, 0, true, r.resetGen.Load())",
			Replace:    "\treturn r.waitCommittedWithResetGen(ctx, lsn, true, r.stageGen.Load(), r.term.Load(), true, r.resetGen.Load())",
			TargetTest: "^TestRuntimeWaitCommittedFollowerTermBumpAndPrimaryTruncate/FollowerWaitCommittedSucceedsAcrossTermBump$",
		},
		{
			Name:       "BugSetTermSkipsBroadcastCommitWaiters",
			File:       "runtime.go",
			Anchor:     "func (r *Runtime) SetTerm(term uint64) {\n\tif r.term.Swap(term) != term {\n\t\tr.broadcastCommitWaiters()\n\t\tr.broadcastApplyWaiters()\n\t}\n}",
			Replace:    "func (r *Runtime) SetTerm(term uint64) {\n\tr.term.Store(term)\n}",
			TargetTest: "^TestRuntimeWaitCommittedFollowerTermBumpAndPrimaryTruncate/SetTermWakesFinishCommitWaiterPromptly$",
		},
		{
			Name:       "BugPrimaryPreCommitFinishSkipsWaitCommitWithHook",
			File:       "runtime_stage.go",
			Anchor:     "\t\tneedWaitCommit := r.visibilityMode != VisibilityPrimaryPreCommit ||\n\t\t\thook == nil ||\n\t\t\tr.hookDetaching.Load() ||\n\t\t\t!r.hasHook.Load() ||\n\t\t\tr.getReplicationHook() == nil ||\n\t\t\tr.getReadCommitWaiter() != nil ||\n\t\t\tr.walCoord != nil ||\n\t\t\t(r.wal != nil && r.DurableLSN() < s.ID.LSN)",
			Replace:    "\t\tneedWaitCommit := r.visibilityMode != VisibilityPrimaryPreCommit || hook == nil",
			TargetTest: "^TestRuntimePrimaryPreCommitFinishNeverAcksUncommittedOnHookDetachOrBuffered$",
		},
		{
			Name:       "BugPrimaryPreCommitFinishSkipsWaitWithoutHook",
			File:       "runtime_stage.go",
			Anchor:     "\t\tneedWaitCommit := r.visibilityMode != VisibilityPrimaryPreCommit ||\n\t\t\thook == nil ||\n\t\t\tr.hookDetaching.Load() ||\n\t\t\t!r.hasHook.Load() ||\n\t\t\tr.getReplicationHook() == nil ||\n\t\t\tr.getReadCommitWaiter() != nil ||\n\t\t\tr.walCoord != nil ||\n\t\t\t(r.wal != nil && r.DurableLSN() < s.ID.LSN)",
			Replace:    "\t\tneedWaitCommit := r.visibilityMode != VisibilityPrimaryPreCommit || r.walCoord != nil",
			TargetTest: "^TestRuntimePrimaryPreCommitFinishNeverAcksUncommittedOnHookDetachOrBuffered/NoHookNeverAcks$",
		},
		{
			Name:       "BugFinishAcksWhenHookReturnsBeforeCommit",
			File:       "runtime_stage.go",
			Anchor:     "\t\t} else if c := r.committedLSN.Load(); c < s.ID.LSN {",
			Replace:    "\t\t} else if c := r.committedLSN.Load(); false && c < s.ID.LSN {",
			TargetTest: "^TestRuntimePrimaryPreCommitFinishNeverAcksUncommittedOnHookDetachOrBuffered/HookReturningNilWithoutCommitIsOutcomeUnknown$",
		},
		{
			Name:       "BugPrimaryPreCommitOutcomeKnownIgnoresCommit",
			File:       "runtime_stage.go",
			Anchor:     "\t\tif r.committedLSN.Load() < s.ID.LSN {\n\t\t\treturn false, nil\n\t\t}\n\t\treturn true, nil",
			Replace:    "\t\treturn true, nil",
			TargetTest: "^TestRuntimePrimaryPreCommitFinishNeverAcksUncommittedOnHookDetachOrBuffered/FenceBeforeCommitIsOutcomeUnknown$",
		},
		{
			Name:       "BugNoWALStageAdvancesDurableBeforeHook",
			File:       "runtime_stage.go",
			Anchor:     "\t\tlsn := r.stagedLSN.Add(1)\n\t\tid := RecordID{Term: term, LSN: lsn, StageGen: gen}",
			Replace:    "\t\tlsn := r.stagedLSN.Add(1)\n\t\tr.advanceWALLastLSN(lsn)\n\t\tid := RecordID{Term: term, LSN: lsn, StageGen: gen}",
			TargetTest: "^TestRuntimeNoWALFailedStageHookKeepsDurableLSN$",
		},
		{
			Name:       "BugPreCommitUnfenceFloorIgnoresStagedTail",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif r.allowPrimaryApplyBeforeCommit && (r.fenced.Load() || wasFollower) {",
			Replace:    "\t\tif false && r.allowPrimaryApplyBeforeCommit && (r.fenced.Load() || wasFollower) {",
			TargetTest: "^TestRuntimePreCommitUnfenceWaitsForStagedReplicatedTail$",
		},
		{
			Name:       "BugKeepReplayReclaimsSharedWAL",
			File:       "runtime_reclaim.go",
			Anchor:     "\tif !r.ownWAL || r.wal == nil {\n\t\treturn 0, nil\n\t}",
			Replace:    "\tif r.walCoord != nil || r.wal == nil {\n\t\treturn 0, nil\n\t}",
			TargetTest: "^TestRuntimeReclaimWithKeepReplaySkipsSharedWAL$",
		},
		{
			Name:       "BugTruncateWALNoFloor",
			File:       "runtime_follower.go",
			Anchor:     "\tif targetLSN < floor {",
			Replace:    "\tif false && targetLSN < floor {",
			TargetTest: "^TestRuntimePreCommitTruncateWALRefusesBelowFloor$",
		},
		{
			Name:       "BugTruncateWALNoGenBump",
			File:       "runtime_follower.go",
			Anchor:     "\tr.resetGen.Add(1)\n\tr.stageGen.Add(1)\n\tif r.wal != nil {\n\t\tif r.walCoord != nil {\n\t\t\tr.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(targetLSN))",
			Replace:    "\tif r.wal != nil {\n\t\tif r.walCoord != nil {\n\t\t\tr.walCoord.ClampShardCheckpoint(r.shardID, nextFloorLSN(targetLSN))",
			TargetTest: "^TestRuntimePreCommitTruncateWALBumpsGens$",
		},
		{
			Name:       "BugRebuildNoAnchorRefusal",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\t\tif needWALTruncate && !haveAnchor {\n\t\t\t\t\treturn refuseRollbackLocked",
			Replace:    "\t\t\t\tif false && needWALTruncate && !haveAnchor {\n\t\t\t\t\treturn refuseRollbackLocked",
			TargetTest: "^TestRuntimePreCommitRebuildRefusesWithoutAnchor$",
		},
		{
			Name:       "BugRebuildEffectiveCapIgnoresDurable",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\teffectiveCap = min(maxLSN, r.DurableLSN())",
			Replace:    "\t\t\teffectiveCap = maxLSN",
			TargetTest: "^TestRuntimePreCommitRebuildStopsAtDurableTip$",
		},
		{
			Name:       "BugRebuildCallbackErrorNoLatch",
			File:       "runtime_follower.go",
			Anchor:     "\t\t\tr.unfenceMu.Lock()\n\t\t\tr.latchNeedsCatchupAndFenceLocked()\n\t\t\tr.unfenceMu.Unlock()\n\t\t\tr.broadcastCommitWaiters()\n\t\t\tr.broadcastApplyWaiters()\n\t\t\tif ms, ok := r.engine.(InstallMarkerStore); ok {\n\t\t\t\tif mErr := ms.WriteInstallMarker(); mErr != nil {\n\t\t\t\t\tr.log().Warn(\"shard: write install marker failed after rebuild callback error\"",
			Replace:    "\t\t\tif ms, ok := r.engine.(InstallMarkerStore); ok {\n\t\t\t\tif mErr := ms.WriteInstallMarker(); mErr != nil {\n\t\t\t\t\tr.log().Warn(\"shard: write install marker failed after rebuild callback error\"",
			TargetTest: "^TestRuntimePreCommitRebuildCallbackErrorLatchesNeedsCatchup$",
		},
		{
			Name:       "BugAdvancePrimaryAppliedNoAssert",
			File:       "runtime.go",
			Anchor:     "\tif r.advanceAppliedLSN(lsn) {\n\t\tr.broadcastApplyWaiters()\n\t\tr.markDirty()\n\t\tr.assertLSNOrder()\n\t}",
			Replace:    "\tif r.advanceAppliedLSN(lsn) {\n\t\tr.markDirty()\n\t}",
			TargetTest: "^TestRuntimePreCommitAdvancePrimaryAppliedLSNChecksOrder$",
		},
		{
			Name:       "BugInstallRollbackSkipsObserverHook",
			File:       "runtime_install.go",
			Anchor:     "\t\tr.quorumLSN.Store(0)\n\t\tif obs, ok := r.engine.(installRollbackObserver); ok {\n\t\t\tobs.OnInstallRollback()\n\t\t}\n\t\tr.broadcastCommitWaiters()",
			Replace:    "\t\tr.quorumLSN.Store(0)\n\t\tif obs, ok := r.engine.(installRollbackObserver); false && ok {\n\t\t\tobs.OnInstallRollback()\n\t\t}\n\t\tr.broadcastCommitWaiters()",
			TargetTest: "^TestRuntimeResetFromSnapshotInvokesOnInstallRollback$",
		},
		{
			Name:       "BugRecoverOnOpenDropsUnexpectedRecordType",
			File:       "runtime_recover.go",
			Anchor:     "\t\t\tdefault:\n\t\t\t\treturn fmt.Errorf(\"%w: shard %d unexpected WAL record type %s (expected %s) at lsn %d\",\n\t\t\t\t\twal.ErrInvalidRecord, r.shardID, rec.Type, r.recordType, rec.LSN)",
			Replace:    "\t\t\tdefault:\n\t\t\t\tstaging.SetLastLSN(rec.LSN)",
			TargetTest: "^TestRuntimeRecoverOnOpenRejectsUnexpectedRecordType$",
		},
		{
			Name:       "BugRebuildReplayIgnoresCommitDuringReplay",
			File:       "runtime_follower.go",
			Anchor:     "\t\tnewA = min(newC, replayTarget)",
			Replace:    "\t\tnewA = newC",
			TargetTest: "^TestRebuildFromWALCommitDuringReplayKeepsRecord$",
		},
		{
			Name:       "BugRebuildStagingResetDropsConcurrentCommit",
			File:       "runtime_follower.go",
			Anchor:     "\tif c := r.committedLSN.Load(); c > min(newA, newC) {",
			Replace:    "\tif c := newC; c > min(newA, newC) {",
			TargetTest: "^TestRebuildFromWALCommitBeforeStagingResetKeepsApplying$",
		},
		{
			Name:       "BugUnfenceFromFollowerFloorIgnoresStagedTail",
			File:       "runtime_fence.go",
			Anchor:     "(r.fenced.Load() || wasFollower) {",
			Replace:    "(r.fenced.Load()) {",
			TargetTest: "^TestUnfenceFromFollowerWaitsForStagedRecords$",
		},
		{
			Name:       "BugRedundantUnfenceLowersFloor",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif wasOpenPrimary {",
			Replace:    "\t\tif false && wasOpenPrimary {",
			TargetTest: "^TestRedundantUnfenceKeepsFloor$",
		},
		{
			Name:       "BugSetTermSkipsBroadcastApplyWaiters",
			File:       "runtime.go",
			Anchor:     "\t\tr.broadcastCommitWaiters()\n\t\tr.broadcastApplyWaiters()\n\t}\n}\n\n// StageGen",
			Replace:    "\t\tr.broadcastCommitWaiters()\n\t}\n}\n\n// StageGen",
			TargetTest: "^TestSetTermWakesApplyWaiter$",
		},
		{
			Name:       "BugBufferedPrimaryCommitAboveStaged",
			File:       "runtime_stage.go",
			Anchor:     "\tif !buffered || target > r.stagedLSN.Load() {",
			Replace:    "\tif !buffered {",
			TargetTest: "^TestRuntimeBufferedPrimaryCommitCapAndStageMuLowering/BufferedCommitCapAndRecordDurableCommit$",
		},
		{
			Name:       "BugBufferedPrimarySkipsRecordDurableCommit",
			File:       "runtime_stage.go",
			Anchor:     "\t\t\tif !durableRead {\n\t\t\t\tdurable = r.DurableLSN()\n\t\t\t}",
			Replace:    "\t\t\t_ = durableRead",
			TargetTest: "^TestRuntimeBufferedPrimaryCommitCapAndStageMuLowering/BufferedCommitCapAndRecordDurableCommit$",
		},
		{
			Name:       "BugTruncateLowersStagedLSNAfterStageMuUnlock",
			File:       "runtime_follower.go",
			Anchor:     "\tif r.stagedLSN.Load() > anchorLSN {\n\t\tr.stagedLSN.Store(anchorLSN)\n\t}\n\tif r.quorumLSN.Load() > anchorLSN {\n\t\tr.quorumLSN.Store(anchorLSN)\n\t}\n\tif r.unfenceFloor.Load() > anchorLSN {\n\t\tr.unfenceFloor.Store(anchorLSN)\n\t}\n\tif curF := r.reclaimFloor.Load(); curF > nextFloorLSN(anchorLSN) {\n\t\tr.reclaimFloor.Store(nextFloorLSN(anchorLSN))\n\t}\n\tr.stageMu.Unlock()\n\n\tr.engine.Staging().Truncate(anchorLSN)",
			Replace:    "\tif r.quorumLSN.Load() > anchorLSN {\n\t\tr.quorumLSN.Store(anchorLSN)\n\t}\n\tif r.unfenceFloor.Load() > anchorLSN {\n\t\tr.unfenceFloor.Store(anchorLSN)\n\t}\n\tif curF := r.reclaimFloor.Load(); curF > nextFloorLSN(anchorLSN) {\n\t\tr.reclaimFloor.Store(nextFloorLSN(anchorLSN))\n\t}\n\tr.stageMu.Unlock()\n\n\tr.engine.Staging().Truncate(anchorLSN)\n\tif r.stagedLSN.Load() > anchorLSN {\n\t\tr.stagedLSN.Store(anchorLSN)\n\t}",
			TargetTest: "^TestRuntimeBufferedPrimaryCommitCapAndStageMuLowering/StagedLSNLoweringOccursBeforeStageMuUnlock$",
		},
		{
			Name:       "BugUnfenceIgnoresPrimaryUnfenceGuard",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif guard, ok := r.engine.(primaryUnfenceGuard); ok {\n\t\t\tif err := guard.CanUnfencePrimary(r.walLastLSN.Load()); err != nil {\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\treturn err\n\t\t\t}\n\t\t}",
			Replace:    "\t\tif guard, ok := r.engine.(primaryUnfenceGuard); false && ok {\n\t\t\tif err := guard.CanUnfencePrimary(r.walLastLSN.Load()); err != nil {\n\t\t\t\tr.unfenceMu.Unlock()\n\t\t\t\treturn err\n\t\t\t}\n\t\t}",
			TargetTest: "^TestRuntimeUnfenceGuardOrderingAndTermWakeups/PrimaryUnfenceGuardRejectsUntilWALCatchesUp$",
		},
		{
			Name:       "BugUnfenceClearsRoleBeforeTermAndFloor",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tr.unfenceFloor.Store(floor)\n\t\tsim.BuggifyYield(\"shard.unfence.primary_before_clear_role\")\n\t\tr.replicaOnly.Store(false)",
			Replace:    "\t\tr.replicaOnly.Store(false)\n\t\tsim.BuggifyYield(\"shard.unfence.primary_before_clear_role\")\n\t\tif newTerm > 0 {\n\t\t\tr.term.Store(newTerm)\n\t\t}\n\t\tr.unfenceFloor.Store(floor)",
			TargetTest: "^TestRuntimeUnfenceGuardOrderingAndTermWakeups/UnfenceStoresTermAndFloorBeforeClearingReplicaOnly$",
		},
		{
			Name:       "BugUnfenceTermBumpSkipsBroadcastWaiters",
			File:       "runtime_fence.go",
			Anchor:     "\t\tif newTerm > 0 && newTerm != prevTerm {\n\t\t\tr.broadcastCommitWaiters()\n\t\t\tr.broadcastApplyWaiters()\n\t\t}\n\n\t\tsim.BuggifyYield(\"shard.unfence.before_primary\")",
			Replace:    "\t\t_ = prevTerm\n\n\t\tsim.BuggifyYield(\"shard.unfence.before_primary\")",
			TargetTest: "^TestRuntimeUnfenceGuardOrderingAndTermWakeups/UnfenceAndUnfenceFollowerWakeTermWaitersOnTermBump$",
		},
		{
			Name:       "BugFinishPreCommitSkipsReadCommitWaiter",
			File:       "runtime_stage.go",
			Anchor:     "\t\t\tr.getReadCommitWaiter() != nil ||\n",
			Replace:    "",
			TargetTest: "^TestRuntimeFinishPrimaryPreCommitWithHookAndReadCommitWaiter$",
		},
		{
			Name:       "BugFinishWaitLocalSkipsBuggifyYield",
			File:       "runtime_stage.go",
			Anchor:     "\tobserved := r.getTraceSink() != nil || sim.BuggifyEnabled() || !r.isBufferedPrimaryWAL()",
			Replace:    "\tobserved := r.getTraceSink() != nil || !r.isBufferedPrimaryWAL()",
			TargetTest: "^TestRuntimeFinishWaitLocalBuggifyYieldOnBufferedPrimary$",
		},
		{
			Name:       "BugAppendTermBarrierSkipsBroadcastApplyWaiters",
			File:       "runtime_follower.go",
			Anchor:     "\t\tr.advanceWALLastLSN(lsn)\n\t\tr.broadcastCommitWaiters()\n\t\tr.broadcastApplyWaiters()",
			Replace:    "\t\tr.advanceWALLastLSN(lsn)\n\t\tr.broadcastCommitWaiters()",
			TargetTest: "^TestRuntimeTermUpdateWakesApplyWaiterAcrossPaths/AppendTermBarrierWithWAL$",
		},
		{
			Name:       "BugAppendReplicatedSkipsBroadcastApplyWaiters",
			File:       "runtime_follower.go",
			Anchor:     "\tif termUpdated {\n\t\tr.broadcastCommitWaiters()\n\t\tr.broadcastApplyWaiters()\n\t}\n\n\tr.emitTrace(\"shard.follower.after_wal\"",
			Replace:    "\tif termUpdated {\n\t\tr.broadcastCommitWaiters()\n\t}\n\n\tr.emitTrace(\"shard.follower.after_wal\"",
			TargetTest: "^TestRuntimeTermUpdateWakesApplyWaiterAcrossPaths/AppendReplicatedTermBump$",
		},
		{
			Name:       "BugApplyLocalWALSkipsBroadcastApplyWaiters",
			File:       "runtime_follower.go",
			Anchor:     "\tif termUpdated {\n\t\tr.broadcastCommitWaiters()\n\t\tr.broadcastApplyWaiters()\n\t}\n\treturn nil\n}",
			Replace:    "\tif termUpdated {\n\t\tr.broadcastCommitWaiters()\n\t}\n\treturn nil\n}",
			TargetTest: "^TestRuntimeTermUpdateWakesApplyWaiterAcrossPaths/ApplyLocalWALRecordsTermBump$",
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
