package engine

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/puritycheck"
)

// queueApplyPurityAllow is intentionally empty: every apply, replay, truncate,
// checkpoint-restore, and decode path must be 100% deterministic without
// reading a local clock, RNG, or external spill watermark.
var queueApplyPurityAllow = map[string]string{}

func TestApplyPurity(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"Table.AddReplicated",
			"Table.AddReplicatedBounded",
			"Table.AdvanceCommit",
			"Table.Apply",
			"Table.Commit",
			"Table.Truncate",
			"Table.RestoreFromCheckpoint",
			"DecodeMutations",
			"Shard.ApplyReplicated",
			"Shard.ApplyReplicatedWithCommit",
			"Shard.AdvanceCommit",
			"Shard.RebuildFromWAL",
			"Shard.ResetFromSnapshot",
			"Shard.TruncateWAL",
			"Shard.TruncateUnappliedSuffix",
			"Shard.TruncateWALAnchor",
			"ShardStaging.Add",
			"ShardStaging.Apply",
			"ShardStaging.AdvanceCommit",
			"ShardStaging.Truncate",
		},
	})
	if err != nil {
		t.Fatalf("puritycheck: %v", err)
	}
	bad, unused := puritycheck.Filter(findings, queueApplyPurityAllow)
	for _, k := range unused {
		t.Errorf("allowlist entry matches nothing: %s", k)
	}
	if len(bad) > 0 {
		lines := make([]string, 0, len(bad))
		for _, f := range bad {
			lines = append(lines, f.String())
		}
		t.Errorf("%d sites let a node-local input reach replicated state:\n  %s", len(bad), strings.Join(lines, "\n  "))
	}
}
