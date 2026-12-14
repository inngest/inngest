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
// arenas while an operation is in flight.
var tableLoadAllowlist = map[string]string{
	// ShardEngineAdapter owns the active *Table pointer and is called by shard.Runtime
	// under RuntimeReclaim/RuntimeApply or via atomic status getters:
	"ShardEngineAdapter.Table":                     "explicit raw *Table accessor",
	"ShardEngineAdapter.SpillForHeadroom":          "called by shard.Runtime apply loop",
	"ShardEngineAdapter.Checkpoint":                "called by shard.Runtime under RuntimeReclaim",
	"ShardEngineAdapter.BackgroundError":           "reads atomic error pointers only",
	"ShardEngineAdapter.MaxPersistedLSN":           "reads atomic checkpointLSN only",
	"ShardEngineAdapter.pruneColdOnceBeforeReplay": "one-shot pre-replay cold prune fallback",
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
