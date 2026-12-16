package statestore_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

var forbiddenSlogFuncs = map[string]bool{
	"Debug":        true,
	"DebugContext": true,
	"Info":         true,
	"InfoContext":  true,
	"Warn":         true,
	"WarnContext":  true,
	"Error":        true,
	"ErrorContext": true,
	"Log":          true,
	"LogAttrs":     true,
}

// TestSlogGuard rejects package-level log/slog logging calls (slog.Info,
// slog.Warn, slog.Error, slog.Debug, slog.Log, and their *Context/*Attrs
// variants) in non-test Go source files under pkg/experimental/statestore.
// Components must log through an injected *slog.Logger (falling back to
// slog.Default() only at logger resolution boundaries).
func TestSlogGuard(t *testing.T) {
	fset := token.NewFileSet()

	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" || (strings.HasPrefix(d.Name(), ".") && d.Name() != ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		f, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			t.Errorf("parse %s: %v", path, parseErr)
			return nil
		}

		slogIdents := make(map[string]bool)
		dotImported := false
		for _, spec := range f.Imports {
			if strings.Trim(spec.Path.Value, `"`) != "log/slog" {
				continue
			}
			if spec.Name == nil {
				slogIdents["slog"] = true
			} else if spec.Name.Name == "." {
				dotImported = true
			} else if spec.Name.Name != "_" {
				slogIdents[spec.Name.Name] = true
			}
		}
		if len(slogIdents) == 0 && !dotImported {
			return nil
		}

		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				ident, ok := fun.X.(*ast.Ident)
				if !ok || !slogIdents[ident.Name] {
					return true
				}
				if forbiddenSlogFuncs[fun.Sel.Name] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: direct package-level %s.%s call; use an injected *slog.Logger instead",
						filepath.ToSlash(path), pos.Line, ident.Name, fun.Sel.Name)
				}
			case *ast.Ident:
				if dotImported && forbiddenSlogFuncs[fun.Name] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: direct dot-imported slog.%s call; use an injected *slog.Logger instead",
						filepath.ToSlash(path), pos.Line, fun.Name)
				}
			}
			return true
		})

		return nil
	})
	if err != nil {
		t.Fatalf("walk pkg/experimental/statestore: %v", err)
	}
}
