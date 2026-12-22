package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type runEngineMutant struct {
	Name string
	// File is relative to this package.  a mutant can change a file in another
	// package, such as ../../shard/runtime.go, that this package builds with.
	File       string
	Anchor     string
	Replace    string
	TargetTest string
	// BugCfg names the cluster/spec/RunPipeline_Bug*.cfg model whose bug the
	// mutant puts in the Go code.  empty when no model has the bug.
	BugCfg string
	// Also lists more edits.  a mutant needs them when two checks guard the
	// same property and removing one leaves the test passing.
	Also []runEngineEdit
}

type runEngineEdit struct {
	// File is relative to this package.  empty means the mutant's File.
	File    string
	Anchor  string
	Replace string
}

// runPipelineBugCfgsCoveredElsewhere lists RunPipeline Bug cfgs whose Go
// mutant is in the mutant runner of another package.  the value names that
// mutant.
var runPipelineBugCfgsCoveredElsewhere = map[string]string{}

type runEngineGoOverlay struct {
	Replace map[string]string `json:"Replace"`
}

func runEnginePkgDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}

// TestRunEngineReplicationMutants verifies via `go test -overlay` that our
// adversarial tests genuinely kill high-value behavioral regressions in the
// *shard.Runtime-backed Run engine (health latch, follower ListStaging A<=C,
// WipeForInstall non-blocking reads/lock release, and VerifyCut ordering).
//
// Each mutant asserts:
//  1. Its source anchor matches EXACTLY ONCE (stale anchors fail loudly).
//  2. The mutated package compiles cleanly (no "[build failed]" or "[setup failed]").
//  3. The targeted test fails cleanly with "--- FAIL:" (never timing out).
//
// every cluster/spec/RunPipeline_Bug*.cfg must have a mutant here or an entry
// in runPipelineBugCfgsCoveredElsewhere.  a model bug with no Go mutant shows
// nothing about the Go code.
func TestRunEngineReplicationMutants(t *testing.T) {
	pkgDir := runEnginePkgDir(t)

	mutants := []runEngineMutant{
		{
			Name:       "BugFatalColdReadDoesNotLatchHealth",
			File:       "replication.go",
			Anchor:     "func (e *Engine) coldReadMetadata(loc cold.ColdLoc) (*cold.ColdMeta, error) {\n\tstart := e.clock.MonoNow()\n\tmeta, err := e.cold.ReadMetadata(loc)\n\te.recordDurationUS(&e.coldReadLatency, start)\n\tif err != nil {\n\t\te.recordReadError(err)\n\t}\n\treturn meta, err\n}",
			Replace:    "func (e *Engine) coldReadMetadata(loc cold.ColdLoc) (*cold.ColdMeta, error) {\n\tstart := e.clock.MonoNow()\n\tmeta, err := e.cold.ReadMetadata(loc)\n\te.recordDurationUS(&e.coldReadLatency, start)\n\treturn meta, err\n}",
			TargetTest: "^TestFatalColdReadLatchesHealthUntilInstall/LocalColdReadErrorLatchesUntilCompletedInstall$",
		},
		{
			Name:       "BugFlushRunIgnoresHealthLatch",
			File:       "tiering.go",
			Anchor:     "func (e *Engine) FlushRun(runID ulid.ULID) error {\n\tif err := e.UnhealthyError(); err != nil {\n\t\treturn err\n\t}\n\thint := uint32(e.index.SprigFor(runID))\n\te.lifecycleMu.RLock(hint)\n\tdefer e.lifecycleMu.RUnlock(hint)\n\tif e.closed.Load() {\n\t\treturn ErrEngineClosed\n\t}\n\tif err := e.UnhealthyError(); err != nil {\n\t\treturn err\n\t}",
			Replace:    "func (e *Engine) FlushRun(runID ulid.ULID) error {\n\thint := uint32(e.index.SprigFor(runID))\n\te.lifecycleMu.RLock(hint)\n\tdefer e.lifecycleMu.RUnlock(hint)\n\tif e.closed.Load() {\n\t\treturn ErrEngineClosed\n\t}",
			TargetTest: "^TestFatalColdReadLatchesHealthUntilInstall/LocalColdReadErrorLatchesUntilCompletedInstall$",
		},
		{
			Name:       "BugInstallCompleteDoesNotClearColdHalt",
			File:       "shard_adapter.go",
			Anchor:     "\tif e.cold != nil {\n\t\te.cold.ClearHaltOnInstallComplete()\n\t}",
			Replace:    "\t// mutant: forget to clear local cold halt after completed install",
			TargetTest: "^TestFatalCheckpointAndReclaimLatchHealthNoRetry$",
		},
		{
			Name:       "BugFollowerApplyIgnoresLeaderCommitCap",
			File:       "replication.go",
			Anchor:     "\tif leaderCommittedLSN > 0 {\n\t\ttarget := min(leaderCommittedLSN, e.rt.DurableLSN())",
			Replace:    "\tif leaderCommittedLSN > 0 {\n\t\ttarget := e.rt.DurableLSN()",
			TargetTest: "^TestFollowerListStagingEnforcesALessOrEqualC$",
			BugCfg:     "RunPipeline_BugFollowerApplyUncommitted.cfg",
		},
		{
			Name:       "BugIsWipingOrInstallingAlwaysFalse",
			File:       "engine.go",
			Anchor:     "func (e *Engine) isWipingOrInstalling() bool {\n\treturn e.rt != nil && (e.rt.Wiping() || e.rt.Installing())\n}",
			Replace:    "func (e *Engine) isWipingOrInstalling() bool {\n\treturn false\n}",
			TargetTest: "^TestWipeForInstallFastFailsConcurrentReads$",
			Also: []runEngineEdit{
				{
					Anchor:  "\tif e.isWipingOrInstalling() || (e.cold != nil && e.cold.Wiped()) {\n\t\treturn ErrFenced\n\t}\n\treturn nil\n}\n\nfunc (e *Engine) signalColdClosing() {",
					Replace: "\tif e.isWipingOrInstalling() {\n\t\treturn ErrFenced\n\t}\n\treturn nil\n}\n\nfunc (e *Engine) signalColdClosing() {",
				},
			},
		},
		{
			Name:       "BugWipeForInstallLocksLifecycleAcrossColdWipe",
			File:       "shard_adapter.go",
			Anchor:     "\te.lifecycleMu.UnlockAll()\n\n\tsim.BuggifyYield(\"record.install.during_wipe\")\n\tif err := e.removeRunSnapshotCut(); err != nil {\n\t\treturn err\n\t}\n\tif err := a.removeRunCheckpoint(); err != nil {\n\t\treturn err\n\t}\n\tif e.cold != nil {\n\t\treturn e.cold.WipeForInstall()\n\t}\n\treturn nil",
			Replace:    "\tdefer e.lifecycleMu.UnlockAll()\n\n\tsim.BuggifyYield(\"record.install.during_wipe\")\n\tif err := e.removeRunSnapshotCut(); err != nil {\n\t\treturn err\n\t}\n\tif err := a.removeRunCheckpoint(); err != nil {\n\t\treturn err\n\t}\n\tif e.cold != nil {\n\t\treturn e.cold.WipeForInstall()\n\t}\n\treturn nil",
			TargetTest: "^TestWipeForInstallFastFailsConcurrentReads$",
		},
		{
			Name:       "BugApplyReplicatedIgnoresHealthLatch",
			File:       "replication.go",
			Anchor:     "func (e *Engine) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {\n\tif e.closed.Load() || e.rt == nil {\n\t\treturn ErrEngineClosed\n\t}\n\tif e.rt.Installing() {\n\t\treturn ErrFenced\n\t}\n\tif err := e.rt.UnhealthyError(); err != nil {\n\t\treturn err\n\t}",
			Replace:    "func (e *Engine) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {\n\tif e.closed.Load() || e.rt == nil {\n\t\treturn ErrEngineClosed\n\t}\n\tif e.rt.Installing() {\n\t\treturn ErrFenced\n\t}",
			TargetTest: "^TestFatalColdReadLatchesHealthUntilInstall/LocalColdReadErrorLatchesUntilCompletedInstall$",
		},
		{
			Name:       "BugVerifyCutAllowsUnsealedColdBlocks",
			File:       "replication.go",
			Anchor:     "\tif stats.UncommittedOrFreeBlocks > 0 {\n\t\treturn fmt.Errorf(\"engine: installed cold snapshot contains %d corrupt or uncommitted block(s): %w\",\n\t\t\tstats.UncommittedOrFreeBlocks, cold.ErrCorruptData)\n\t}",
			Replace:    "\tif false && stats.UncommittedOrFreeBlocks > 0 {\n\t\treturn fmt.Errorf(\"engine: installed cold snapshot contains %d corrupt or uncommitted block(s): %w\",\n\t\t\tstats.UncommittedOrFreeBlocks, cold.ErrCorruptData)\n\t}",
			TargetTest: "^TestVerifyCutAndPrefixHashRejectBeforeResetOrMarkerRemoval$",
			BugCfg:     "RunPipeline_BugSkipInstallVerifyCut.cfg",
		},
		{
			Name:       "BugPinCatchupSkipsWALPin",
			File:       "replication.go",
			Anchor:     "\tunpinWAL := e.rt.PinWAL(pinLSN)",
			Replace:    "\t_ = pinLSN\n\tvar unpinWAL func()",
			TargetTest: "^TestPinCatchupSnapshotPinsWAL$",
			BugCfg:     "RunPipeline_BugMissingWALPin.cfg",
		},
		{
			Name:       "BugVerifyCutIgnoresZeroPrefixHash",
			File:       "replication.go",
			Anchor:     "\tif snapLSN > 0 && prefixHash == 0 {\n\t\treturn fmt.Errorf(\"engine: shard %d snapshot reset at lsn %d missing PrefixHash: %w\",\n\t\t\te.shardID, snapLSN, wal.ErrPrefixHashMismatch)\n\t}",
			Replace:    "\tif false && snapLSN > 0 && prefixHash == 0 {\n\t\treturn fmt.Errorf(\"engine: shard %d snapshot reset at lsn %d missing PrefixHash: %w\",\n\t\t\te.shardID, snapLSN, wal.ErrPrefixHashMismatch)\n\t}",
			TargetTest: "^TestVerifyCutAndPrefixHashRejectBeforeResetOrMarkerRemoval$",
			BugCfg:     "RunPipeline_BugSkipInstallPrefixHash.cfg",
		},
		{
			Name:       "BugDeleteReclaimHookIgnoresSameGeneration",
			File:       "engine.go",
			Anchor:     "\tif wasLive && oldHandle != InvalidHandle && hasHook && sameGeneration {\n\t\te.invokeReclaimHook(preFinishAlloc, hint, id, gen, delLSN, oldHandle)\n\t}",
			Replace:    "\tif wasLive && oldHandle != InvalidHandle && hasHook {\n\t\te.invokeReclaimHook(e.alloc, hint, id, gen, delLSN, oldHandle)\n\t}",
			TargetTest: "^TestDeleteReclaimHookAcrossRebuildNoCorruption$",
		},
		{
			Name:       "BugPromotedFollowerSkipsStagedTailWait",
			File:       "engine.go",
			Anchor:     "func (e *Engine) waitStagedTailApplied(ctx context.Context) error {\n",
			Replace:    "func (e *Engine) waitStagedTailApplied(ctx context.Context) error {\n\tif true {\n\t\treturn nil\n\t}\n",
			TargetTest: "^TestPromotedFollowerDrainsStagedTailBeforePrimaryWrite$",
		},
		{
			Name:       "BugFlushRunAboveCommit",
			File:       "tiering.go",
			Anchor:     "\t\tvar commitPoint uint64\n\t\tif e.isCommitTracking() || e.isFenced() {\n\t\t\tcommitPoint = e.CommittedLSN()\n\t\t\tif lastMutLSN > commitPoint || e.slotInFlightLSNLocked(sp, slot, ent, hint) > commitPoint {\n\t\t\t\tsp.mu.Unlock()\n\t\t\t\treturn false, false, nil\n\t\t\t}\n\t\t}",
			Replace:    "\t\tvar commitPoint uint64\n\t\tif e.isCommitTracking() || e.isFenced() {\n\t\t\tcommitPoint = e.CommittedLSN()\n\t\t\tif false && (lastMutLSN > commitPoint || e.slotInFlightLSNLocked(sp, slot, ent, hint) > commitPoint) {\n\t\t\t\tsp.mu.Unlock()\n\t\t\t\treturn false, false, nil\n\t\t\t}\n\t\t}",
			TargetTest: "^TestColdFlushStampsPerRunLastMutLSNAndSkipsUncommitted$",
			BugCfg:     "RunPipeline_BugFlushAboveCommit.cfg",
		},
		{
			Name:       "BugHotDeleteClearsFirstUnflushed",
			File:       "engine.go",
			Anchor:     "\t\t\tFirstUnflushedLSN: prevFirstUnflushed,\n",
			Replace:    "\t\t\tFirstUnflushedLSN: 0 * prevFirstUnflushed,\n",
			TargetTest: "^TestUncommittedRecordKeepsCommittedState/hot_delete$",
			BugCfg:     "RunPipeline_BugHotDeleteClearsUnflushed.cfg",
		},
		{
			Name:       "BugReplaySkipsInFlight",
			File:       "wal_codec.go",
			Anchor:     "func (e *Engine) recordInFlightLSNLocked(_ *replayCtx, sp *indexSprig, slot uint32, ent *RunIndexEntry, lsn uint64, hint uint32) {\n\tif lsn == 0 {",
			Replace:    "func (e *Engine) recordInFlightLSNLocked(rc *replayCtx, sp *indexSprig, slot uint32, ent *RunIndexEntry, lsn uint64, hint uint32) {\n\tif lsn == 0 || rc != nil {",
			TargetTest: "^TestRebuiltUncommittedSuffixBlocksReads$",
			BugCfg:     "RunPipeline_BugReplaySkipsInFlight.cfg",
		},
		{
			Name:       "BugMigrateQueuesUncommittedColdDelete",
			File:       "engine.go",
			Anchor:     "\t\tcase deferUntilCommit:\n\t\t\te.deferColdDeleteUntilCommit(id, oldColdGen, oldColdLoc, walLSN)",
			Replace:    "\t\tcase false && deferUntilCommit:\n\t\t\te.deferColdDeleteUntilCommit(id, oldColdGen, oldColdLoc, walLSN)",
			TargetTest: "^TestUncommittedColdDeleteLeavesColdStore/migrate$",
			BugCfg:     "RunPipeline_BugUncommittedColdDelete.cfg",
		},
		{
			Name:       "BugDeleteSkipsDeferWhenColdDeleteWaits",
			File:       "engine.go",
			Anchor:     "\t\tcase deferUntilCommit:\n\t\t\te.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)",
			Replace:    "\t\tcase deferUntilCommit && func() bool {\n\t\t\te.tombMu.Lock()\n\t\t\tdefer e.tombMu.Unlock()\n\t\t\treturn len(e.coldDeletesAwaitingCommit[id]) == 0\n\t\t}():\n\t\t\te.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)",
			TargetTest: "^TestSecondUncommittedColdDeleteStaysDeferred$",
			BugCfg:     "RunPipeline_BugDeferColdDeleteOverwrite.cfg",
		},
		{
			Name:       "BugCheckpointIgnoresHotFirstUnflushed",
			File:       "wal_codec.go",
			Anchor:     "\t\t\t\t\tif lsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i)); lsn > 0 && lsn < minLSN {",
			Replace:    "\t\t\t\t\tif lsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i)); false && lsn > 0 && lsn < minLSN {",
			TargetTest: "^TestTieredWALCheckpointReclaimAnd14DaySleeperTombstoneGC$",
			BugCfg:     "RunPipeline_BugReclaimPastUnflushed.cfg",
		},
		{
			Name:       "BugBoundedRebuildRaisesCommit",
			File:       "../../shard/runtime_follower.go",
			Anchor:     "\tif bounded {\n\t\tnewC = min(r.committedLSN.Load(), effectiveCap)\n",
			Replace:    "\tif bounded {\n\t\tnewC = effectiveCap\n",
			TargetTest: "^TestCommitRuleRebuildKeepsCommitBelowAnchor$",
			BugCfg:     "RunPipeline_BugRebuildRaisesCommit.cfg",
		},
		{
			Name:       "BugRecoverRemovesInstallMarker",
			File:       "../../shard/runtime_recover.go",
			Anchor:     "\t\t\tif err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, false, 0, \"install marker\"); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n",
			Replace:    "\t\t\tif err := r.enterCatchupEmptyLocked(markerStore, hasMarkerStore, false, 0, \"install marker\"); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\t_ = markerStore.RemoveInstallMarker()\n",
			TargetTest: "^TestInstallMarkerSurvivesSecondCrash$",
			BugCfg:     "RunPipeline_BugDoubleCrashClearsMarker.cfg",
		},
		{
			Name:       "BugUnhealthyIgnoresWALHalt",
			File:       "../../shard/runtime.go",
			Anchor:     "\tif r.wal != nil && r.wal.Halted() {",
			Replace:    "\tif false && r.wal != nil && r.wal.Halted() {",
			TargetTest: "^TestFatalColdReadLatchesHealthUntilInstall/SharedWALHaltNeverClearedBySnapshotInstall$",
			BugCfg:     "RunPipeline_BugInstallClearsWALHalt.cfg",
		},
		{
			Name:       "BugTruncateWALBelowPersistedCommit",
			File:       "../../shard/runtime_follower.go",
			Anchor:     "\tif targetLSN < floor {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"%w: shard %d truncate target lsn %d < floor %d\"",
			Replace:    "\tif false && targetLSN < floor {\n\t\tr.stageMu.Unlock()\n\t\treturn fmt.Errorf(\"%w: shard %d truncate target lsn %d < floor %d\"",
			TargetTest: "^TestCommitRuleTruncateBelowPersistedCommitRefused$",
			BugCfg:     "RunPipeline_BugTruncateBelowPersistedCommit.cfg",
			Also: []runEngineEdit{
				{
					File:    "../../wal/wal.go",
					Anchor:  "\tif targetLSN < max(persisted, recorded) {\n\t\treturn fmt.Errorf(\"%w: shard %d truncate lsn %d, persisted commit %d, recorded commit %d\"",
					Replace: "\tif false && targetLSN < max(persisted, recorded) {\n\t\treturn fmt.Errorf(\"%w: shard %d truncate lsn %d, persisted commit %d, recorded commit %d\"",
				},
				{
					File:    "../../wal/wal.go",
					Anchor:  "\t\tif rec.LSN < max(persisted, recorded, pendingAuto) {",
					Replace: "\t\tif false && rec.LSN < max(persisted, recorded, pendingAuto) {",
				},
			},
		},
		{
			Name:       "BugSnapshotSkipsUncommittedDeleteWait",
			File:       "replication.go",
			Anchor:     "\t\t\t\t\t\tif tm.DeleteLSN > committed && tm.DeleteLSN > waitForCommitLSN {\n\t\t\t\t\t\t\twaitForCommitLSN = tm.DeleteLSN",
			Replace:    "\t\t\t\t\t\tif false && tm.DeleteLSN > committed && tm.DeleteLSN > waitForCommitLSN {\n\t\t\t\t\t\t\twaitForCommitLSN = tm.DeleteLSN",
			TargetTest: "^TestUncommittedRecordKeepsCommittedState/hot_delete$",
			BugCfg:     "RunPipeline_BugSnapshotSkipsUncommittedDelete.cfg",
		},
		{
			Name:       "BugStandaloneHookBufferedAppend",
			File:       "../../shard/runtime_stage.go",
			Anchor:     "\tif r.walCoord == nil && r.wal.WALDelay() > 0 && !r.autoPersistInWAL && !r.hasHook.Load() && !r.hookDetaching.Load() {",
			Replace:    "\tif r.walCoord == nil && r.wal.WALDelay() > 0 && !r.autoPersistInWAL {",
			TargetTest: "^TestStandaloneWALDelayHookWriteFinishes$",
		},
		{
			Name:       "BugUnknownColdDeleteNotDeferred",
			File:       "engine.go",
			Anchor:     "\t\tdeferUntilCommit := (waitErr == nil && e.isCommitTracking() && delLSN > e.CommittedLSN()) ||\n\t\t\t(ambiguousWaitErr && (e.isFenced() || (e.isCommitTracking() && delLSN > e.CommittedLSN()) || delLSN > e.shardDurableLSN()))\n\t\tswitch {\n\t\tcase deferUntilCommit:\n\t\t\te.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)",
			Replace:    "\t\tdeferUntilCommit := (waitErr == nil && e.isCommitTracking() && delLSN > e.CommittedLSN()) ||\n\t\t\t(ambiguousWaitErr && (e.isFenced() || delLSN > e.shardDurableLSN()))\n\t\tswitch {\n\t\tcase deferUntilCommit:\n\t\t\te.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)",
			TargetTest: "^TestUncommittedColdDeleteDeferredInDeleteAndMigrate/DeleteRecord$",
		},
		{
			Name:       "BugInstallIgnoresCutFile",
			File:       "replication.go",
			Anchor:     "\tif e.cold != nil {\n\t\tif opened.cutErr != nil {",
			Replace:    "\tif false {\n\t\tif opened.cutErr != nil {",
			TargetTest: "^TestRunInstallRejectsColdBlocksOutsideCutFile$",
			BugCfg:     "RunPipeline_BugInstallIgnoresCutFile.cfg",
		},
		{
			Name:       "BugVerifyCutAcceptsMissingCutFile",
			File:       "replication.go",
			Anchor:     "\t\tif opened.cutErr != nil {",
			Replace:    "\t\tif false && opened.cutErr != nil {",
			TargetTest: "^TestRunEmptyInstallAtLSNZeroNeedsCutFile$",
		},
		{
			Name:       "BugVerifyCutIgnoresCutShard",
			File:       "replication.go",
			Anchor:     "\t\tif cut.ShardID != e.shardID {",
			Replace:    "\t\tif false && cut.ShardID != e.shardID {",
			TargetTest: "^TestRunInstallRejectsColdBlocksOutsideCutFile/other_shard$",
		},
		{
			Name:       "BugVerifyCutIgnoresCutSnapLSN",
			File:       "replication.go",
			Anchor:     "\t\tif cut.SnapLSN != snapLSN {",
			Replace:    "\t\tif false && cut.SnapLSN != snapLSN {",
			TargetTest: "^TestRunEmptyInstallAtHighLSNNeedsCutFile/previous_lsn$",
		},
		{
			Name:       "BugVerifyCutIgnoresCutMaxFlushed",
			File:       "replication.go",
			Anchor:     "\t\tif flsn := e.coldMaxFlushedLSN.Load(); flsn > cut.MaxFlushedLSN {",
			Replace:    "\t\tif flsn := e.coldMaxFlushedLSN.Load(); false && flsn > cut.MaxFlushedLSN {",
			TargetTest: "^TestRunInstallRejectsColdBlocksOutsideCutFile/max_flushed_under_blocks$",
		},
		{
			Name:       "BugVerifyCutIgnoresCutBlockCount",
			File:       "replication.go",
			Anchor:     "\t\tif uint64(opened.blockFiles) != uint64(cut.BlockCount) {",
			Replace:    "\t\tif false && uint64(opened.blockFiles) != uint64(cut.BlockCount) {",
			TargetTest: "^TestRunInstallRejectsColdBlocksOutsideCutFile/wrong_block_count$",
		},
		{
			Name:       "BugWipeKeepsRunCutFile",
			File:       "shard_adapter.go",
			Anchor:     "\tif err := e.removeRunSnapshotCut(); err != nil {\n\t\treturn err\n\t}\n",
			Replace:    "",
			TargetTest: "^TestRunEmptyInstallAtLSNZeroNeedsCutFile$",
		},
		{
			Name:       "BugRecoveryCapIgnoresCutBound",
			File:       "shard_adapter.go",
			Anchor:     " &&\n\t\ta.cut.ShardID == a.eng.shardID && a.cut.SnapLSN == a.walResetInit && m <= a.cut.MaxFlushedLSN {",
			Replace:    " {",
			TargetTest: "^TestRunWALLossAfterInstallQuarantinesColdAheadOfWAL$",
			BugCfg:     "RunPipeline_BugRecoveryCapIgnoresCutBound.cfg",
		},
		{
			Name:       "BugRecoveryNoCutCap",
			File:       "shard_adapter.go",
			Anchor:     "\tif a.eng.inWALRecovery.Load() && a.walResetInit > 0 && a.walDurInit >= a.walResetInit && m > a.walDurInit &&",
			Replace:    "\tif false && a.eng.inWALRecovery.Load() && a.walResetInit > 0 && a.walDurInit >= a.walResetInit && m > a.walDurInit &&",
			TargetTest: "^TestRestartAfterFuzzyInstallKeepsColdInsideCut$",
			BugCfg:     "RunPipeline_BugRecoveryNoCutCap.cfg",
		},
		{
			Name:       "BugQuarantineWipesBeforeInstallMarker",
			File:       "../../shard/runtime_recover.go",
			Anchor:     "\tif hasMarkerStore {\n\t\tif err := markerStore.WriteInstallMarker(); err != nil {\n\t\t\tr.log().Warn(\"shard: write install marker failed during quarantine\", \"shard_id\", r.shardID, \"err\", err)\n\t\t\treturn err\n\t\t}\n\t}\n",
			Replace:    "",
			TargetTest: "^TestQuarantineCrashAfterColdWipeKeepsInstallMarker$",
			BugCfg:     "RunPipeline_BugQuarantineSkipsMarkerFirst.cfg",
			Also: []runEngineEdit{
				{
					Anchor:  "\tif writeMarker && hasMarkerStore {\n\t\tif err := markerStore.WriteInstallMarker(); err != nil {\n\t\t\tr.log().Warn(\"shard: write install marker failed entering catchup\", \"shard_id\", r.shardID, \"err\", err)\n\t\t\treturn err\n\t\t}\n\t}\n",
					Replace: "",
				},
				{
					Anchor:  "\t\tif err := r.engine.WipeLocal(); err != nil {\n\t\t\treturn fmt.Errorf(\"statestore/shard: wipe local state during recovery: %w\", err)\n\t\t}\n",
					Replace: "\t\tif err := r.engine.WipeLocal(); err != nil {\n\t\t\treturn fmt.Errorf(\"statestore/shard: wipe local state during recovery: %w\", err)\n\t\t}\n\t\tif writeMarker && hasMarkerStore {\n\t\t\tif err := markerStore.WriteInstallMarker(); err != nil {\n\t\t\t\tr.log().Warn(\"shard: write install marker failed entering catchup\", \"shard_id\", r.shardID, \"err\", err)\n\t\t\t\treturn err\n\t\t\t}\n\t\t}\n",
				},
			},
		},
		{
			Name:       "BugRecoveryCapIgnoresCutSnapLSN",
			File:       "shard_adapter.go",
			Anchor:     "\t\ta.cut.ShardID == a.eng.shardID && a.cut.SnapLSN == a.walResetInit && m <= a.cut.MaxFlushedLSN {",
			Replace:    "\t\ta.cut.ShardID == a.eng.shardID && m <= a.cut.MaxFlushedLSN {",
			TargetTest: "^TestRunWALLossAfterInstallCutFileBoundsCap/other_snap_lsn$",
		},
		{
			Name:       "BugFlushSkipsColdFlushIntent",
			File:       "tiering.go",
			Anchor:     "\t\t\tadvanceAtomicMax(&e.coldFlushIntentLSN, flushedLSN)\n",
			Replace:    "",
			TargetTest: "^TestRunSnapshotCutCoversFlushInProgressAtPin/single$",
		},
		{
			Name:       "BugBatchFlushSkipsColdFlushIntent",
			File:       "tiering.go",
			Anchor:     "\t\t\tadvanceAtomicMax(&e.coldFlushIntentLSN, item.flushedLSN)\n",
			Replace:    "\t\t\t_ = item\n",
			TargetTest: "^TestRunSnapshotCutCoversFlushInProgressAtPin/batch$",
		},
		{
			Name:       "BugStagedTailLSNWaitSkipsResetGenCheck",
			File:       "engine.go",
			Anchor:     "\t\tif e.rt.ResetGen() != resetGen {\n\t\t\treturn ErrFenced\n\t\t}\n\t\tif idle {\n\t\t\tif err := e.waitApplyRetry(ctx); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\tidle = false\n\t\t\tcontinue\n\t\t}\n\t\tif target > e.rt.CommittedLSN() {\n\t\t\tif err := e.waitSlotLSNCommitted(ctx, target, resetGen); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t}",
			Replace:    "\t\tif idle {\n\t\t\tif err := e.waitApplyRetry(ctx); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\tidle = false\n\t\t\tcontinue\n\t\t}\n\t\tif target > e.rt.CommittedLSN() {\n\t\t\tif err := e.waitCommittedLSN(ctx, target); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t}",
			TargetTest: "^TestStagedTailWaitFailsAfterReset$",
			Also: []runEngineEdit{
				{
					Anchor:  "\t\tif e.rt.ResetGen() != resetGen {\n\t\t\treturn ErrFenced\n\t\t}\n\t\tif e.rt.StagedLSN() < target {",
					Replace: "\t\tif e.rt.StagedLSN() < target {",
				},
			},
		},
		{
			Name:       "BugStagedTailLSNWaitSpinsOnApplyPause",
			File:       "engine.go",
			Anchor:     "\t\tif idle {\n\t\t\tif err := e.waitApplyRetry(ctx); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\tidle = false\n\t\t\tcontinue\n\t\t}\n\t\tif target > e.rt.CommittedLSN() {",
			Replace:    "\t\t_ = idle\n\t\tif target > e.rt.CommittedLSN() {",
			TargetTest: "^TestStagedTailWaitDoesNotSpinDuringApplyPause$",
		},
		{
			Name:       "BugWaitStagedTailAppliedSpinsOnApplyPause",
			File:       "engine.go",
			Anchor:     "\t\tif idle {\n\t\t\tif err := e.waitApplyRetry(ctx); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t\tidle = false\n\t\t\tcontinue\n\t\t}\n\t\ttarget := entries[len(entries)-1].LSN",
			Replace:    "\t\t_ = idle\n\t\ttarget := entries[len(entries)-1].LSN",
			TargetTest: "^TestWaitStagedTailAppliedDoesNotSpinDuringApplyPause$",
		},
		{
			Name:       "BugFlushPendingReplicatedSpinsOnApplyPause",
			File:       "replication.go",
			Anchor:     "\t\t\t// an apply pause or a transient apply failure ends the pass\n\t\t\t// before need.\n\t\t\tif err := e.waitApplyRetry(ctx); err != nil {\n\t\t\t\treturn err\n\t\t\t}",
			Replace:    "\t\t\t_ = progressed",
			TargetTest: "^TestFlushPendingReplicatedDoesNotSpinDuringApplyPause$",
		},
		{
			Name:       "BugInstallChunkWriteAllowsOutsideInstall",
			File:       "replication.go",
			Anchor:     "\tif e.rt == nil || !e.rt.Installing() {\n\t\treturn errRunInstallNotActive\n\t}",
			Replace:    "\tif e.rt == nil {\n\t\treturn errRunInstallNotActive\n\t}",
			TargetTest: "^TestRunColdBlockChunkNeedsInstall$",
		},
		{
			Name:       "BugInstallChunkWriteIgnoresWALHalt",
			File:       "replication.go",
			Anchor:     "\tif e.rt.WALHalted() {\n\t\tif err := e.rt.WALHaltErr(); err != nil {\n\t\t\treturn fmt.Errorf(\"%w: %w\", shard.ErrWALHalted, err)\n\t\t}\n\t\treturn shard.ErrWALHalted\n\t}",
			Replace:    "\tif false && e.rt.WALHalted() {\n\t\treturn shard.ErrWALHalted\n\t}",
			TargetTest: "^TestInstallChunkWriteRejectsHaltedWAL$",
		},
		{
			Name:       "BugPinSnapshotAtLSNZeroPinsColdBlocks",
			File:       "replication.go",
			Anchor:     "\tif e.cold != nil && snapLSN > 0 {",
			Replace:    "\tif e.cold != nil {",
			TargetTest: "^TestRunSnapshotAtLSNZeroPinsNoBlocks$",
		},
		{
			Name:       "BugPinSnapshotAtLSNZeroLeaksMaxFlushed",
			File:       "replication.go",
			Anchor:     "\tvar maxFlushed uint64\n\tif snapLSN > 0 {\n\t\tmaxFlushed = max(e.coldFlushIntentLSN.Load(), e.coldMaxFlushedLSN.Load())\n\t}",
			Replace:    "\tmaxFlushed := max(e.coldFlushIntentLSN.Load(), e.coldMaxFlushedLSN.Load())",
			TargetTest: "^TestPinSnapshotAtLSNZeroWritesZeroMaxFlushedInCut$",
		},
		{
			Name:       "BugRecoverIgnoresCutReadIOError",
			File:       "shard_adapter.go",
			Anchor:     "\tcase errors.Is(err, errRunCutMissing), errors.Is(err, cold.ErrCorruptData):\n\tdefault:\n\t\treturn 0, fmt.Errorf(\"engine: read %s: %w\", runCutFileName, err)",
			Replace:    "\tdefault:",
			TargetTest: "^TestRunCutReadErrorFailsOpen$",
		},
		{
			Name:       "BugCountColdBlockFilesMatchesForeignPrefix",
			File:       "snapshot_cut.go",
			Anchor:     "\t\tif cold.IsBlockFileName(name) {",
			Replace:    "\t\tif len(name) >= 8 && name[:4] == \"blk-\" && name[len(name)-4:] == \".dat\" {",
			TargetTest: "^TestRunInstallIgnoresForeignBlockLikeFile$",
		},
	}

	checkRunPipelineBugCfgsHaveMutants(t, pkgDir, mutants)

	sem := make(chan struct{}, 4)

	for _, m := range mutants {
		m := m
		t.Run(m.Name, func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()

			edits := append([]runEngineEdit{
				{
					File:    m.File,
					Anchor:  m.Anchor,
					Replace: m.Replace,
				},
			}, m.Also...)
			mutated := map[string]string{}
			var order []string
			for i, edit := range edits {
				file := edit.File
				if file == "" {
					file = m.File
				}
				origPath := filepath.Clean(filepath.Join(pkgDir, file))
				src, ok := mutated[origPath]
				if !ok {
					rawBytes, err := os.ReadFile(origPath)
					require.NoError(t, err, "read %s", origPath)
					src = string(rawBytes)
					order = append(order, origPath)
				}
				n := strings.Count(src, edit.Anchor)
				require.Equal(t, 1, n, "mutant %s edit %d anchor in %s matched %d times (must match exactly once)", m.Name, i, file, n)
				mutated[origPath] = strings.Replace(src, edit.Anchor, edit.Replace, 1)
			}
			tmpDir := t.TempDir()
			replace := map[string]string{}
			for i, origPath := range order {
				mutatedPath := filepath.Join(tmpDir, fmt.Sprintf("%d_%s", i, filepath.Base(origPath)))
				require.NoError(t, os.WriteFile(mutatedPath, []byte(mutated[origPath]), 0o600))
				replace[origPath] = mutatedPath
			}

			overlayData, err := json.Marshal(runEngineGoOverlay{
				Replace: replace,
			})
			require.NoError(t, err)
			overlayPath := filepath.Join(tmpDir, "overlay.json")
			require.NoError(t, os.WriteFile(overlayPath, overlayData, 0o600))

			cmd := exec.Command(
				"go", "test",
				"-overlay", overlayPath,
				"-tags", "lockrank invariants",
				"-timeout", "20s",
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
			killed := strings.Contains(out, "--- FAIL:") || strings.Contains(out, "panic: lockrank:") || strings.Contains(out, "panic: shard:")
			require.True(t, killed,
				"mutant %s did not produce a clean test failure or invariant panic in %s:\n%s", m.Name, m.TargetTest, out)
			require.Error(t, runErr,
				"MUTANT SURVIVED! %s was NOT detected by %s:\n%s", m.Name, m.TargetTest, out)
		})
	}
}

// checkRunPipelineBugCfgsHaveMutants fails when a RunPipeline Bug cfg has no Go
// mutant, or when a mutant names a cfg that does not exist.
func checkRunPipelineBugCfgsHaveMutants(t *testing.T, pkgDir string, mutants []runEngineMutant) {
	t.Helper()
	cfgs, err := filepath.Glob(filepath.Join(pkgDir, "..", "..", "cluster", "spec", "RunPipeline_Bug*.cfg"))
	require.NoError(t, err)
	require.NotEmpty(t, cfgs)
	exists := make(map[string]bool, len(cfgs))
	for _, cfg := range cfgs {
		exists[filepath.Base(cfg)] = true
	}
	covered := make(map[string]bool)
	for _, m := range mutants {
		if m.BugCfg == "" {
			continue
		}
		require.True(t, exists[m.BugCfg], "mutant %s names missing cfg %s", m.Name, m.BugCfg)
		covered[m.BugCfg] = true
	}
	for cfg := range runPipelineBugCfgsCoveredElsewhere {
		require.True(t, exists[cfg], "runPipelineBugCfgsCoveredElsewhere names missing cfg %s", cfg)
		covered[cfg] = true
	}
	for cfg := range exists {
		require.True(t, covered[cfg], "%s has no Go mutant in TestRunEngineReplicationMutants", cfg)
	}
}
