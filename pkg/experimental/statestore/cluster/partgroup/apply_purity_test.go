package partgroup

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/puritycheck"
)

// TestApplyPurityPartGroup checks that every replicated apply, replay, reset,
// and snapshot-load entry point in cluster/partgroup does not read the local
// clock, a local counter, or a random source. Every replica applies the same
// committed log, so any node-local input would make replicas diverge.
func TestApplyPurityPartGroup(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"LifecycleState.ApplyControlToMemory",
			"LifecycleState.ClearStuckFreezeFencing",
			"LifecycleState.ClearStuckReclaimFencing",
			"IsControlStale",
			"ValidateSnapInstallLocalData",
			"DecodeControlPayload",
			"Meta.RecordReclaimedBelow",
			"Meta.ResetMaps",
			"Meta.MarkCPActivated",
			"SyncPartitionsFromTable",
			"ApplyQueue.Enqueue",
			"ApplyQueue.Truncate",
			"ApplyQueue.Reset",
			"ApplyQueue.PopHeads",
			"ApplyQueue.TakeUncommittedEntries",
			"ApplyQueue.MarkSkipMatching",
			"ApplyNotify.ResetAppliedAndWatermarks",
			"ApplyNotify.ResetAllWatermarks",
			"SnapSessionTable.ClearInstallsBelowEpoch",
			"SnapSessionTable.ClearInstallsForPartition",
			"SnapSessionTable.CloseReadsBelowEpoch",
			"SnapSessionTable.CloseReadsForPartition",
			"SnapSessionTable.CloseAll",
			"SnapSessionTable.AdvanceStagingGen",
			"Runtime.ApplyReplicated",
			"Runtime.ApplyReplicatedWithCommit",
			"Runtime.ApplyWALRecords",
			"Runtime.StageReplicated",
			"Runtime.CompleteReplicatedWithCommit",
			"Runtime.ApplyPersisted",
			"Runtime.TruncateUnappliedSuffix",
			"Runtime.TruncateWAL",
			"Runtime.RebuildFromWAL",
			"Runtime.ResetFromSnapshot",
			"MemGroupSnapStore.Load",
			"DecodeGroupManifest",
			"DecodeGroupMemSnap",
			"KVStreamEntryIterator.Next",
			"WriteIncomingBlockChunkLocked",
			"FinalizeIncomingBlockFileLocked",
			"HideAllPoolPartitions",
		},
		Files: []string{
			"control_codec.go",
			"helpers.go",
			"meta.go",
			"runtime.go",
			"snap_common.go",
			"snap_sessions.go",
			"staging.go",
			"state.go",
		},
	})
	if err != nil {
		t.Fatalf("puritycheck: %v", err)
	}
	if len(findings) > 0 {
		lines := make([]string, 0, len(findings))
		for _, f := range findings {
			lines = append(lines, f.String())
		}
		t.Errorf("%d sites let a node-local input reach replicated state:\n  %s", len(findings), strings.Join(lines, "\n  "))
	}
}
