package engine

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/statestore/internal/puritycheck"
)

// applyPurityAllow lists the findings that cannot change replicated state.
// the key is the rule, the function, or "*" for any function, and the flagged
// expression.
var applyPurityAllow = map[string]string{
	"clock * e.clock.MonoNow()":                                "monotonic time feeds latency metrics only",
	"clock Engine.recordDurationUS d < 0":                      "clamps a latency metric",
	"clock Engine.seedClaimNextToken e.clock.Now()":            "seeds the token of the next client claim, and the claim record carries that token",
	"clock Engine.seedClaimNextToken ns > 0":                   "seeds the token of the next client claim, and the claim record carries that token",
	"clock claimStore.advanceNextToken minToken <= cur":        "raises the token of the next client claim, and the claim record carries that token",
	"generation bumpGeneration ent.Generation++":               "only called by replicated WAL mutations (never local flushes) and cold storage tracks its own coldBlockVer",
	"generation indexSprig.markTombstoneLocked e.Generation++": "standalone RunIndex.Delete helper, unreachable from Engine apply/replay (deleteInternal uses markTombstoneWithGenLocked)",
}

// TestApplyPurity checks that the apply and replay paths of the engine do not
// read the local clock, a local counter or a random source.  every replica
// applies the same committed log, so such a read makes the replicas differ.
// it also checks two kinds of local work whose result a later replay reads.
// these are a run generation that this node raises and a spill watermark
// from its clock.
func TestApplyPurity(t *testing.T) {
	findings, err := puritycheck.Run(puritycheck.Config{
		Dir: ".",
		Entries: []string{
			"Engine.ApplyReplicated",
			"Engine.ApplyReplicatedWithCommit",
			"Engine.FlushPendingReplicated",
			"Engine.RebuildFromWAL",
			"Engine.RebuildFromWALAll",
			"Engine.recoverFromDisk",
			"Engine.replayFromWAL",
			"Engine.replayClaimWithSpill",
			"Engine.applyCommittedClaimReleases",
			"Engine.ResetFromColdSnapshot",
		},
		ReplayType: "replayCtx",
	})
	if err != nil {
		t.Fatalf("puritycheck: %v", err)
	}
	checkPurityFindings(t, findings, applyPurityAllow)
}

func checkPurityFindings(t *testing.T, findings []puritycheck.Finding, allow map[string]string) {
	t.Helper()
	bad, unused := puritycheck.Filter(findings, allow)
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
