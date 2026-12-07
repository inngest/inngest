package cluster

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/statestore/internal/puritycheck"
)

// clusterApplyPurityAllow lists the findings that cannot change replicated
// state.  the key is the rule, the function, or "*" for any function, and the
// flagged expression.
var clusterApplyPurityAllow = map[string]string{
	"clock * f.clock.MonoNow()":                               "times the apply for the follower latency metric",
	"clock latencyWindow.p99 s.atMono >= cutoff":              "reads the follower latency metric window",
	"clock Follower.recordDivergenceLocked f.clock.Now()":     "timestamps rate-limited divergence warning logs",
	"clock IdemStore.quarantineSnapLocked s.clock.Now()":      "names the quarantined idem.snap file",
	"clock IdemStore.quarantinePebbleLocked s.clock.Now()":    "names the quarantined idem-pebble directory",
	"clock idemPebbleBackend.clockTimes p.clock.MonoNow()":    "timestamps rate-limited Pebble background warning logs",
	"clock idemPebbleBackend.clockTimes p.clock.Now()":        "timestamps rate-limited Pebble background warning logs",
	"clock idemPebbleBackend.clockTimes time.Now()":           "fallback wall clock for rate-limited Pebble warning logs",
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
			"IdemStore.RebuildFromWAL",
			"IdemStore.RebuildFromWALAll",
			"IdemStore.Restore",
			"NewIdemStore",
			"Follower.HandleBatch",
		},
		Files: []string{
			"idem_shard.go",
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

// TestApplyPurityQueueShard checks that the replicated apply, rebuild, and
// snapshot reset entry points of QueueShard do not read the local clock, a
// local counter, or a random source.
func TestApplyPurityQueueShard(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"QueueShard.ApplyReplicated",
			"QueueShard.ApplyReplicatedWithCommit",
			"QueueShard.RebuildFromWAL",
			"QueueShard.ResetFromSnapshot",
		},
		Files: []string{
			"queue_shard.go",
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
