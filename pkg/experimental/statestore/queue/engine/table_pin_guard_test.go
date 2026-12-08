package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// tableLoadAllowlist enumerates every non-test function in pkg/statestore/queue
// permitted to call Shard.table.Load() directly. Every other reader or
// maintenance helper MUST go through Shard.WithTable or Shard.withTablePinned
// so concurrent WipeForInstall / ResetFromSnapshot / Close cannot unmap Table
// arenas while an operation is in flight (C-P0-1, A-P2-10).
var tableLoadAllowlist = map[string]string{
	// Pinning helpers and explicit raw accessor:
	"Shard.Table":           "explicit raw *Table accessor",
	"Shard.WithTable":       "pins Table via opActive++ under applyStateMu",
	"Shard.withTablePinned": "pins Table via opActive++ under applyStateMu",

	// Pure atomic getters/setters on Table (never dereference mmap arena/tracker/tombstones):
	"Shard.AppliedLSN":                    "reads atomic appliedLSN only",
	"Shard.SetCommittedLSN":               "reads atomic lastApplyErr/appliedLSN only",
	"Shard.AppendTermBarrier":             "updates atomic lastLSN only",
	"Shard.BackgroundError":               "reads atomic error pointers only",
	"Shard.UnhealthyError":                "reads atomic error pointers only",
	"Shard.HasPendingApply":               "reads atomic lastApplyErr/appliedLSN only",
	"Shard.maybeNotifyOverlayPressure":    "reads atomic overlayUsed only",
	"Shard.FlushPendingReplicatedContext": "reads atomic appliedLSN/lastApplyErr only",

	// Log write paths invoked strictly while caller holds WithTable pin:
	"Shard.Stage":                  "called from Table write ops pinned via WithTable under stageMu",
	"Shard.Finish":                 "called from Table write ops pinned via WithTable",
	"Shard.finishCommitPrimary":    "called from Finish while caller holds WithTable pin",
	"Shard.ensureCommittedApplied": "called from Finish while caller holds WithTable pin",

	// Lifecycle / apply / reclaim paths holding reclaimMu, applyMu, or applyInFlight:
	"Shard.AdvanceCommit":              "holds applyMu",
	"Shard.flushAndCheckpointLocked":   "holds reclaimMu and applyMu",
	"Shard.ReclaimWAL":                 "holds reclaimMu and applyMu",
	"Shard.PinSnapshotWithHandle":      "holds reclaimMu (excludes WipeForInstall/ResetFromSnapshot/Close)",
	"Shard.TruncateWAL":                "holds applyMu",
	"Shard.RebuildFromWAL":             "holds reclaimMu and applyMu",
	"Shard.runApplierStepWithCounter":  "increments applyInFlight (drained by pauseAndDrainApply)",
	"Shard.applyWALRecordsLocked":      "holds applyMu",
	"Shard.ApplyReplicatedWithCommit":  "holds applyMu",
	"Shard.FlushPendingReplicated":     "holds applyMu",
	"Shard.minNonTruncatableLSNLocked": "holds applyMu",
	"Shard.TruncateUnappliedSuffix":    "holds applyMu",
	"Shard.TruncateWALAnchor":          "holds applyMu",
	"Shard.FlushForSnapshot":           "holds reclaimMu and applyMu",
}

func TestTableLoadPinGuard(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	seen := make(map[string]bool)
	var violations []string

	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fnName := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				fnName = astRecvTypeName(fd.Recv.List[0].Type) + "." + fnName
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				selLoad, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || selLoad.Sel.Name != "Load" {
					return true
				}
				selTable, ok := selLoad.X.(*ast.SelectorExpr)
				if !ok || selTable.Sel.Name != "table" {
					return true
				}
				seen[fnName] = true
				if _, allowed := tableLoadAllowlist[fnName]; !allowed {
					pos := fset.Position(call.Pos())
					violations = append(violations, pos.String()+": unpinned .table.Load() in "+fnName)
				}
				return true
			})
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("unpinned .table.Load() calls outside allowlist (use Shard.WithTable or Shard.withTablePinned):\n  %s",
			strings.Join(violations, "\n  "))
	}
	for fn := range tableLoadAllowlist {
		if !seen[fn] {
			t.Errorf("stale tableLoadAllowlist entry (no .table.Load() found): %s", fn)
		}
	}
}

func astRecvTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return astRecvTypeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return astRecvTypeName(e.X)
	default:
		return ""
	}
}
