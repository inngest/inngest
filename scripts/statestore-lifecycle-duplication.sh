#!/usr/bin/env bash
# Repeatable Stage 0.8 duplicated lifecycle code counter for the statestore
# shard runtime extraction (docs/plans/011-statestore-shard-runtime.md).
#
# Uses Go's stdlib go/parser AST to measure exact function line spans per
# engine and prints the Markdown table + file sizes so Stage 2 and Stage 5
# can re-run the exact same count on the identical function inventory.
#
# Usage:
#   scripts/statestore-lifecycle-duplication.sh            # Markdown table + file sizes
#   scripts/statestore-lifecycle-duplication.sh --verbose  # Also list every matched function
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
STATESTORE_ROOT="${REPO_ROOT}/pkg/experimental/statestore"

VERBOSE_FLAG=""
if [[ "${1:-}" == "--verbose" || "${1:-}" == "-v" ]]; then
  VERBOSE_FLAG="-verbose"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

cat > "${TMP_DIR}/main.go" <<'GOEOF'
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

type funcRef struct {
	rel  string
	name string
}

type rowSpec struct {
	label     string
	byEngine  map[string][]funcRef
}

type funcSpan struct {
	start int
	end   int
	lines int
}

var engineOrder = []string{"kv", "queue", "idem", "runs"}

// Exact Stage 0.8 lifecycle function inventory per engine.
// Functions deleted during Stage 2 / Stage 5 automatically count as 0 lines;
// once an engine reaches 0 lines for a row, its engine count drops accordingly.
var inventory = []rowSpec{
	{
		label: "Stage",
		byEngine: map[string][]funcRef{
			"kv":    {{"cluster/kv_shard.go", "Stage"}},
			"queue": {{"queue/engine/shard.go", "Stage"}},
			"idem":  {{"cluster/idem_shard.go", "stageWAL"}},
			"runs":  {{"record/engine/replication.go", "stageWAL"}},
		},
	},
	{
		label: "Finish",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "Finish"},
				{"cluster/kv_shard.go", "WaitCommitted"},
				{"cluster/kv_shard.go", "commitOnPrimaryFinish"},
				{"cluster/kv_shard.go", "waitCommittedFor"},
			},
			"queue": {
				{"queue/engine/shard.go", "Finish"},
				{"queue/engine/shard.go", "finishCommitPrimary"},
				{"queue/engine/shard.go", "ensureCommittedApplied"},
				{"queue/engine/shard.go", "WaitCommitted"},
				{"queue/engine/shard.go", "waitCommittedWithGen"},
			},
			"idem": {{"cluster/idem_shard.go", "finishWAL"}},
			"runs": {
				{"record/engine/replication.go", "finishWAL"},
				{"record/engine/replication.go", "localSyncWait"},
			},
		},
	},
	{
		label: "Follower batch",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "hasResetOrTruncate"},
				{"cluster/kv_shard.go", "ApplyWALRecords"},
				{"cluster/kv_shard.go", "applyWALRecordsLocked"},
				{"cluster/kv_shard.go", "ApplyReplicated"},
				{"cluster/kv_shard.go", "appendReplicatedToWALLocked"},
				{"cluster/kv_shard.go", "validateAndAdmitReplicatedBatchLocked"},
				{"cluster/kv_shard.go", "ApplyReplicatedWithCommit"},
				{"cluster/kv_shard.go", "FlushPendingReplicated"},
				{"cluster/kv_shard.go", "FlushPendingReplicatedContext"},
			},
			"queue": {
				{"queue/engine/shard_cluster.go", "hasResetOrTruncate"},
				{"queue/engine/shard_cluster.go", "appendReplicatedToWALLocked"},
				{"queue/engine/shard_cluster.go", "applyWALRecordsLocked"},
				{"queue/engine/shard_cluster.go", "ApplyReplicated"},
				{"queue/engine/shard_cluster.go", "ApplyReplicatedWithCommit"},
				{"queue/engine/shard_cluster.go", "FlushPendingReplicated"},
				{"queue/engine/shard_cluster.go", "FlushPendingReplicatedContext"},
			},
			"idem": {
				{"cluster/idem_shard.go", "ApplyReplicated"},
				{"cluster/idem_shard.go", "ApplyReplicatedWithCommit"},
				{"cluster/idem_shard.go", "applyReplicatedWithCommitLocked"},
				{"cluster/idem_shard.go", "FlushPendingReplicated"},
				{"cluster/idem_shard.go", "syncPendingMinLSNLocked"},
				{"cluster/idem_shard.go", "trimPendingAfterLocked"},
				{"cluster/idem_shard.go", "drainPendingReplicatedLocked"},
				{"cluster/idem_shard.go", "consumePendingLocked"},
			},
			"runs": {
				{"record/engine/replication.go", "ApplyReplicated"},
				{"record/engine/replication.go", "ApplyReplicatedWithCommit"},
				{"record/engine/replication.go", "FlushPendingReplicated"},
				{"record/engine/replication.go", "syncPendingMinLSNLocked"},
				{"record/engine/replication.go", "trimPendingAfterLocked"},
				{"record/engine/replication.go", "detachPendingBorrowedLocked"},
				{"record/engine/replication.go", "drainPendingReplicatedLocked"},
				{"record/engine/replication.go", "consumePendingLocked"},
				{"record/engine/replication.go", "validateReplicatedWALChainLocked"},
				{"record/engine/replication.go", "appendReplicatedToWALLocked"},
			},
		},
	},
	{
		label: "Truncate",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "TruncateUnappliedSuffix"},
				{"cluster/kv_shard.go", "TruncateWAL"},
				{"cluster/kv_shard.go", "AppendShardTruncate"},
			},
			"queue": {
				{"queue/engine/shard_cluster.go", "minNonTruncatableLSNLocked"},
				{"queue/engine/shard_cluster.go", "TruncateUnappliedSuffix"},
				{"queue/engine/shard_cluster.go", "TruncateWALAnchor"},
				{"queue/engine/shard.go", "TruncateWAL"},
				{"queue/engine/shard.go", "resolveWALAnchorLocked"},
			},
			"idem": {
				{"cluster/idem_shard.go", "TruncateUnappliedSuffix"},
				{"cluster/idem_shard.go", "TruncateWAL"},
			},
			"runs": {
				{"record/engine/replication.go", "TruncateUnappliedSuffix"},
				{"record/engine/replication.go", "TruncateWAL"},
			},
		},
	},
	{
		label: "Fence",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "Fence"},
				{"cluster/kv_shard.go", "SetFenced"},
			},
			"queue": {
				{"queue/engine/shard_cluster.go", "Fence"},
				{"queue/engine/shard_cluster.go", "closeFenceCh"},
			},
			"idem": {{"cluster/idem_shard.go", "Fence"}},
			"runs": {{"record/engine/replication.go", "Fence"}},
		},
	},
	{
		label: "Unfence",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "Unfence"},
				{"cluster/kv_shard.go", "UnfenceFollower"},
			},
			"queue": {
				{"queue/engine/shard_cluster.go", "Unfence"},
				{"queue/engine/shard_cluster.go", "UnfenceFollower"},
			},
			"idem": {
				{"cluster/idem_shard.go", "Unfence"},
				{"cluster/idem_shard.go", "UnfenceFollower"},
			},
			"runs": {
				{"record/engine/replication.go", "Unfence"},
				{"record/engine/replication.go", "UnfenceFollower"},
			},
		},
	},
	{
		label: "Term barrier",
		byEngine: map[string][]funcRef{
			"kv":    {{"cluster/kv_shard.go", "AppendTermBarrier"}},
			"queue": {{"queue/engine/shard_cluster.go", "AppendTermBarrier"}},
			"idem":  {{"cluster/idem_shard.go", "AppendTermBarrier"}},
			"runs":  {{"record/engine/wal_codec.go", "AppendTermBarrier"}},
		},
	},
	{
		label: "WAL registration & floor release",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "ensureWALRegistered"},
				{"cluster/kv_shard.go", "EscalateStuckFenced"},
				{"cluster/kv_shard.go", "releaseWALForNeedsCatchup"},
				{"cluster/kv_shard.go", "releaseWALForNeedsCatchupLocked"},
			},
			"queue": {
				{"queue/engine/shard_cluster.go", "ensureWALRegistered"},
				{"queue/engine/shard_cluster.go", "EscalateStuckFenced"},
				{"queue/engine/shard_cluster.go", "releaseWALForNeedsCatchup"},
				{"queue/engine/shard_cluster.go", "releaseWALForNeedsCatchupLocked"},
			},
			"idem": {
				{"cluster/idem_shard.go", "ensureWALRegistered"},
				{"cluster/idem_shard.go", "EscalateStuckFenced"},
				{"cluster/idem_shard.go", "releaseWALForNeedsCatchup"},
				{"cluster/idem_shard.go", "releaseWALForNeedsCatchupLocked"},
			},
			"runs": {
				{"record/engine/replication.go", "EscalateStuckFenced"},
				{"record/engine/replication.go", "releaseSharedWALForCatchup"},
				{"record/engine/replication.go", "reregisterSharedWALAfterCatchup"},
			},
		},
	},
	{
		label: "Reclaim skeleton",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "ReclaimWAL"},
				{"cluster/kv_shard.go", "ReclaimWALContext"},
			},
			"queue": {{"queue/engine/shard.go", "ReclaimWAL"}},
			"idem": {
				{"cluster/idem_shard.go", "ReclaimWAL"},
				{"cluster/idem_shard.go", "ReclaimWALContext"},
			},
			"runs": {{"record/engine/wal_codec.go", "ReclaimWAL"}},
		},
	},
	{
		label: "Recovery skeleton",
		byEngine: map[string][]funcRef{
			"kv": {
				{"cluster/kv_shard.go", "openAndRecover"},
				{"cluster/kv_shard.go", "resetToEmptyLocked"},
				{"cluster/kv_shard.go", "RebuildFromWAL"},
			},
			"queue": {
				{"queue/engine/shard.go", "enterCatchupEmptyLocked"},
				{"queue/engine/shard.go", "openAndRecover"},
				{"queue/engine/shard.go", "RebuildFromWAL"},
			},
			"idem": {
				{"cluster/idem_shard.go", "rebuildFromWAL"},
				{"cluster/idem_pebble.go", "openAndRecoverPebble"},
				{"cluster/idem_pebble.go", "rebuildFromWALPebble"},
				{"cluster/idem_pebble.go", "resetPebbleToEmptyLocked"},
				{"cluster/idem_pebble.go", "recoverPebbleLocked"},
			},
			"runs": {
				{"record/engine/wal_codec.go", "recoverFromDisk"},
				{"record/engine/wal_codec.go", "replayFromWAL"},
			},
		},
	},
	{
		label: "Install tail",
		byEngine: map[string][]funcRef{
			"kv":    {{"cluster/kv_shard.go", "ResetFromSnapshot"}},
			"queue": {{"queue/engine/shard.go", "ResetFromSnapshot"}},
			"idem": {
				{"cluster/idem_shard.go", "installSnapshotLocked"},
				{"cluster/idem_pebble.go", "installSnapshotPebbleLocked"},
				{"cluster/idem_pebble_snapshot.go", "ResetFromSnapshot"},
			},
			"runs": {{"record/engine/replication.go", "ResetFromColdSnapshot"}},
		},
	},
	{
		label: "Close",
		byEngine: map[string][]funcRef{
			"kv":    {{"cluster/kv_shard.go", "Close"}},
			"queue": {{"queue/engine/shard.go", "Close"}},
			"idem":  {{"cluster/idem_shard.go", "Close"}},
			"runs":  {{"record/engine/engine.go", "Close"}},
		},
	},
}

var trackedFiles = []string{
	"cluster/kv_shard.go",
	"cluster/queue_shard.go",
	"queue/engine/shard_cluster.go",
	"queue/engine/shard.go",
	"cluster/idem_shard.go",
	"cluster/idem_pebble.go",
	"cluster/idem_pebble_snapshot.go",
	"record/engine/replication.go",
}

func formatComma(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
	}
	for i := rem; i < len(s); i += 3 {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	return string(out)
}

func parseFileFuncs(path string) (map[string]funcSpan, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return map[string]funcSpan{}, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[string]funcSpan)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil {
			continue
		}
		start := fset.Position(fn.Pos()).Line
		end := fset.Position(fn.End()).Line
		lines := end - start + 1
		if prev, exists := out[fn.Name.Name]; exists {
			out[fn.Name.Name] = funcSpan{start: prev.start, end: end, lines: prev.lines + lines}
		} else {
			out[fn.Name.Name] = funcSpan{start: start, end: end, lines: lines}
		}
	}
	return out, nil
}

func main() {
	root := flag.String("root", "", "statestore root directory")
	verbose := flag.Bool("verbose", false, "print per-function breakdown")
	flag.Parse()

	cache := make(map[string]map[string]funcSpan)
	lookup := func(rel, name string) funcSpan {
		m, ok := cache[rel]
		if !ok {
			var err error
			m, err = parseFileFuncs(filepath.Join(*root, rel))
			if err != nil {
				fmt.Fprintf(os.Stderr, "parse %s: %v\n", rel, err)
				os.Exit(1)
			}
			cache[rel] = m
		}
		return m[name]
	}

	fmt.Println("### Duplicated lifecycle code (Stage 0.8 repeatable counter)")
	fmt.Println()
	fmt.Println("| Lifecycle function | Engines | KV | Queue | Idem | Runs | KV + Queue (Stage 2) | Total (Stage 5) |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|")

	totals := make(map[string]int, len(engineOrder))
	var details []string

	for _, row := range inventory {
		rowCounts := make(map[string]int, len(engineOrder))
		enginesPresent := 0
		for _, eng := range engineOrder {
			sum := 0
			var parts []string
			for _, ref := range row.byEngine[eng] {
				sp := lookup(ref.rel, ref.name)
				sum += sp.lines
				if sp.lines > 0 {
					parts = append(parts, fmt.Sprintf("%s:%s (L%d-L%d, %d)", ref.rel, ref.name, sp.start, sp.end, sp.lines))
				} else {
					parts = append(parts, fmt.Sprintf("%s:%s (0)", ref.rel, ref.name))
				}
			}
			rowCounts[eng] = sum
			totals[eng] += sum
			if sum > 0 {
				enginesPresent++
			}
			if *verbose {
				details = append(details, fmt.Sprintf("  - %s [%s] = %d: %s", row.label, eng, sum, strings.Join(parts, ", ")))
			}
		}
		kvQ := rowCounts["kv"] + rowCounts["queue"]
		tot := kvQ + rowCounts["idem"] + rowCounts["runs"]
		fmt.Printf("| %s | %d / 4 | %s | %s | %s | %s | %s | %s |\n",
			row.label, enginesPresent,
			formatComma(rowCounts["kv"]),
			formatComma(rowCounts["queue"]),
			formatComma(rowCounts["idem"]),
			formatComma(rowCounts["runs"]),
			formatComma(kvQ),
			formatComma(tot),
		)
	}

	totKVQ := totals["kv"] + totals["queue"]
	totAll := totKVQ + totals["idem"] + totals["runs"]
	fmt.Printf("| **Total** | | **%s** | **%s** | **%s** | **%s** | **%s** | **%s** |\n",
		formatComma(totals["kv"]),
		formatComma(totals["queue"]),
		formatComma(totals["idem"]),
		formatComma(totals["runs"]),
		formatComma(totKVQ),
		formatComma(totAll),
	)

	var sizes []string
	for _, rel := range trackedFiles {
		data, err := os.ReadFile(filepath.Join(*root, rel))
		if err != nil {
			continue
		}
		n := strings.Count(string(data), "\n")
		if len(data) > 0 && data[len(data)-1] != '\n' {
			n++
		}
		sizes = append(sizes, fmt.Sprintf("`%s` %s", rel, formatComma(n)))
	}
	fmt.Println()
	fmt.Printf("File sizes: %s.\n", strings.Join(sizes, ", "))

	if *verbose {
		fmt.Println()
		fmt.Println("Function breakdown:")
		for _, d := range details {
			fmt.Println(d)
		}
	}
}
GOEOF

go run "${TMP_DIR}/main.go" -root "${STATESTORE_ROOT}" ${VERBOSE_FLAG}
