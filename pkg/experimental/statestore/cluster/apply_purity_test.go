package cluster

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/puritycheck"
)

// clusterApplyPurityAllow lists the findings that cannot change replicated
// state.  the key is the rule, the function, or "*" for any function, and the
// flagged expression.
var clusterApplyPurityAllow = map[string]string{
	"clock * f.clock.MonoNow()":                            "times the apply for the follower latency metric",
	"clock Follower.recordDivergenceLocked f.clock.Now()":  "timestamps rate-limited divergence warning logs",
	"clock IdemStore.quarantinePebbleLocked s.clock.Now()": "timestamps local-only Pebble quarantine directory names; never reaches replicated state",
	"clock IdemStore.quarantineSnapLocked s.clock.Now()":   "timestamps local-only idem.snap quarantine filenames; never reaches replicated state",
	"clock idemPebbleBackend.clockTimes p.clock.MonoNow()": "timestamps rate-limited Pebble background warning logs",
	"clock idemPebbleBackend.clockTimes p.clock.Now()":     "timestamps rate-limited Pebble background warning logs",
}

// TestApplyPurityIdemAndFollower checks that the apply and replay paths of
// the idempotency store and the follower batch handler do not read the local
// clock, a local counter or a random source.  every replica applies the same
// committed log, so such a read makes the replicas differ.
func TestApplyPurityIdemAndFollower(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"IdemStore.ApplyReplicated",
			"IdemStore.ApplyReplicatedWithCommit",
			"IdemStore.applyRecordMemory",
			"idemShardEngine.applyBatch",
			"IdemStore.RebuildFromWAL",
			"IdemStore.RebuildFromWALAll",
			"IdemStore.Restore",
			"NewIdemStore",
			"Follower.HandleBatch",
		},
		Files: []string{
			"idem_shard.go",
			"idem_shard_adapter.go",
			"idem_pebble.go",
			"follower.go",
		},
	})
	if err != nil {
		t.Fatalf("puritycheck: %v", err)
	}
	bad, unused := puritycheck.Filter(findings, clusterApplyPurityAllow)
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

// TestApplyPurityQueueGroup checks that the replicated apply, rebuild, and
// snapshot reset entry points of QueueGroup do not read the local clock, a
// local counter, or a random source.
func TestApplyPurityQueueGroup(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"QueueGroup.ApplyReplicated",
			"QueueGroup.ApplyReplicatedWithCommit",
			"QueueGroup.RebuildFromWAL",
			"QueueGroup.ResetFromSnapshot",
		},
		Files: []string{
			"part_group_control_codec.go",
			"part_group_meta.go",
			"part_group_runtime.go",
			"part_group_snap_common.go",
			"part_group_snap_sessions.go",
			"part_group_staging.go",
			"part_state.go",
			"queue_group.go",
			"queue_group_control.go",
			"queue_group_outbox.go",
			"queue_group_snapshot.go",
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

// TestApplyPurityKVGroup checks that the replicated apply, rebuild, and
// snapshot reset entry points of KVGroup (including shared partition-group
// lifecycle/codec/metadata helpers) do not read the local clock, a local
// counter, or a random source.
func TestApplyPurityKVGroup(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"KVGroup.ApplyReplicated",
			"KVGroup.ApplyReplicatedWithCommit",
			"KVGroup.RebuildFromWAL",
			"KVGroup.ResetFromSnapshot",
		},
		Files: []string{
			"kv_group.go",
			"kv_group_control.go",
			"kv_group_snapshot.go",
			"part_group_control_codec.go",
			"part_group_meta.go",
			"part_group_runtime.go",
			"part_group_snap_common.go",
			"part_group_snap_sessions.go",
			"part_group_staging.go",
			"part_state.go",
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
