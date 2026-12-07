package kvstore

import (
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/puritycheck"
)

// kvApplyPurityAllow lists the findings that cannot change replicated
// state.  it is empty, because the apply path reads no clock at all.
var kvApplyPurityAllow = map[string]string{}

// TestApplyPurity checks that the follower path of the Table, the payload
// decoder and the memory engine do not read the local clock or a random
// source.  every replica applies the same committed log, so such a read
// makes the replicas differ.  the expiry of a record is the one that the
// primary wrote in the payload.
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
			"DecodeMutations",
			"MemEngine.Apply",
			"MemEngine.Flush",
			"MemEngine.Crash",
		},
	})
	if err != nil {
		t.Fatalf("puritycheck: %v", err)
	}
	bad, unused := puritycheck.Filter(findings, kvApplyPurityAllow)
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
